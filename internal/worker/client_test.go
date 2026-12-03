package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"yoyaku/internal/interpreter"
)

func fixture(t *testing.T, fn http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(fn)
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	c := NewWithProfiles(ctx, map[string]Profile{"gemma26b": {Directory: "gemma"}, "translate12b": {Directory: "translate", TranslationOnly: true}})
	c.LLMURL = server.URL
	c.SpeechURL = server.URL
	c.ControlURL = server.URL
	return c
}
func modelReply(w http.ResponseWriter, id string) {
	_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "/models/" + id}}})
}
func TestSharedPromptsAndSourceOnlyJudgeRequest(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelReply(w, "gemma")
			return
		}
		var body struct {
			Messages    []struct{ Role, Content string }
			MaxTokens   int `json:"max_tokens"`
			Temperature float64
			Seed        int
			Stream      bool
			Template    map[string]bool `json:"chat_template_kwargs"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) != 2 || body.Messages[0].Content != Prompts.Chunk || body.MaxTokens != 4 || body.Temperature != 0 || body.Stream || body.Template["enable_thinking"] {
			t.Error("chunk protocol differs")
		}
		var input map[string]any
		_ = json.Unmarshal([]byte(body.Messages[1].Content), &input)
		if len(input) != 3 || input["text"] != "두 명입니다." || input["language"] != "ko-KR" || input["previous_utterance"] != "何名様でしょうか。" {
			t.Errorf("non-source input: %#v", input)
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"R"},"finish_reason":"length"}]}`)
	})
	result, err := c.Judge(t.Context(), interpreter.ChunkInput{Text: "두 명입니다.", Language: "ko-KR", Previous: "何名様でしょうか。"}, "gemma26b")
	if err != nil || result.Text != "R" || result.PromptVersion != Prompts.ChunkVersion {
		t.Fatalf("%#v %v", result, err)
	}
}
func TestTranslationUsesSamePromptAndRejectsTruncation(t *testing.T) {
	var truncate atomic.Bool
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelReply(w, "gemma")
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		messages := body["messages"].([]any)
		if messages[0].(map[string]any)["content"] != Prompts.Translations["ko-KR:ja-JP"] || body["max_tokens"] != float64(512) {
			t.Error("translation prompt changed")
		}
		var input map[string]any
		_ = json.Unmarshal([]byte(messages[1].(map[string]any)["content"].(string)), &input)
		if len(input) != 3 {
			t.Error("extra model input")
		}
		finish := "stop"
		if truncate.Load() {
			finish = "length"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": "二人です。"}, "finish_reason": finish}}})
	})
	if strings.Contains(Prompts.Translations["ja-JP:ko-KR"], "渋谷는 시부야") {
		t.Fatal("hardcoded test fixture rule remained in ja-JP:ko-KR prompt")
	}
	input := interpreter.TranslationInput{Text: "두 명입니다.", Source: "ko-KR", Target: "ja-JP"}
	result, err := c.Translate(t.Context(), input, "gemma26b")
	if err != nil || result.Text != "二人です。" || result.PromptVersion != Prompts.TranslationVersion {
		t.Fatal(result, err)
	}
	truncate.Store(true)
	if _, err = c.Translate(t.Context(), input, "gemma26b"); err == nil {
		t.Fatal("truncated translation accepted")
	}
}
func TestChangedModelAndInvalidReadinessRejected(t *testing.T) {
	for _, mode := range []string{"invalid-label", "changed-model", "wrong-expected"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int64
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/models" {
					id := "gemma"
					if mode == "changed-model" && calls.Add(1) > 1 {
						id = "translate"
					}
					modelReply(w, id)
					return
				}
				text := "R"
				if mode == "invalid-label" {
					text = "P"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": text}, "finish_reason": "stop"}}})
			})
			expected := "gemma26b"
			if mode == "wrong-expected" {
				expected = "translate12b"
			}
			if _, err := c.Judge(t.Context(), interpreter.ChunkInput{Text: "네 명입니다.", Language: "ko-KR"}, expected); err == nil {
				t.Fatal("unsafe result accepted")
			}
		})
	}
}
func TestTranslateGemmaNativeAdapterAndClassifierRejection(t *testing.T) {
	var post atomic.Int64
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelReply(w, "translate")
			return
		}
		post.Add(1)
		if r.URL.Path != "/v1/completions" {
			t.Error("native adapter not used")
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["prompt"] != NativePrompt("두 명입니다.", "ko-KR", "ja-JP") || body["messages"] != nil || body["stop"].([]any)[0] != "<end_of_turn>" {
			t.Error("native prompt differs")
		}
		_, _ = io.WriteString(w, `{"choices":[{"text":"二人です。","finish_reason":"stop"}]}`)
	})
	result, err := c.Translate(t.Context(), interpreter.TranslationInput{Text: "두 명입니다.", Source: "ko-KR", Target: "ja-JP"}, "translate12b")
	if err != nil || result.PromptVersion != Prompts.NativeVersion {
		t.Fatal(result, err)
	}
	if _, err = c.Judge(t.Context(), interpreter.ChunkInput{Text: "네 명입니다.", Language: "ko-KR"}, "translate12b"); err == nil || post.Load() != 1 {
		t.Fatal("translation-only model used as judge")
	}
}
func TestHYMTUsesTargetLanguageAndSingleUserTurn(t *testing.T) {
	for _, dir := range []struct{ source, target, name string }{
		{"ko-KR", "ja-JP", "Japanese"}, {"ja-JP", "ko-KR", "Korean"},
	} {
		t.Run(dir.name, func(t *testing.T) {
			var calls int
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/models" {
					modelReply(w, "hymt")
					return
				}
				calls++
				var body struct {
					Messages []struct{ Role, Content string }
					Prompt   string
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				want := "Translate the following segment into " + dir.name + ", without additional explanation.\n\n0350"
				if r.URL.Path != "/v1/chat/completions" || body.Prompt != "" || len(body.Messages) != 1 || body.Messages[0].Role != "user" || body.Messages[0].Content != want {
					t.Errorf("Unexpected HY-MT request: %+v", body)
				}
				io.WriteString(w, `{"choices":[{"message":{"content":"0350"},"finish_reason":"stop"}]}`)
			})
			c.Profiles["hymt18b"] = Profile{Directory: "hymt", TranslationOnly: true, TranslationTemplate: "hy-mt1.5"}
			r, err := c.Translate(t.Context(), interpreter.TranslationInput{Text: "0350", Source: dir.source, Target: dir.target}, "hymt18b")
			if err != nil || r.Text != "0350" || r.PromptVersion != "hy-mt1.5-non-zh-v1" {
				t.Fatal(r, err)
			}
			if _, err = c.Judge(t.Context(), interpreter.ChunkInput{Text: "0350", Language: dir.source}, "hymt18b"); err == nil || calls != 1 {
				t.Fatal("Expected classifier rejection before generation")
			}
		})
	}
}
func TestSpeechLanguageAndTimestampsExplicit(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		if string(data) != "audio-only" || r.Header.Get("X-Source-Language") != "ja" || r.Header.Get("X-Word-Timestamps") != "1" {
			t.Error("speech route changed")
		}
		_, _ = io.WriteString(w, `{"text":"何名様でしょうか。","words":[{"word":"何名様でしょうか。","start":0,"end":1}],"prompt_version":"reservation-asr-v1"}`)
	})
	r, err := c.Transcribe(t.Context(), []byte("audio-only"), "ja", true)
	if err != nil || r.Text != "何名様でしょうか。" || len(r.Words) != 1 {
		t.Fatal(r, err)
	}
}
func TestInferenceQueueSerialBoundedAndCancelledPendingSkipped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := newQueue(ctx, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 2)
	var calls atomic.Int64
	go func() {
		_, err := q.do(ctx, func(context.Context) (any, error) { calls.Add(1); close(entered); <-release; return nil, nil })
		done <- err
	}()
	<-entered
	pending, stop := context.WithCancel(ctx)
	go func() {
		_, err := q.do(pending, func(context.Context) (any, error) { calls.Add(1); return nil, nil })
		done <- err
	}()
	deadline := time.Now().Add(time.Second)
	for q.pendingLen() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if _, err := q.do(ctx, func(context.Context) (any, error) { return nil, nil }); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("expected ErrQueueFull for unbounded inference, got %v", err)
	}
	stop()
	close(release)
	<-done
	<-done
	// 첫 요청의 결과를 받기 전에 대기 중인 요청을 취소해도 모델은 첫 요청만 처리해야 한다.
	if calls.Load() != 1 {
		t.Fatal("cancelled pending work reached model")
	}
}

func TestPriorityQueueOrdersUrgentWorkAndSkipsLowPriorityUnderLoad(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := newQueue(ctx, 4)

	entered, release := make(chan struct{}), make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := q.doWith(ctx, enqueueOptions{priority: priorityFinalCaption}, func(context.Context) (any, error) {
			close(entered)
			<-release
			return nil, nil
		})
		firstDone <- err
	}()
	<-entered

	// 실행 중인 작업이 있을 때 유휴 전용(onlyWhenIdle) 요약 작업은 즉시 ErrDeferred로 양보해야 한다.
	if _, err := q.doWith(ctx, enqueueOptions{priority: prioritySummary, onlyWhenIdle: true}, func(context.Context) (any, error) {
		t.Error("idle-only task ran while queue was busy")
		return nil, nil
	}); err != interpreter.ErrDeferred {
		t.Fatalf("expected ErrDeferred for busy idle-only job, got %v", err)
	}

	var order []string
	done := make(chan error, 3)
	enqueue := func(label string, opts enqueueOptions) {
		go func() {
			_, err := q.doWith(ctx, opts, func(context.Context) (any, error) {
				order = append(order, label)
				return nil, nil
			})
			done <- err
		}()
	}

	enqueue("provisional", enqueueOptions{priority: priorityProvisional})
	deadline := time.Now().Add(time.Second)
	for q.pendingLen() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	enqueue("judge", enqueueOptions{priority: priorityJudge})
	for q.pendingLen() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	enqueue("user_commit", enqueueOptions{priority: priorityUserCommit})
	for q.pendingLen() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	// 더 높은 우선순위 작업이 대기 중일 때 skipIfHigherQueued 잠정 자막은 즉시 양보한다.
	if _, err := q.doWith(ctx, enqueueOptions{priority: priorityProvisional, skipIfHigherQueued: true}, func(context.Context) (any, error) {
		t.Error("congested provisional task should have been deferred")
		return nil, nil
	}); err != interpreter.ErrDeferred {
		t.Fatalf("expected ErrDeferred for congested provisional job, got %v", err)
	}

	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(order, ",") != "user_commit,judge,provisional" {
		t.Fatalf("unexpected priority execution order: %v", order)
	}

	// 큐가 완전히 비었을 때는 idle-only 요약 작업이 정상 실행된다.
	val, err := q.doWith(ctx, enqueueOptions{priority: prioritySummary, onlyWhenIdle: true}, func(context.Context) (any, error) {
		return "idle-ok", nil
	})
	if err != nil || val != "idle-ok" {
		t.Fatalf("idle-only task failed when idle: val=%v err=%v", val, err)
	}
}

func TestTranslatePassesCappedRecentTurnsAndExtractsReservationSummary(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelReply(w, "gemma")
			return
		}
		var body struct {
			Messages []struct{ Role, Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Messages[0].Content == Prompts.Summary {
			_, _ = io.WriteString(w, "{\"choices\":[{\"message\":{\"content\":\"```json\\n{\\\"status\\\":\\\"requested\\\",\\\"date\\\":\\\"12월 5일\\\",\\\"time\\\":\\\"19:30\\\",\\\"party_size\\\":\\\"4명\\\",\\\"seating\\\":\\\"카운터\\\",\\\"name\\\":\\\"강유리\\\",\\\"phone\\\":\\\"\\\",\\\"allergies\\\":\\\"메밀 알레르기\\\",\\\"cancellation_policy\\\":\\\"당일 전액\\\",\\\"notes\\\":\\\"가예약 아님\\\"}\\n```\"},\"finish_reason\":\"stop\"}]}")
			return
		}
		var input struct {
			Text   string             `json:"text"`
			Recent []interpreter.Turn `json:"recent_turns"`
		}
		_ = json.Unmarshal([]byte(body.Messages[1].Content), &input)
		if len(input.Recent) != 4 || input.Recent[0].Text != "t2" || input.Recent[3].Text != "t5" {
			t.Errorf("recent_turns not capped to last 4: %+v", input.Recent)
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"カウンターでお願いします。"},"finish_reason":"stop"}]}`)
	})

	tr, err := c.Translate(t.Context(), interpreter.TranslationInput{
		Text:   "카운터로 부탁해요.",
		Source: "ko-KR",
		Target: "ja-JP",
		Recent: []interpreter.Turn{
			{Speaker: "shop", Text: "t1"},
			{Speaker: "user", Text: "t2"},
			{Speaker: "shop", Text: "t3"},
			{Speaker: "user", Text: "t4"},
			{Speaker: "shop", Text: "t5"},
		},
	}, "gemma26b")
	if err != nil || tr.Text != "カウンターでお願いします。" {
		t.Fatalf("unexpected translate result: %#v err=%v", tr, err)
	}

	res, err := c.CompleteIdle(t.Context(), Prompts.Summary, `{"turns":[{"speaker":"user","text":"4명 강유리"}]}`, "gemma26b", 256)
	if err != nil || !strings.Contains(res.Text, `"party_size":"4명"`) || !strings.Contains(res.Text, `"name":"강유리"`) {
		t.Fatalf("unexpected idle completion result: %+v err=%v", res, err)
	}

	trOnly := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelReply(w, "translate")
			return
		}
		t.Error("translation-only model should not be called for idle completion")
	})
	if _, err := trOnly.CompleteIdle(t.Context(), Prompts.Summary, `{"turns":[{"speaker":"user","text":"2명"}]}`, "translate12b", 256); err == nil {
		t.Fatal("translation-only model accepted for idle completion")
	}
}

func TestShopReplyUsesLocalGeneralLLMAndRejectsTranslationOnly(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelReply(w, "gemma")
			return
		}
		var body struct {
			Messages []struct{ Role, Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) != 3 || body.Messages[0].Role != "system" || body.Messages[1].Role != "assistant" || body.Messages[2].Role != "user" {
			t.Errorf("unexpected mock shop messages: %+v", body.Messages)
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"かしこまりました。何時をご希望でしょうか。"},"finish_reason":"stop"}]}`)
	})
	reply, err := c.ShopReply(t.Context(), "日本の居酒屋スタッフです。", []ShopTurn{
		{Role: "assistant", Content: "はい、居酒屋さくらです。"},
		{Role: "user", Content: "2名で予約したいのですが。"},
	})
	if err != nil || reply != "かしこまりました。何時をご希望でしょうか。" {
		t.Fatalf("reply=%q err=%v", reply, err)
	}

	trOnly := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelReply(w, "translate")
			return
		}
		t.Error("translation-only model should not be called for ShopReply")
	})
	if _, err := trOnly.ShopReply(t.Context(), "system", []ShopTurn{{Role: "user", Content: "予約"}}); err == nil {
		t.Fatal("translation-only model accepted for ShopReply")
	}
}

func TestTranslateStreamParsesSSEJSONFallbackAndRejectsTruncation(t *testing.T) {
	var mode atomic.Value
	mode.Store("sse")
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelReply(w, "gemma")
			return
		}
		var body struct {
			Stream bool `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !body.Stream {
			t.Error("expected stream=true in TranslateStream request")
		}
		switch mode.Load().(string) {
		case "sse":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			for _, line := range []string{
				`data: {"choices":[{"delta":{"content":"2名ではなく、"},"finish_reason":null}]}`,
				`data: {"choices":[{"delta":{"content":"4名です。"},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			} {
				_, _ = io.WriteString(w, line+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
		case "truncated":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"2名では\"},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n")
		case "json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"4名です。"},"finish_reason":"stop"}]}`)
		}
	})

	var deltas []string
	res, err := c.Translate(t.Context(), interpreter.TranslationInput{
		Text:   "2명이 아니라 4명입니다.",
		Source: "ko-KR",
		Target: "ja-JP",
		OnDelta: func(d string) {
			deltas = append(deltas, d)
		},
	}, "gemma26b")
	if err != nil || res.Text != "2名ではなく、4名です。" || strings.Join(deltas, "|") != "2名ではなく、|4名です。" {
		t.Fatalf("unexpected SSE result: res=%#v deltas=%v err=%v", res, deltas, err)
	}

	mode.Store("truncated")
	if _, err := c.Translate(t.Context(), interpreter.TranslationInput{
		Text:    "2명",
		Source:  "ko-KR",
		Target:  "ja-JP",
		OnDelta: func(string) {},
	}, "gemma26b"); err == nil {
		t.Fatal("truncated SSE translation accepted")
	}

	mode.Store("json")
	deltas = nil
	res, err = c.Translate(t.Context(), interpreter.TranslationInput{
		Text:   "4명입니다.",
		Source: "ko-KR",
		Target: "ja-JP",
		OnDelta: func(d string) {
			deltas = append(deltas, d)
		},
	}, "gemma26b")
	if err != nil || res.Text != "4名です。" || len(deltas) != 1 || deltas[0] != "4名です。" {
		t.Fatalf("JSON fallback failed: res=%#v deltas=%v err=%v", res, deltas, err)
	}
}
