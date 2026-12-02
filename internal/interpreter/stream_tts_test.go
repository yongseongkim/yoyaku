package interpreter

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type streamingFakeBackend struct {
	fakeBackend
	translateStream func(context.Context, TranslationInput, string, func(string)) (Result, error)
}

func (s *streamingFakeBackend) TranslateStream(ctx context.Context, in TranslationInput, model string, onDelta func(string)) (Result, error) {
	if s.translateStream != nil {
		return s.translateStream(ctx, in, model, onDelta)
	}
	r, err := s.Translate(ctx, in, model)
	if err == nil && onDelta != nil {
		onDelta(r.Text)
	}
	return r, err
}

func TestClauseSplitterNaturalJapaneseBoundaries(t *testing.T) {
	// 1) 짧은 정정·쉼표 문장은 억지로 쪼개지 않고 1회로 묶어 자연스럽게 읽는다.
	for _, single := range []string{
		"2名ではなく、4名です。",
		"2名、いえ、4名です。",
		"本当に？！",
	} {
		var sp clauseSplitter
		var chunks []string
		for _, r := range single {
			chunks = append(chunks, sp.Push(string(r))...)
		}
		chunks = append(chunks, sp.Flush()...)
		if len(chunks) != 1 || chunks[0] != single {
			t.Fatalf("short utterance %q split unexpectedly: %#v", single, chunks)
		}
	}

	// 2) 두 문장 발화는 둘째 문장 첫 글자가 도착하는 순간 첫 문장을 즉시 내보낸다.
	var sp2 clauseSplitter
	early := sp2.Push("11月14日の夜7時に2名で予約したいのですが。")
	if len(early) != 0 {
		t.Fatalf("should hold 1 token before flushing final ambiguity: %#v", early)
	}
	early = sp2.Push("席")
	if len(early) != 1 || early[0] != "11月14日の夜7時に2名で予約したいのですが。" {
		t.Fatalf("first sentence not emitted early on next token: %#v", early)
	}
	sp2.Push("はカウンターでお願いします。")
	tail := sp2.Flush()
	if len(tail) != 1 || tail[0] != "席はカウンターでお願いします。" {
		t.Fatalf("unexpected second sentence flush: %#v", tail)
	}

	// 3) 12글자 이상 긴 절 뒤의 쉼표(、)는 다음 절 시작 시 조기 송출한다.
	var sp3 clauseSplitter
	if got := sp3.Push("エビのアレルギーがありますので、"); len(got) != 0 {
		t.Fatalf("unexpected pre-lookahead flush: %#v", got)
	}
	got := sp3.Push("エビで取った出汁も食べられません。")
	if len(got) != 1 || got[0] != "エビのアレルギーがありますので、" {
		t.Fatalf("long comma clause not emitted early: %#v", got)
	}
	tail3 := sp3.Flush()
	if len(tail3) != 1 || tail3[0] != "エビで取った出汁も食べられません。" {
		t.Fatalf("unexpected long-clause tail: %#v", tail3)
	}
}

func TestStreamingTTSEmitsFirstClauseBeforeTranslationFinishes(t *testing.T) {
	releaseSecond := make(chan struct{})
	b := &streamingFakeBackend{
		translateStream: func(ctx context.Context, _ TranslationInput, _ string, onDelta func(string)) (Result, error) {
			onDelta("11月14日の19時に2名で予約したいのですが。")
			onDelta("席")
			// 둘째 문장 생성이 아직 끝나지 않은 상태를 시뮬레이션한다.
			select {
			case <-releaseSecond:
			case <-ctx.Done():
				return Result{}, ctx.Err()
			}
			onDelta("はカウンターでお願いします。")
			return Result{Text: "11月14日の19時に2名で予約したいのですが。席はカウンターでお願いします。"}, nil
		},
	}

	h := &harness{t: t}
	opts := LowLatencyOptions()
	opts.Now = func() time.Time { return time.UnixMilli(h.at.Load()) }
	opts.Deadline = 2 * time.Second
	h.s = New(context.Background(), b, "gemma26b", opts)
	t.Cleanup(h.s.Close)

	// 저지연 옵션(StableFor=350ms, QuietFor=500ms)으로 더 빠르게 확정되는지 함께 확인한다.
	meta1 := Audio{Track: "user", WindowID: "user-1", Sequence: 1, Samples: 16000, QuietMS: 520}
	if err := h.s.Audio(meta1, []byte("11월 14일 19시에 2명 예약하고 싶어요. 자리는 카운터로 부탁해요.")); err != nil {
		t.Fatal(err)
	}
	h.next("audio.processed", nil)
	h.at.Add(360)
	meta2 := Audio{Track: "user", WindowID: "user-1", Sequence: 2, Samples: 16000, QuietMS: 520}
	if err := h.s.Audio(meta2, []byte("11월 14일 19시에 2명 예약하고 싶어요. 자리는 카운터로 부탁해요.")); err != nil {
		t.Fatal(err)
	}
	h.next("audio.processed", nil)

	// 둘째 문장이 아직 끝나지 않았는데도 첫째 절의 tts.request가 먼저 도착해야 한다.
	first := h.next("tts.request", nil)
	if first["text"] != "11月14日の19時に2名で予約したいのですが。" || first["final_chunk"] != false || first["chunk_index"] != 0 || first["sequence"] != 1 {
		t.Fatalf("unexpected early tts.request: %#v", first)
	}

	close(releaseSecond)
	second := h.next("tts.request", nil)
	if second["text"] != "席はカウンターでお願いします。" || second["final_chunk"] != true || second["chunk_index"] != 1 || second["sequence"] != 2 {
		t.Fatalf("unexpected final tts.request: %#v", second)
	}
	if !strings.Contains(second["full_text"].(string), "席はカウンターでお願いします。") {
		t.Fatalf("missing full_text on final chunk: %#v", second)
	}
}

func TestBargeInCancelsMidStreamAndTagsPlaybackClearReason(t *testing.T) {
	streamEntered := make(chan struct{})
	var cancelled atomic.Bool
	b := &streamingFakeBackend{
		translateStream: func(ctx context.Context, _ TranslationInput, _ string, onDelta func(string)) (Result, error) {
			onDelta("2名で予約したいのですが。")
			onDelta("席")
			close(streamEntered)
			<-ctx.Done()
			cancelled.Store(true)
			return Result{}, ctx.Err()
		},
	}

	h := &harness{t: t}
	opts := LowLatencyOptions()
	opts.Now = func() time.Time { return time.UnixMilli(h.at.Load()) }
	opts.Deadline = 2 * time.Second
	h.s = New(context.Background(), b, "gemma26b", opts)
	t.Cleanup(h.s.Close)

	h.audio("user", "2명 예약하고 싶어요. 자리는 카운터요.", 1, 1)
	h.at.Add(400)
	h.audio("user", "2명 예약하고 싶어요. 자리는 카운터요.", 2, 1)
	<-streamEntered
	h.next("tts.request", nil) // 첫 절 도착

	if err := h.s.StopOutputWithReason("barge-1", "barge_in"); err != nil {
		t.Fatal(err)
	}
	clr := h.next("playback.clear", nil)
	if clr["reason"] != "barge_in" || clr["next_generation"] != 1 {
		t.Fatalf("unexpected barge-in clear: %#v", clr)
	}

	deadline := time.Now().Add(time.Second)
	for !cancelled.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !cancelled.Load() {
		t.Fatal("in-flight streaming translation was not cancelled on barge-in")
	}
}
