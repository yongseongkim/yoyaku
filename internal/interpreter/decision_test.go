package interpreter

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSyllablesRequireAgreementBeforeModelAndAudio(t *testing.T) {
	var calls atomic.Int64
	b := &fakeBackend{judge: func(_ context.Context, in ChunkInput, _ string) (Result, error) {
		calls.Add(1)
		if in.Text != "리베라 시부야입니다." {
			t.Errorf("premature source: %s", in.Text)
		}
		return Result{Text: "R"}, nil
	}}
	h := setup(t, b)
	for i, text := range []string{"리", "리베", "리베라", "리베라 시부야입니다."} {
		h.audio("user", text, int64(i+1), 1)
		h.at.Add(30)
	}
	if calls.Load() != 0 {
		t.Fatal("syllables reached judge")
	}
	h.at.Add(700)
	h.audio("user", "리베라 시부야입니다.", 5, 1)
	e := h.next("tts.request", nil)
	if e["source_text"] != "리베라 시부야입니다." || calls.Load() != 1 {
		t.Fatalf("unexpected output: %#v", e)
	}
	before := calls.Load()
	h.audio("user", "리베라 시부야입니다.", 6, 1)
	if calls.Load() != before {
		t.Fatal("retired source replayed")
	}
}

func TestIncompleteConditionWaitsThenExpands(t *testing.T) {
	h := setup(t, &fakeBackend{judge: func(_ context.Context, in ChunkInput, _ string) (Result, error) {
		label := "W"
		if strings.HasSuffix(in.Text, "예약하고 싶어요.") {
			label = "R"
		}
		return Result{Text: label}, nil
	}})
	h.audio("user", "취소 수수료가 없으면", 1, 1)
	h.at.Add(700)
	h.audio("user", "취소 수수료가 없으면", 2, 1)
	if e := h.next("chunk.decision", nil); e["label"] != "W" {
		t.Fatal(e)
	}
	h.at.Add(5000)
	h.audio("user", "취소 수수료가 없으면", 3, 1)
	h.s.mu.Lock()
	if len(h.s.userQueue) != 0 || h.s.userJob != nil {
		t.Fatal("quiet forced incomplete speech")
	}
	h.s.mu.Unlock()
	h.audio("user", "취소 수수료가 없으면 예약하고 싶어요.", 4, 1)
	h.at.Add(700)
	h.audio("user", "취소 수수료가 없으면 예약하고 싶어요.", 5, 1)
	if e := h.next("tts.request", nil); e["source_text"] != "취소 수수료가 없으면 예약하고 싶어요." {
		t.Fatal(e)
	}
}

func TestPrefixCommitPreservesTrailingAudioAndQuietWholeWindow(t *testing.T) {
	for _, quiet := range []bool{false, true} {
		t.Run(fmt.Sprint(quiet), func(t *testing.T) {
			text := "11월 14일입니다. 인원은"
			if quiet {
				text = "김민수입니다."
			}
			h := setup(t, &fakeBackend{recognize: func(context.Context, []byte, string, bool) (Recognition, error) {
				words := []Word{{Word: "11월 14일입니다.", End: 1}, {Word: "인원은", End: 2.5}}
				if quiet {
					words = []Word{{Word: text, End: 1}}
				}
				return Recognition{Text: text, Words: words}, nil
			}})
			for seq := int64(1); seq <= 2; seq++ {
				meta := Audio{Track: "user", WindowID: "user-1", Sequence: seq, Samples: 48000}
				if quiet {
					meta.QuietMS = 900
				}
				if err := h.s.Audio(meta, []byte(text)); err != nil {
					t.Fatal(err)
				}
				h.next("audio.processed", nil)
				h.at.Add(700)
			}
			e := h.next("audio.consume", nil)
			want := 16000
			if quiet {
				want = 48000
			}
			if e["through_samples"] != want {
				t.Fatalf("consumed %#v, want %d", e, want)
			}
		})
	}
}

func TestCorrectionInvalidatesLateReadyResult(t *testing.T) {
	first := make(chan struct{})
	entered := make(chan struct{})
	var calls atomic.Int64
	h := setup(t, &fakeBackend{judge: func(_ context.Context, _ ChunkInput, _ string) (Result, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-first
		}
		return Result{Text: "R"}, nil
	}})
	h.audio("user", "두 명입니다.", 1, 1)
	h.at.Add(700)
	h.audio("user", "두 명입니다.", 2, 1)
	<-entered
	h.audio("user", "네 명입니다.", 3, 1)
	h.at.Add(700)
	h.audio("user", "네 명입니다.", 4, 1)
	close(first)
	e := h.next("tts.request", nil)
	if e["source_text"] != "네 명입니다." {
		t.Fatal(e)
	}
}

func TestCorrectionCueAndMissingAlignment(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		shouldSplit   bool
	}{
		{"두 명입니다.", "아니 네 명입니다.", false},
		{"취소하려고요.", "아, 그게 아니라 시간만 바꾸려고요.", false},
		{"2名です。", "あ、そうじゃなくて4名です。", false},
		{"2名です。", "あ、すみません、4名です。", false},
		{"11월 14일입니다.", "인원은", true},
		{"本日は満席です。", "明日でしたら", true},
	} {
		text := tc.first + " " + tc.second
		if strings.HasSuffix(tc.first, "。") {
			text = tc.first + tc.second
		}
		cs := candidates(text, []Word{{Word: tc.first, End: 1}, {Word: tc.second, End: 2}}, 48000)
		if tc.shouldSplit {
			if len(cs) != 2 || cs[0].text != tc.first || cs[1].text != text {
				t.Fatalf("expected prefix split for %q: %#v", text, cs)
			}
		} else if len(cs) != 1 || cs[0].text != text {
			t.Fatalf("correction split for %q: %#v", text, cs)
		}
	}
	if len(candidates("두 명입니다. 아니 네 명입니다.", nil, 48000)) != 0 {
		t.Fatal("unaligned source accepted")
	}
}

func TestInvalidLabelAndMissingWordTimesNeverAuthorizeSpeech(t *testing.T) {
	for _, label := range []string{"P", "", "R W"} {
		t.Run(label, func(t *testing.T) {
			h := setup(t, &fakeBackend{judge: func(context.Context, ChunkInput, string) (Result, error) { return Result{Text: label}, nil }})
			h.audio("user", "네 명입니다.", 1, 1)
			h.at.Add(700)
			h.audio("user", "네 명입니다.", 2, 1)
			h.next("recovery", nil)
			h.s.mu.Lock()
			defer h.s.mu.Unlock()
			if h.s.userJob != nil || !h.s.windows["user"].blocked {
				t.Fatal("invalid model output accepted")
			}
		})
	}
	h := setup(t, &fakeBackend{recognize: func(context.Context, []byte, string, bool) (Recognition, error) {
		return Recognition{Text: "네 명입니다."}, nil
	}})
	h.audio("user", "ignored", 1, 1)
	found := false
	for _, e := range h.seen {
		if e["type"] == "recovery" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing alignment hidden")
	}
}

func TestObserveTextStreamCommitsOnceForGrowingReservationUtterance(t *testing.T) {
	var judgeCalls, translateCalls atomic.Int64
	h := setup(t, &fakeBackend{
		judge: func(_ context.Context, in ChunkInput, _ string) (Result, error) {
			judgeCalls.Add(1)
			if in.Text == "2명으로 예약하려고 하는데요." {
				return Result{Text: "R"}, nil
			}
			return Result{Text: "W"}, nil
		},
		translate: func(_ context.Context, in TranslationInput, _ string) (Result, error) {
			translateCalls.Add(1)
			return Result{Text: "2名で予約したいのですが。"}, nil
		},
	})
	observe := func(text string, seq int64, samples int, end float64, quiet float64) {
		meta := Audio{Track: "user", WindowID: "user-1", Sequence: seq, Samples: samples, QuietMS: quiet}
		rec := Recognition{Text: text, Words: []Word{{Word: text, Start: 0, End: end}}, Language: "ko-KR"}
		if err := h.s.Observe(meta, rec); err != nil {
			t.Fatal(err)
		}
		h.next("audio.processed", func(e Event) bool { return e["sequence"] == seq })
	}

	// 점진적으로 늘어나는 발화는 중간 구간에서 절대 음성 출력을 내지 않아야 한다.
	observe("2명으로", 1, 16000, 0.5, 0)
	h.at.Add(700)
	observe("2명으로", 2, 24000, 0.5, 700)
	if e := h.next("chunk.decision", nil); e["label"] != "W" {
		t.Fatalf("expected W for prefix, got %#v", e)
	}
	h.at.Add(300)
	observe("2명으로 예약하려고", 3, 32000, 1.2, 0)
	h.at.Add(700)
	observe("2명으로 예약하려고", 4, 44000, 1.2, 700)
	if e := h.next("chunk.decision", nil); e["label"] != "W" {
		t.Fatalf("expected W for partial verb, got %#v", e)
	}
	h.at.Add(300)
	observe("2명으로 예약하려고 하는데요.", 5, 56000, 2.0, 200)
	h.at.Add(700)
	observe("2명으로 예약하려고 하는데요.", 6, 64000, 2.0, 900)

	tts := h.next("tts.request", nil)
	if tts["source_text"] != "2명으로 예약하려고 하는데요." || tts["text"] != "2名で予約したいのですが。" {
		t.Fatalf("unexpected tts.request: %#v", tts)
	}
	// 같은 윈도우로 뒤늦은 중복 입력이 와도 이미 retired 상태이므로 두 번 송출되지 않는다.
	h.at.Add(700)
	observe("2명으로 예약하려고 하는데요.", 7, 64000, 2.0, 900)
	if translateCalls.Load() != 1 || judgeCalls.Load() != 3 {
		t.Fatalf("expected translate=1 judge=3, got translate=%d judge=%d", translateCalls.Load(), judgeCalls.Load())
	}
}
