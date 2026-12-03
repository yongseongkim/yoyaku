package phonebridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"yoyaku/internal/interpreter"
	"yoyaku/internal/pcm"
)

// textOnlyInterpreterBackend는 번역 모듈 안에서 STT(Transcribe)가 호출되지 않았음을 검증한다.
type textOnlyInterpreterBackend struct {
	judge     func(context.Context, interpreter.ChunkInput) (interpreter.Result, error)
	translate func(context.Context, interpreter.TranslationInput) (interpreter.Result, error)
}

func (b *textOnlyInterpreterBackend) Transcribe(context.Context, []byte, string, bool) (interpreter.Recognition, error) {
	return interpreter.Recognition{}, errors.New("STT must run in phonebridge, not inside interpreter")
}

func (b *textOnlyInterpreterBackend) Judge(ctx context.Context, in interpreter.ChunkInput, _ string) (interpreter.Result, error) {
	if b.judge != nil {
		return b.judge(ctx, in)
	}
	return interpreter.Result{Text: "R", PromptVersion: "test-judge"}, nil
}

func (b *textOnlyInterpreterBackend) Translate(ctx context.Context, in interpreter.TranslationInput, _ string) (interpreter.Result, error) {
	if b.translate != nil {
		return b.translate(ctx, in)
	}
	if in.Source == "ja-JP" {
		return interpreter.Result{Text: "사쿠라 식당입니다.", PromptVersion: "test-tr"}, nil
	}
	return interpreter.Result{Text: "2名で予約したいのですが。", PromptVersion: "test-tr"}, nil
}

type mockPhoneSink struct {
	mu     sync.Mutex
	frames [][]byte
	marks  []string
	clears int
	markCh chan string
}

func newMockPhoneSink() *mockPhoneSink {
	return &mockPhoneSink{markCh: make(chan string, 16)}
}

func (m *mockPhoneSink) SendPCMU(pcmu []byte) error {
	m.mu.Lock()
	m.frames = append(m.frames, append([]byte(nil), pcmu...))
	m.mu.Unlock()
	return nil
}

func (m *mockPhoneSink) SendMark(name string) error {
	m.mu.Lock()
	m.marks = append(m.marks, name)
	m.mu.Unlock()
	m.markCh <- name
	return nil
}

func (m *mockPhoneSink) SendClear() error {
	m.mu.Lock()
	m.clears++
	m.mu.Unlock()
	return nil
}

func toneWAV(seconds float64) []byte {
	n := int(seconds * 16000)
	samples := make([]float32, n)
	for i := range samples {
		samples[i] = float32(math.Sin(2*math.Pi*700*float64(i)/16000)) * 0.25
	}
	return pcm.Encode(samples)
}

func waitEvent(t *testing.T, ch <-chan interpreter.Event, kind string, pred func(interpreter.Event) bool) interpreter.Event {
	t.Helper()
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	for {
		select {
		case ev := <-ch:
			if ev["type"] == kind && (pred == nil || pred(ev)) {
				return ev
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for event %s", kind)
			return nil
		}
	}
}

func TestBridgeRunsSTTInPhoneModuleAndHandlesStopClear(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var clock atomic.Int64
	var sttCalls atomic.Int64
	session := interpreter.New(ctx, &textOnlyInterpreterBackend{}, "gemma26b", interpreter.Options{
		Now:             func() time.Time { return time.UnixMilli(clock.Load()) },
		CaptionDebounce: 2 * time.Millisecond,
		CaptionMaxWait:  5 * time.Millisecond,
	})
	stt := TranscriberFunc(func(_ context.Context, wav []byte, lang string, _ bool) (interpreter.Recognition, error) {
		sttCalls.Add(1)
		sec := float64(len(wav)-44) / 32000.0
		text := "2명으로 예약하려고 하는데요."
		if lang == "ja" {
			text = "さくら食堂です。"
		}
		return interpreter.Recognition{
			Text:          text,
			Words:         []interpreter.Word{{Word: text, Start: 0, End: math.Min(sec, 0.7)}},
			Language:      lang,
			PromptVersion: "test-stt",
		}, nil
	})
	var delivered []string
	var deliveredMu sync.Mutex
	synth := SynthesizerFunc(func(context.Context, string) ([]byte, error) { return toneWAV(0.4), nil })
	bridge := NewBridge(ctx, session, stt, synth, BridgeOptions{
		SilenceTick: -1,
		OnPhoneDelivered: func(ja string) {
			deliveredMu.Lock()
			delivered = append(delivered, ja)
			deliveredMu.Unlock()
		},
	})
	defer bridge.Close()

	phoneSink := newMockPhoneSink()
	bridge.AttachPhone(phoneSink)

	// 1) 전화 인바운드(8 kHz PCMU) -> 전화 모듈 STT -> 번역 모듈(Observe) -> 확정 한국어 자막
	pcmuIn, err := pcm.WAVToPCMU8k(toneWAV(1.0))
	if err != nil {
		t.Fatal(err)
	}
	for off := 0; off < len(pcmuIn); off += 160 {
		if err := bridge.ReceivePhonePCMU(pcmuIn[off : off+160]); err != nil {
			t.Fatal(err)
		}
	}
	waitEvent(t, bridge.Events(), "audio.processed", func(e interpreter.Event) bool { return e["track"] == "shop" })
	clock.Add(700)
	for i := 0; i < 12; i++ {
		if err := bridge.TickPhoneSilence(100); err != nil {
			t.Fatal(err)
		}
	}
	caption := waitEvent(t, bridge.Events(), "caption.update", func(e interpreter.Event) bool {
		return e["provisional"] == false
	})
	if caption["text"] != "사쿠라 식당입니다." || sttCalls.Load() < 2 {
		t.Fatalf("unexpected shop caption=%#v sttCalls=%d", caption, sttCalls.Load())
	}

	// 2) 사용자 한국어 입력 -> 전화 모듈 STT -> 번역 모듈 -> 일본어 TTS -> 전화 송출 후 중단(clear)
	userWAV := toneWAV(1.0)
	if err := bridge.SendUserAudio(interpreter.Audio{Track: "user", WindowID: "user-1", Sequence: 1, Samples: 16000, QuietMS: 900}, userWAV); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, bridge.Events(), "audio.processed", func(e interpreter.Event) bool { return e["track"] == "user" })
	clock.Add(700)
	if err := bridge.SendUserAudio(interpreter.Audio{Track: "user", WindowID: "user-1", Sequence: 2, Samples: 16000, QuietMS: 900}, userWAV); err != nil {
		t.Fatal(err)
	}
	firstMark := <-phoneSink.markCh
	if err := bridge.StopOutput("stop-1", ""); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, bridge.Events(), "playback.cancelled", nil)
	bridge.HandlePhoneMark(firstMark) // 취소된 세대의 늦은 mark는 무시해야 한다.

	deliveredMu.Lock()
	if len(delivered) != 0 {
		t.Fatalf("cancelled utterance reported as delivered: %v", delivered)
	}
	deliveredMu.Unlock()

	// 3) 새 세대 발화는 전화 재생 완료(mark 확인)까지 이어져야 한다.
	if err := bridge.SendUserAudio(interpreter.Audio{Track: "user", WindowID: "user-2", Sequence: 1, Samples: 16000, QuietMS: 900}, userWAV); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, bridge.Events(), "audio.processed", func(e interpreter.Event) bool { return e["window_id"] == "user-2" })
	clock.Add(700)
	if err := bridge.SendUserAudio(interpreter.Audio{Track: "user", WindowID: "user-2", Sequence: 2, Samples: 16000, QuietMS: 900}, userWAV); err != nil {
		t.Fatal(err)
	}
	secondMark := <-phoneSink.markCh
	bridge.HandlePhoneMark(secondMark)
	completed := waitEvent(t, bridge.Events(), "playback.completed", nil)
	if completed["text"] != "2名で予約したいのですが。" || completed["generation"] != 1 {
		t.Fatalf("unexpected playback.completed: %#v", completed)
	}
}

func TestIncrementalStreamSpeaksOnceToPhoneAndMockShopReplies(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// "2명으로" -> "2명으로 예약하려고" -> "2명으로 예약하려고 하는데요." 스트림에서
	// 전화 송출과 모의 매장 응답이 각각 한 번만 일어나야 한다.
	var clock atomic.Int64
	var shopCalls atomic.Int64
	var userStep atomic.Int64
	userTexts := []string{
		"2명으로",
		"2명으로",
		"2명으로 예약하려고",
		"2명으로 예약하려고",
		"2명으로 예약하려고 하는데요.",
		"2명으로 예약하려고 하는데요.",
	}
	session := interpreter.New(ctx, &textOnlyInterpreterBackend{
		judge: func(_ context.Context, in interpreter.ChunkInput) (interpreter.Result, error) {
			if in.Language == "ja-JP" || in.Text == "2명으로 예약하려고 하는데요." {
				return interpreter.Result{Text: "R"}, nil
			}
			return interpreter.Result{Text: "W"}, nil
		},
		translate: func(_ context.Context, in interpreter.TranslationInput) (interpreter.Result, error) {
			if in.Source == "ja-JP" {
				return interpreter.Result{Text: "알겠습니다. 몇 시를 원하시나요?"}, nil
			}
			return interpreter.Result{Text: "2名で予約したいのですが。"}, nil
		},
	}, "gemma26b", interpreter.Options{
		Now:             func() time.Time { return time.UnixMilli(clock.Load()) },
		CaptionDebounce: 2 * time.Millisecond,
		CaptionMaxWait:  5 * time.Millisecond,
	})
	stt := TranscriberFunc(func(_ context.Context, wav []byte, lang string, _ bool) (interpreter.Recognition, error) {
		sec := float64(len(wav)-44) / 32000.0
		if lang == "ja" {
			text := "かしこまりました。何時をご希望でしょうか。"
			return interpreter.Recognition{Text: text, Words: []interpreter.Word{{Word: text, Start: 0, End: math.Min(sec, 0.7)}}, Language: "ja"}, nil
		}
		idx := int(userStep.Add(1)) - 1
		if idx >= len(userTexts) {
			idx = len(userTexts) - 1
		}
		text := userTexts[idx]
		return interpreter.Recognition{Text: text, Words: []interpreter.Word{{Word: text, Start: 0, End: math.Min(sec, 0.7)}}, Language: "ko"}, nil
	})
	synth := SynthesizerFunc(func(context.Context, string) ([]byte, error) { return toneWAV(0.2), nil })

	var shop *MockShopPeer
	bridge := NewBridge(ctx, session, stt, synth, BridgeOptions{
		SilenceTick: -1,
		OnPhoneDelivered: func(ja string) {
			if shop != nil {
				shop.ReceiveCustomerSpeech(ja)
			}
		},
	})
	defer bridge.Close()

	line := NewLocalPhone(ctx, bridge.ReceivePhonePCMU, bridge.HandlePhoneMark, LocalPhoneOptions{FramePace: 2 * time.Millisecond})
	defer line.Close()
	bridge.AttachPhone(line)

	shopSpoke := make(chan string, 4)
	shop = NewMockShopPeer(ctx, "available", "", func(_ context.Context, sysPrompt string, history []ShopTurn) (string, error) {
		shopCalls.Add(1)
		if !strings.Contains(sysPrompt, "居酒屋") || len(history) == 0 || history[len(history)-1].Content != "2名で予約したいのですが。" {
			t.Errorf("unexpected mock shop input: prompt=%q history=%+v", sysPrompt, history)
		}
		return "かしこまりました。何時をご希望でしょうか。", nil
	}, synth, line, func(ev interpreter.Event) {
		if ev["type"] == "mock_shop.spoke" {
			shopSpoke <- asString(ev["text"])
		}
	})
	defer shop.Close()

	// 사용자 발화를 3단계("2명으로" -> "2명으로 예약하려고" -> "2명으로 예약하려고 하는데요.")로 전송
	userWAV := toneWAV(1.0)
	for seq := int64(1); seq <= 6; seq++ {
		if seq%2 == 0 {
			clock.Add(700)
		} else if seq > 1 {
			clock.Add(200)
		}
		if err := bridge.SendUserAudio(interpreter.Audio{Track: "user", WindowID: "user-1", Sequence: seq, Samples: 16000, QuietMS: 900}, userWAV); err != nil {
			t.Fatal(err)
		}
		waitEvent(t, bridge.Events(), "audio.processed", func(e interpreter.Event) bool { return e["track"] == "user" && e["sequence"] == seq })
	}

	// 전화 송출 완료(mark)와 모의 매장의 8 kHz 응답 송출 확인
	completed := waitEvent(t, bridge.Events(), "playback.completed", nil)
	if completed["text"] != "2名で予約したいのですが。" {
		t.Fatalf("unexpected playback.completed: %#v", completed)
	}
	select {
	case reply := <-shopSpoke:
		if reply != "かしこまりました。何時をご希望でしょうか。" {
			t.Fatalf("unexpected mock shop reply: %q", reply)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mock shop did not reply")
	}

	// 누적 6회 입력 동안 전화 전달(mark)과 모의 매장 호출이 각각 1회만 일어났는지 확인한다.
	// 모의 매장 응답이 다시 한국어 자막으로 돌아오는 왕복은 TestServerSingleNodeHTTPAndSSEWithMockShopEndToEnd에서 검증한다.
	if bridge.Stats().MarksCompleted != 1 || shopCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 phone delivery and 1 shop reply, got marks=%d shopCalls=%d", bridge.Stats().MarksCompleted, shopCalls.Load())
	}
}

func TestServerSingleNodeHTTPAndSSEWithMockShopEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var released atomic.Bool
	var shopPromptSeen atomic.Value
	var shopTurn atomic.Int64

	stt := TranscriberFunc(func(_ context.Context, wav []byte, lang string, _ bool) (interpreter.Recognition, error) {
		sec := float64(len(wav)-44) / 32000.0
		if lang == "ko" {
			text := "19시에 두 명 예약하고 싶은데요."
			return interpreter.Recognition{Text: text, Words: []interpreter.Word{{Word: text, Start: 0, End: math.Min(sec, 0.7)}}, Language: "ko"}, nil
		}
		text := "お電話ありがとうございます。リベラ渋谷でございます。"
		if shopTurn.Load() > 0 {
			text = "19時は満席ですが、20時でしたらご用意できます。"
		}
		return interpreter.Recognition{Text: text, Words: []interpreter.Word{{Word: text, Start: 0, End: math.Min(sec, 0.7)}}, Language: "ja"}, nil
	})

	logDir := t.TempDir()
	srv := NewServer(ctx, ServerConfig{
		Root:   "../..",
		LogDir: logDir,
		AcquireLive: func(context.Context) (func(), string, error) {
			return func() { released.Store(true) }, "gemma26b", nil
		},
		NewTranslator: func(sctx context.Context, model string) (Translator, error) {
			return interpreter.New(sctx, &textOnlyInterpreterBackend{
				translate: func(_ context.Context, in interpreter.TranslationInput) (interpreter.Result, error) {
					if in.Source == "ko-KR" {
						return interpreter.Result{Text: "19時に2名で予約したいのですが。"}, nil
					}
					if strings.Contains(in.Text, "20時") {
						return interpreter.Result{Text: "19시는 만석이고 20시면 준비해 드릴 수 있습니다."}, nil
					}
					return interpreter.Result{Text: "전화 주셔서 감사합니다. 리베라 시부야입니다."}, nil
				},
			}, model, interpreter.Options{
				StableFor:       60 * time.Millisecond,
				CaptionDebounce: 5 * time.Millisecond,
				CaptionMaxWait:  20 * time.Millisecond,
			}), nil
		},
		Transcriber: stt,
		Synthesizer: SynthesizerFunc(func(context.Context, string) ([]byte, error) {
			return toneWAV(1.0), nil
		}),
		ShopReply: func(_ context.Context, sysPrompt string, history []ShopTurn) (string, error) {
			shopPromptSeen.Store(sysPrompt)
			shopTurn.Add(1)
			return "19時は満席ですが、20時でしたらご用意できます。", nil
		},
		PhoneOptions: LocalPhoneOptions{FramePace: 2 * time.Millisecond},
	})
	defer srv.Close()
	httpSrv := httptest.NewServer(srv)
	defer httpSrv.Close()

	// 1) "19시 만석 · 20시 제안" 상황으로 통화 시작 (자동 첫 인사 포함)
	resp, err := http.Post(httpSrv.URL+"/api/phone/calls", "application/json", strings.NewReader(`{"auto_greeting":true,"mock_shop_enabled":true,"shop_scenario":"full-19-alt-20"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("create call status = %d", resp.StatusCode)
	}
	var created map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	callID := created["id"].(string)

	// 2) SSE 구독 -> 매장 첫 인사 8 kHz PCMU가 한국어 자막으로 번역되어 도착해야 한다.
	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, "GET", httpSrv.URL+"/api/phone/calls/"+callID+"/events", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	evCh := make(chan map[string]any, 128)
	go func() {
		scanner := bufio.NewScanner(sseResp.Body)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "data: ") {
				var ev map[string]any
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) == nil {
					evCh <- ev
				}
			}
		}
	}()
	readSSE := func(kind string, pred func(map[string]any) bool) map[string]any {
		t.Helper()
		timer := time.NewTimer(6 * time.Second)
		defer timer.Stop()
		for {
			select {
			case ev := <-evCh:
				if ev["type"] == kind && (pred == nil || pred(ev)) {
					return ev
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for SSE %s", kind)
				return nil
			}
		}
	}

	readSSE("ready", nil)
	greeting := readSSE("caption.update", func(e map[string]any) bool { return e["provisional"] == false })
	if greeting["text"] != "전화 주셔서 감사합니다. 리베라 시부야입니다." {
		t.Fatalf("unexpected greeting caption: %#v", greeting)
	}

	// 3) 사용자 한국어 마이크 WAV 전송 -> 일본어 송출 완료 -> 로컬 LLM 모의 매장의 20시 제안 -> 다시 한국어 자막 도착 확인
	userWAV := toneWAV(1.0)
	postMic := func(seq string) {
		req, _ := http.NewRequest("POST", httpSrv.URL+"/api/phone/calls/"+callID+"/audio", bytes.NewReader(userWAV))
		req.Header.Set("Content-Type", "audio/wav")
		req.Header.Set("X-Window-ID", "user-1")
		req.Header.Set("X-Sequence", seq)
		req.Header.Set("X-Quiet-MS", "900")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 202 {
			t.Fatalf("audio post status = %d", r.StatusCode)
		}
	}
	postMic("1")
	readSSE("audio.processed", func(e map[string]any) bool { return e["track"] == "user" && e["sequence"] == float64(1) })
	time.Sleep(80 * time.Millisecond)
	postMic("2")

	readSSE("playback.completed", nil)
	replyCaption := readSSE("caption.update", func(e map[string]any) bool {
		return e["provisional"] == false && e["text"] == "19시는 만석이고 20시면 준비해 드릴 수 있습니다."
	})
	if replyCaption == nil {
		t.Fatal("missing mock shop reply caption")
	}
	if prompt, _ := shopPromptSeen.Load().(string); !strings.Contains(prompt, "19時は満席") {
		t.Fatalf("selected scenario prompt not passed to mock shop: %q", prompt)
	}

	// 4) 통화 종료 시 리소스와 세션 잠금 해제 확인
	endResp, err := http.Post(httpSrv.URL+"/api/phone/calls/"+callID+"/end", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	endResp.Body.Close()
	if endResp.StatusCode != 200 || !released.Load() {
		t.Fatalf("end call failed: status=%d released=%v", endResp.StatusCode, released.Load())
	}

	// 5) 설정(real_phone_ready=false), 파일 로그(module-comm.jsonl), 대화 히스토리(원어+번역), 녹음 WAV 파일과 경로 검증 확인
	cfgResp, err := http.Get(httpSrv.URL + "/api/phone/config")
	if err != nil {
		t.Fatal(err)
	}
	var cfgData map[string]any
	if err := json.NewDecoder(cfgResp.Body).Decode(&cfgData); err != nil {
		t.Fatal(err)
	}
	cfgResp.Body.Close()
	if cfgResp.StatusCode != 200 || cfgData["real_phone_ready"] != false {
		t.Fatalf("unexpected phone config: status=%d data=%#v", cfgResp.StatusCode, cfgData)
	}
	for _, asset := range []string{"/phone", "/phone.js", "/phone.css"} {
		r, err := http.Get(httpSrv.URL + asset)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 200 {
			t.Fatalf("asset %s status = %d", asset, r.StatusCode)
		}
	}

	histResp, err := http.Get(httpSrv.URL + "/api/phone/history")
	if err != nil {
		t.Fatal(err)
	}
	defer histResp.Body.Close()
	var histList struct {
		Sessions []SessionMeta `json:"sessions"`
	}
	if err := json.NewDecoder(histResp.Body).Decode(&histList); err != nil {
		t.Fatal(err)
	}
	if len(histList.Sessions) != 1 || histList.Sessions[0].ID != callID {
		t.Fatalf("unexpected history list: %+v", histList.Sessions)
	}

	detailResp, err := http.Get(httpSrv.URL + "/api/phone/history/" + callID)
	if err != nil {
		t.Fatal(err)
	}
	defer detailResp.Body.Close()
	var detail SessionDetail
	if err := json.NewDecoder(detailResp.Body).Decode(&detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Logs) < 10 {
		t.Fatalf("expected detailed module communication logs, got %d", len(detail.Logs))
	}
	hops := map[string]bool{}
	for _, entry := range detail.Logs {
		hops[entry.From+"->"+entry.To] = true
	}
	for _, wantHop := range []string{
		"browser->phone_module",
		"phone_module->stt",
		"stt->phone_module",
		"phone_module->translator",
		"translator->phone_module",
		"phone_module->tts",
		"phone_module->phone_line",
		"phone_line->phone_module",
		"phone_line->mock_shop",
		"mock_shop->local_llm",
		"local_llm->mock_shop",
		"mock_shop->phone_line",
	} {
		if !hops[wantHop] {
			t.Errorf("missing inter-module hop %q in file log; saw %v", wantHop, hops)
		}
	}

	var hasUserTurn, hasShopTurn bool
	for _, turn := range detail.Meta.Turns {
		if turn.Track == "user" && turn.Original != "" && turn.Translated != "" {
			hasUserTurn = true
		}
		if turn.Track == "shop" && turn.Original != "" && turn.Translated != "" {
			hasShopTurn = true
		}
	}
	if !hasUserTurn || !hasShopTurn {
		t.Fatalf("expected both user and shop bilingual turns in meta, got %+v", detail.Meta.Turns)
	}

	clipKinds := map[string]string{}
	for _, clip := range detail.Meta.AudioFiles {
		clipKinds[clip.Kind] = clip.Filename
	}
	for _, wantKind := range []string{
		"user_mic",
		"user_phone_out",
		"shop_phone_in",
		"session_user_mic",
		"session_phone_outbound",
		"session_phone_inbound",
	} {
		fname, ok := clipKinds[wantKind]
		if !ok {
			t.Errorf("missing recorded WAV kind %q; have %v", wantKind, clipKinds)
			continue
		}
		wavResp, err := http.Get(httpSrv.URL + "/api/phone/history/" + callID + "/audio/" + fname)
		if err != nil {
			t.Fatal(err)
		}
		var wavBuf bytes.Buffer
		_, _ = wavBuf.ReadFrom(wavResp.Body)
		wavResp.Body.Close()
		if wavResp.StatusCode != 200 || wavBuf.Len() <= 44 || string(wavBuf.Bytes()[:4]) != "RIFF" {
			t.Fatalf("invalid WAV download for %s: status=%d len=%d", fname, wavResp.StatusCode, wavBuf.Len())
		}
	}

	logResp, err := http.Get(httpSrv.URL + "/api/phone/history/" + callID + "/log?download=1")
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	_, _ = logBuf.ReadFrom(logResp.Body)
	logResp.Body.Close()
	if logResp.StatusCode != 200 || !strings.Contains(logBuf.String(), `"translator.observe"`) {
		t.Fatalf("invalid JSONL log download: status=%d len=%d", logResp.StatusCode, logBuf.Len())
	}

	// 경로 우회(path traversal) 차단 확인
	badResp, err := http.Get(httpSrv.URL + "/api/phone/history/" + callID + "/audio/..meta.json")
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != 404 {
		t.Fatalf("expected 404 for invalid audio filename, got %d", badResp.StatusCode)
	}
}

func TestReservationTrackerDefersWhenBusyAndPersistsSummaryAndWarnings(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec, err := NewSessionRecorder(t.TempDir(), "", SessionMeta{ID: "call-20261130-summary01", Model: "gemma26b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Finalize("completed", BridgeStats{})

	// 경고 이벤트가 세션 메타의 턴에 저장되는지 확인한다.
	rec.RecordTurnEvent(interpreter.Event{
		"type":        "tts.request",
		"track":       "user",
		"segment_id":  "user-1",
		"source_text": "14일이 아니라 24일입니다.",
		"text":        "24日ではなく24日です。",
		"warnings": []interpreter.Warning{{
			Code:     "number_mismatch",
			Severity: "warn",
			Message:  "원문의 숫자(14)가 번역에서 빠지거나 바뀌었을 수 있습니다. 원문을 확인해 주세요.",
		}},
	})

	var calls atomic.Int64
	gotEv := make(chan interpreter.Event, 4)
	tracker := NewReservationTracker(ctx, "gemma26b", func(_ context.Context, turns []interpreter.Turn, _ string) (ReservationSummary, error) {
		if calls.Add(1) == 1 {
			return ReservationSummary{}, interpreter.ErrDeferred
		}
		return ReservationSummary{
			Status:    "requested",
			Date:      "11월 24일",
			PartySize: "4명",
			Name:      "강유리",
		}, nil
	}, 10*time.Millisecond, rec, func(ev interpreter.Event) {
		gotEv <- ev
	})
	tracker.retryDelay = 15 * time.Millisecond
	defer tracker.Close()

	tracker.RecordEvent(interpreter.Event{"type": "source.commit", "track": "shop", "window_id": "shop-1", "text": "何名様でしょうか。"})
	tracker.RecordEvent(interpreter.Event{"type": "source.commit", "track": "user", "window_id": "user-1", "text": "11월 24일 네 명, 강유리입니다."})

	select {
	case ev := <-gotEv:
		if ev["type"] != "reservation.summary" {
			t.Fatalf("unexpected event: %#v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reservation.summary after ErrDeferred retry")
	}
	if calls.Load() < 2 {
		t.Fatalf("expected retry after ErrDeferred, calls=%d", calls.Load())
	}

	meta, _ := rec.Snapshot(BridgeStats{})
	if meta.ReservationSummary == nil || meta.ReservationSummary.Status != "requested" || meta.ReservationSummary.Date != "11월 24일" || meta.ReservationSummary.PartySize != "4명" {
		t.Fatalf("reservation summary not persisted: %+v", meta.ReservationSummary)
	}
	if len(meta.Turns) != 1 || len(meta.Turns[0].Warnings) != 1 || meta.Turns[0].Warnings[0].Code != "number_mismatch" {
		t.Fatalf("turn warnings not persisted: %+v", meta.Turns)
	}
}

func TestMultiChunkStreamingTTSCallsOnPhoneDeliveredOnceAndAutoBargeInPreservesAudio(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var clock atomic.Int64
	backend := &textOnlyInterpreterBackend{
		translate: func(_ context.Context, in interpreter.TranslationInput) (interpreter.Result, error) {
			if strings.Contains(in.Text, "카운터") {
				if in.OnDelta != nil {
					in.OnDelta("11月14日の19時に2名で予約したいのですが。")
					in.OnDelta("席はカウンターでお願いします。")
				}
				return interpreter.Result{Text: "11月14日の19時に2名で予約したいのですが。席はカウンターでお願いします。"}, nil
			}
			if in.OnDelta != nil {
				in.OnDelta("4名です。")
			}
			return interpreter.Result{Text: "4名です。"}, nil
		},
	}
	opts := interpreter.LowLatencyOptions()
	opts.Now = func() time.Time { return time.UnixMilli(clock.Load()) }
	session := interpreter.New(ctx, backend, "gemma26b", opts)

	var sttIdx atomic.Int64
	stt := TranscriberFunc(func(_ context.Context, wav []byte, lang string, _ bool) (interpreter.Recognition, error) {
		sec := float64(len(wav)-44) / 32000.0
		text := "11월 14일 19시에 2명 예약하고 싶어요. 자리는 카운터로 부탁해요."
		if sttIdx.Load() >= 1 {
			text = "아니, 4명이요."
		}
		return interpreter.Recognition{
			Text:  text,
			Words: []interpreter.Word{{Word: text, Start: 0, End: math.Min(sec, 0.4)}},
		}, nil
	})
	synth := SynthesizerFunc(func(context.Context, string) ([]byte, error) { return toneWAV(0.25), nil })

	var delivered []string
	var deliveredMu sync.Mutex
	bridge := NewBridge(ctx, session, stt, synth, BridgeOptions{
		SilenceTick: -1,
		AutoBargeIn: true,
		BargeInMS:   200,
		OnPhoneDelivered: func(ja string) {
			deliveredMu.Lock()
			delivered = append(delivered, ja)
			deliveredMu.Unlock()
		},
	})
	defer bridge.Close()

	sink := newMockPhoneSink()
	bridge.AttachPhone(sink)

	// 1) 다문장 발화를 절 단위 스트리밍 TTS로 송출 -> 2개의 mark가 순차 전달되지만
	//    OnPhoneDelivered는 마지막 절(final_chunk=true) 완료 시 전체 문장으로 딱 1회만 호출되어야 한다.
	wav := toneWAV(0.6)
	if err := bridge.SendUserAudio(interpreter.Audio{Track: "user", WindowID: "user-1", Sequence: 1, Samples: 9600, QuietMS: 520}, wav); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, bridge.Events(), "audio.processed", func(e interpreter.Event) bool { return e["sequence"] == int64(1) })
	clock.Add(400)
	if err := bridge.SendUserAudio(interpreter.Audio{Track: "user", WindowID: "user-1", Sequence: 2, Samples: 9600, QuietMS: 520}, wav); err != nil {
		t.Fatal(err)
	}

	mark1 := <-sink.markCh
	bridge.HandlePhoneMark(mark1)
	comp1 := waitEvent(t, bridge.Events(), "playback.completed", nil)
	if comp1["final_chunk"] != false {
		t.Fatalf("expected non-final chunk 0 completion, got %#v", comp1)
	}
	deliveredMu.Lock()
	if len(delivered) != 0 {
		t.Fatalf("OnPhoneDelivered fired prematurely on non-final chunk: %v", delivered)
	}
	deliveredMu.Unlock()

	mark2 := <-sink.markCh
	if mark1 == mark2 {
		t.Fatalf("multi-chunk marks collided: %s", mark1)
	}
	bridge.HandlePhoneMark(mark2)
	comp2 := waitEvent(t, bridge.Events(), "playback.completed", nil)
	if comp2["final_chunk"] != true {
		t.Fatalf("expected final chunk completion, got %#v", comp2)
	}
	deliveredMu.Lock()
	if len(delivered) != 1 || delivered[0] != "11月14日の19時に2名で予約したいのですが。席はカウンターでお願いします。" {
		t.Fatalf("unexpected OnPhoneDelivered calls: %v", delivered)
	}
	deliveredMu.Unlock()

	// 2) 다음 발화 송출 도중 사용자가 말을 시작하면 AutoBargeIn이 clear를 보내고 앞부분 오디오를 버리지 않는다.
	if err := bridge.SendUserAudio(interpreter.Audio{Track: "user", WindowID: "user-2", Sequence: 1, Samples: 9600, QuietMS: 520}, wav); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, bridge.Events(), "audio.processed", func(e interpreter.Event) bool { return e["window_id"] == "user-2" && e["sequence"] == int64(1) })
	clock.Add(400)
	if err := bridge.SendUserAudio(interpreter.Audio{Track: "user", WindowID: "user-2", Sequence: 2, Samples: 9600, QuietMS: 520}, wav); err != nil {
		t.Fatal(err)
	}
	<-sink.markCh // 재생 중(pendingMarks 활성) 상태

	sttIdx.Store(1)
	voiceFrame := make([]float32, 1600) // 100 ms, RMS ~0.18 (>= 0.022)
	for i := range voiceFrame {
		voiceFrame[i] = float32(math.Sin(2*math.Pi*600*float64(i)/16000)) * 0.25
	}
	for i := 0; i < 3; i++ { // 300 ms >= BargeInMS(200 ms)
		if err := bridge.FeedUserPCM(voiceFrame); err != nil {
			t.Fatal(err)
		}
	}
	waitEvent(t, bridge.Events(), "playback.cancelled", nil)
	stats := bridge.Stats()
	if stats.BargeIns < 1 || stats.ClearsSent < 1 {
		t.Fatalf("auto barge-in did not trigger clear: %+v", stats)
	}
	// 바지인 직후 앞 300 ms 발화가 보존되어 있어야, 200 ms 음성만 덧붙여도 MinAudioMS(450 ms)를 넘어
	// 새 세대(generation=1)에서 "4名です。"가 정상 확정·전달된다(버려졌다면 200 ms만으로는 전송되지 않는다).
	for i := 0; i < 2; i++ {
		if err := bridge.FeedUserPCM(voiceFrame); err != nil {
			t.Fatal(err)
		}
	}
	proc1 := waitEvent(t, bridge.Events(), "audio.processed", func(e interpreter.Event) bool { return e["track"] == "user" && e["sequence"] == int64(1) })
	if proc1["reason"] != "processed" {
		t.Fatalf("expected user-3 seq=1 to be processed, got %#v", proc1)
	}
	silenceFrame := make([]float32, 1600)
	// 무음을 단계적으로 공급해 IntervalMS(350 ms)와 QuietFor(500 ms)·StableFor(350 ms)를 충족시킨다.
	for i := 0; i < 4; i++ { // 400 ms 무음 -> seq=2 전송
		if err := bridge.FeedUserPCM(silenceFrame); err != nil {
			t.Fatal(err)
		}
	}
	waitEvent(t, bridge.Events(), "audio.processed", func(e interpreter.Event) bool { return e["track"] == "user" && e["sequence"] == int64(2) })
	clock.Add(400)
	for i := 0; i < 4; i++ { // 누적 800 ms 무음 (>= QuietFor 500 ms) -> seq=3 전송 및 R 확정
		if err := bridge.FeedUserPCM(silenceFrame); err != nil {
			t.Fatal(err)
		}
	}
	var mark3 string
	select {
	case mark3 = <-sink.markCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for generation-1 mark after barge-in")
	}
	bridge.HandlePhoneMark(mark3)
	comp3 := waitEvent(t, bridge.Events(), "playback.completed", nil)
	if comp3["text"] != "4名です。" || comp3["generation"] != 1 {
		t.Fatalf("barge-in preserved speech did not complete on generation 1: %#v", comp3)
	}
}

func TestNewServerRecoversStaleInProgressSessionsOnStartup(t *testing.T) {
	logDir := t.TempDir()
	rec, err := NewSessionRecorder(logDir, "", SessionMeta{
		ID:     "call-20261203-stale001",
		Status: "in-progress",
		Model:  "gemma26b",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Finalize 없이 프로세스가 비정상 종료된 잔여 세션을 재현한다.
	_ = rec.logFile.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := NewServer(ctx, ServerConfig{LogDir: logDir})
	defer srv.Close()

	sessions, err := ListSessionHistory(logDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].Status != "interrupted" || sessions[0].EndedAt == "" {
		t.Fatalf("expected stale in-progress session to be marked interrupted on startup, got %+v", sessions)
	}
	// 서버를 다시 띄워도 이미 interrupted인 세션이 그대로 수렴해야 한다(멱등성).
	srv2 := NewServer(ctx, ServerConfig{LogDir: logDir})
	defer srv2.Close()
	sessions2, err := ListSessionHistory(logDir)
	if err != nil || len(sessions2) != 1 || sessions2[0].Status != "interrupted" {
		t.Fatalf("stale recovery is not idempotent: %+v err=%v", sessions2, err)
	}
}

func TestStreamBufferAccumulatesAndConsumesPrefix(t *testing.T) {
	b := NewStreamBuffer("shop", BufferOptions{IntervalMS: 900, MinAudioMS: 900, QuietConfirmMS: 900})
	voiceFrame := make([]float32, 1600)
	for i := range voiceFrame {
		voiceFrame[i] = float32(math.Sin(2*math.Pi*600*float64(i)/16000)) * 0.25
	}
	silentFrame := make([]float32, 1600)
	var first *AudioWindow
	for i := 0; i < 12; i++ {
		w, err := b.Add(voiceFrame)
		if err != nil {
			t.Fatal(err)
		}
		if w != nil && first == nil {
			first = w
		}
	}
	if first == nil || first.Meta.WindowID != "shop-1" || first.Meta.Sequence != 1 || first.Meta.Samples < 14400 {
		t.Fatalf("unexpected first window: %#v", first)
	}
	// 앞부분 8,000샘플만 덜어내면 다음 윈도우 ID(shop-2)로 넘어가고 뒷부분 오디오를 남겨야 한다.
	b.Ack(first.Meta.WindowID, first.Meta.Sequence, "processed")
	next := b.Consume("shop-1", 8000)
	if b.WindowID() != "shop-2" || !b.HasAudio() {
		t.Fatalf("tail audio lost after prefix consume: id=%s hasAudio=%v", b.WindowID(), b.HasAudio())
	}
	if next != nil && next.Meta.WindowID != "shop-2" {
		t.Fatalf("unexpected window after consume: %#v", next)
	}
	// 남은 오디오를 모두 덜어내면 버퍼가 비고 이후 무음은 프리버퍼로만 쌓인다.
	b.Discard("")
	if b.HasAudio() {
		t.Fatal("expected empty buffer after discard")
	}
	if w, err := b.Add(silentFrame); err != nil || w != nil {
		t.Fatalf("silence triggered send: %#v %v", w, err)
	}
}

func TestBuildAndParseReservationSummary(t *testing.T) {
	payload, err := BuildSummaryPayload([]interpreter.Turn{
		{Speaker: "shop", Text: "何名様でしょうか。"},
		{Speaker: "user", Text: "4명이고 강유리입니다."},
		{Speaker: "invalid", Text: "ignored"},
	})
	if err != nil || !strings.Contains(payload, "何名様でしょうか。") || strings.Contains(payload, "ignored") {
		t.Fatalf("unexpected summary payload: %q err=%v", payload, err)
	}
	raw := "```json\n{\"status\":\"requested\",\"date\":\"12월 5일\",\"time\":\"19:30\",\"party_size\":\"4명\",\"seating\":\"카운터\",\"name\":\"강유리\",\"allergies\":\"메밀\"}\n```"
	sum, err := ParseReservationSummary(raw)
	if err != nil || sum.Status != "requested" || sum.PartySize != "4명" || sum.Name != "강유리" || sum.Allergies != "메밀" {
		t.Fatalf("unexpected parsed summary: %+v err=%v", sum, err)
	}
	fallback, err := ParseReservationSummary(`{"status":"unknown_status","party_size":"2명"}`)
	if err != nil || fallback.Status != "unconfirmed" {
		t.Fatalf("unexpected status fallback: %+v err=%v", fallback, err)
	}
}

func TestServerCreateCallMapsSentinelSessionBusyTo409(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := NewServer(ctx, ServerConfig{
		AcquireLive: func(context.Context) (func(), string, error) {
			return nil, "", fmt.Errorf("locked: %w", ErrSessionBusy)
		},
	})
	defer srv.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/phone/calls", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for ErrSessionBusy, got %d body=%s", rec.Code, rec.Body.String())
	}
}
