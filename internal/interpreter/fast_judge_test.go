package interpreter

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFastJudgeRulesAndSafetyBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in       ChunkInput
		quietMS  float64
		wantOK   bool
		wantLbl  string
	}{
		{"ko filler", ChunkInput{Text: "음...", Language: "ko-KR"}, 900, true, "W"},
		{"ja filler", ChunkInput{Text: "ええと、", Language: "ja-JP"}, 900, true, "W"},
		{"ko incomplete correction", ChunkInput{Text: "두 명이 아니라", Language: "ko-KR"}, 900, true, "W"},
		{"ko comma bare correction cue", ChunkInput{Text: "2명, 아니", Language: "ko-KR"}, 900, true, "W"},
		{"ja comma bare correction cue", ChunkInput{Text: "2名、いや", Language: "ja-JP"}, 900, true, "W"},
		{"ja incomplete correction", ChunkInput{Text: "2名ではなく", Language: "ja-JP"}, 900, true, "W"},
		{"ja incomplete negation stem", ChunkInput{Text: "ご予約はまだ確定してい", Language: "ja-JP"}, 900, true, "W"},
		{"ko open condition", ChunkInput{Text: "취소 수수료가 없으면", Language: "ko-KR"}, 900, true, "W"},
		{"ja open condition", ChunkInput{Text: "19時でしたら", Language: "ja-JP"}, 900, true, "W"},
		{"ko particle without previous", ChunkInput{Text: "2명으로", Language: "ko-KR"}, 900, true, "W"},
		{"ko particle WITH previous falls through to LLM", ChunkInput{Text: "2명으로", Language: "ko-KR", Previous: "何名様でしょうか。"}, 900, false, ""},
		{"ja particle without previous", ChunkInput{Text: "19時に", Language: "ja-JP"}, 900, true, "W"},
		{"ja particle WITH previous falls through to LLM", ChunkInput{Text: "19時に", Language: "ja-JP", Previous: "몇 시가 괜찮으세요?"}, 900, false, ""},
		{"ko exact ack with quiet", ChunkInput{Text: "감사합니다.", Language: "ko-KR"}, 900, true, "R"},
		{"ja exact ack with quiet", ChunkInput{Text: "かしこまりました。", Language: "ja-JP"}, 900, true, "R"},
		{"exact ack without quiet waits for LLM", ChunkInput{Text: "はい", Language: "ja-JP"}, 200, false, ""},
		{"general sentence goes to LLM", ChunkInput{Text: "네 명입니다.", Language: "ko-KR"}, 900, false, ""},
		{"completed correction goes to LLM", ChunkInput{Text: "두 명이 아니라 네 명입니다.", Language: "ko-KR"}, 900, false, ""},
		{"ramen noun is not misread as condition", ChunkInput{Text: "라면", Language: "ko-KR"}, 900, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lbl, _, ok := fastJudge(tc.in, tc.quietMS, 700)
			if ok != tc.wantOK || lbl != tc.wantLbl {
				t.Fatalf("fastJudge(%+v, %.0f) = (%q, %v), want (%q, %v)", tc.in, tc.quietMS, lbl, ok, tc.wantLbl, tc.wantOK)
			}
		})
	}
	if lbl, _, ok := fastJudge(ChunkInput{Text: "감사합니다.", Language: "ko-KR"}, 520, 500); !ok || lbl != "R" {
		t.Fatalf("expected fast R at 520ms when quietFor=500, got (%q, %v)", lbl, ok)
	}
}

func TestSessionFastJudgeSkipsLLMForObviousCasesAndPassesContextBothWays(t *testing.T) {
	var judgeCalls atomic.Int64
	var mu sync.Mutex
	var seenJudge []ChunkInput
	var seenTranslate []TranslationInput

	h := &harness{t: t}
	h.s = New(context.Background(), &fakeBackend{
		judge: func(_ context.Context, in ChunkInput, _ string) (Result, error) {
			judgeCalls.Add(1)
			mu.Lock()
			seenJudge = append(seenJudge, in)
			mu.Unlock()
			return Result{Text: "R", PromptVersion: "chunk-readiness-v2"}, nil
		},
		translate: func(_ context.Context, in TranslationInput, _ string) (Result, error) {
			mu.Lock()
			seenTranslate = append(seenTranslate, in)
			mu.Unlock()
			return Result{Text: "tr:" + in.Text}, nil
		},
	}, "gemma26b", Options{
		Now:             func() time.Time { return time.UnixMilli(h.at.Load()) },
		CaptionDebounce: time.Millisecond,
		CaptionMaxWait:  5 * time.Millisecond,
		Deadline:        time.Second,
		FastJudge:       true,
	})
	t.Cleanup(h.s.Close)

	// 1) 명백한 W ("두 명이 아니라")는 LLM 호출 없이 규칙 즉시 판단(W)으로 보류된다.
	h.audio("user", "두 명이 아니라", 1, 1)
	h.at.Add(700)
	seenBefore := len(h.seen)
	h.audio("user", "두 명이 아니라", 2, 1)
	var fastW Event
	for _, e := range h.seen[seenBefore:] {
		if e["type"] == "chunk.decision" {
			fastW = e
		}
	}
	if fastW == nil || fastW["label"] != "W" || fastW["fast_path"] != true || judgeCalls.Load() != 0 {
		t.Fatalf("expected fast W with 0 LLM calls, got ev=%#v calls=%d", fastW, judgeCalls.Load())
	}

	// 2) 완성된 정정 문장은 LLM 판단을 거쳐 확정된다.
	h.audio("user", "두 명이 아니라 네 명입니다.", 3, 1)
	h.at.Add(700)
	h.audio("user", "두 명이 아니라 네 명입니다.", 4, 1)
	h.next("tts.request", nil)
	if judgeCalls.Load() != 1 {
		t.Fatalf("expected 1 LLM judge call, got %d", judgeCalls.Load())
	}

	// 3) 이어진 점원 응답의 Judge에는 직전 사용자 발화(previous_utterance)가 전달되고,
	//    Translate에는 recent_turns(직전 사용자 발화)가 전달된다.
	h.audio("shop", "四名様ですね。", 1, 1)
	h.at.Add(700)
	h.audio("shop", "四名様ですね。", 2, 1)
	h.next("caption.update", func(e Event) bool { return e["provisional"] == false })

	// 4) 점원의 고정 짧은 응대("かしこまりました。")는 무음 700ms 이상에서 LLM 호출 없이 fast R 확정된다.
	beforeFastR := judgeCalls.Load()
	h.audio("shop", "かしこまりました。", 1, 2)
	h.at.Add(700)
	seenBefore = len(h.seen)
	h.audio("shop", "かしこまりました。", 2, 2)
	var fastR Event
	for _, e := range h.seen[seenBefore:] {
		if e["type"] == "chunk.decision" && e["window_id"] == "shop-2" {
			fastR = e
		}
	}
	if fastR == nil || fastR["label"] != "R" || fastR["fast_path"] != true || judgeCalls.Load() != beforeFastR {
		t.Fatalf("expected fast R without LLM call, got %#v calls=%d/%d", fastR, judgeCalls.Load(), beforeFastR)
	}
	h.next("caption.update", func(e Event) bool { return e["segment_id"] == "shop-2" && e["provisional"] == false })

	mu.Lock()
	defer mu.Unlock()
	if len(seenJudge) != 2 || seenJudge[1].Language != "ja-JP" || seenJudge[1].Previous != "두 명이 아니라 네 명입니다." {
		t.Fatalf("shop judge did not receive previous user utterance: %+v", seenJudge)
	}
	// 두 번째 점원 확정 번역에는 이전 턴 2개(user + shop-1)가 전달되어야 하고 자기 자신(shop-2)은 포함되지 않아야 한다.
	foundShop2 := false
	for _, tr := range seenTranslate {
		if tr.Text == "かしこまりました。" && !tr.Provisional {
			foundShop2 = true
			if len(tr.Recent) != 2 || tr.Recent[0].Speaker != "user" || tr.Recent[1].Text != "四名様ですね。" {
				t.Fatalf("unexpected recent_turns for shop-2: %+v", tr.Recent)
			}
		}
	}
	if !foundShop2 {
		t.Fatalf("missing final translation call for shop-2: %+v", seenTranslate)
	}
}

func TestProvisionalCaptionDefersDuringUserTranslationAndResumes(t *testing.T) {
	userEntered := make(chan struct{})
	releaseUser := make(chan struct{})
	var shopProvisionalCalls atomic.Int64

	h := setup(t, &fakeBackend{
		translate: func(_ context.Context, in TranslationInput, _ string) (Result, error) {
			if in.Target == "ja-JP" {
				close(userEntered)
				<-releaseUser
				return Result{Text: "4名です。"}, nil
			}
			if in.Provisional {
				shopProvisionalCalls.Add(1)
			}
			return Result{Text: "잠시만 기다려 주세요."}, nil
		},
	})

	// 사용자 발화를 확정시켜 userJob이 실행 중이 되게 만든다.
	h.audio("user", "네 명입니다.", 1, 1)
	h.at.Add(700)
	h.audio("user", "네 명입니다.", 2, 1)
	<-userEntered

	// userJob 실행 중 들어온 점원 잠정 자막은 즉시 번역하지 않고 미뤄야 한다.
	h.audio("shop", "少々お待", 1, 1)
	time.Sleep(20 * time.Millisecond)
	if shopProvisionalCalls.Load() != 0 {
		t.Fatalf("provisional shop caption competed with active user translation: calls=%d", shopProvisionalCalls.Load())
	}

	// 사용자 번역이 끝나면 미뤄졌던 잠정 자막이 자동으로 재개된다.
	close(releaseUser)
	h.next("tts.request", nil)
	capEv := h.next("caption.update", func(e Event) bool { return e["provisional"] == true })
	if capEv["text"] != "잠시만 기다려 주세요." {
		t.Fatalf("deferred provisional caption did not resume: %#v", capEv)
	}
}

func TestDeferredProvisionalCaptionDoesNotEmitRecoveryError(t *testing.T) {
	var attempts atomic.Int64
	h := setup(t, &fakeBackend{
		judge: func(context.Context, ChunkInput, string) (Result, error) { return Result{Text: "W"}, nil },
		translate: func(_ context.Context, in TranslationInput, _ string) (Result, error) {
			if attempts.Add(1) == 1 && in.Provisional {
				return Result{}, ErrDeferred
			}
			return Result{Text: "확정 번역"}, nil
		},
	})
	h.audio("shop", "19時でしたら", 1, 1)
	time.Sleep(20 * time.Millisecond)
	for _, ev := range h.seen {
		if ev["type"] == "recovery" {
			t.Fatalf("ErrDeferred provisional caption emitted recovery error: %#v", ev)
		}
	}
}
