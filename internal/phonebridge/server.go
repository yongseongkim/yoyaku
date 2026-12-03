package phonebridge

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"yoyaku/internal/interpreter"
	"yoyaku/internal/pcm"
)

// ErrSessionBusy는 다른 실시간 통역(/live·/phone)이나 모델 전환이 이미 점유 중이어서 통화를 시작할 수 없을 때 반환한다.
var ErrSessionBusy = errors.New("이미 진행 중인 실시간 통역 세션이 있습니다.")

type ServerConfig struct {
	Root string
	// AcquireLive는 웹 앱의 단일 실시간 통역 잠금을 얻고 활성 모델 ID를 반환한다.
	AcquireLive func(ctx context.Context) (release func(), model string, err error)
	// NewTranslator는 순수 텍스트 스트림 번역 모듈(Translator 인터페이스)을 생성한다.
	NewTranslator func(ctx context.Context, model string) (Translator, error)
	Transcriber   Transcriber
	Synthesizer   Synthesizer
	ShopReply     ShopReplyFunc
	// Summarize가 설정되면 확정된 대화에서 유휴 시점에만 사용자 참고용 예약 요약 카드를 비동기로 갱신한다.
	Summarize       SummarizeFunc
	SummaryDebounce time.Duration
	PhoneOptions    LocalPhoneOptions
	// LogDir은 세션별 모듈 통신 파일 로그(JSONL)와 WAV 녹음을 저장할 디렉터리다.
	// 비어 있고 Root가 있으면 <Root>/.artifacts/phone-sessions 를 사용한다.
	LogDir string
}

type shopSample struct {
	Label string `json:"label"`
	JA    string `json:"ja"`
	KO    string `json:"ko"`
}

var quickShopSamples = []shopSample{
	{Label: "가게 인사", JA: "はい、お電話ありがとうございます。居酒屋さくらでございます。", KO: "네, 전화 주셔서 감사합니다. 이자카야 사쿠라입니다."},
	{Label: "날짜·인원 질문", JA: "かしこまりました。ご希望の日時と何名様でしょうか。", KO: "알겠습니다. 원하시는 날짜·시간과 몇 분이신가요?"},
	{Label: "확인 대기", JA: "空席状況をお調べいたしますので、少々お待ちください。", KO: "빈자리를 확인하겠습니다. 잠시만 기다려 주세요."},
	{Label: "대체 시간 제안", JA: "19時は満席ですが、19時半でしたらお席をご用意できます。いかがでしょうか。", KO: "19시는 만석이고 19시 반이면 자리를 준비할 수 있습니다. 어떠세요?"},
	{Label: "성함·연락처 요청", JA: "恐れ入りますが、お客様のお名前とお電話番号をお伺いしてもよろしいでしょうか。", KO: "죄송하지만 성함과 전화번호를 여쭤봐도 될까요?"},
	{Label: "예약 복창·접수", JA: "12月5日19時から4名様、キム様のご予約で承りました。当日お待ちしております。", KO: "12월 5일 19시 4명 김 님으로 예약 접수했습니다. 당일에 뵙겠습니다."},
}

type bridgedCall struct {
	mu              sync.Mutex
	id              string
	model           string
	status          string
	mockShopEnabled bool
	shopScenario    string
	shopSituation   string
	bridge          *Bridge
	line            *LocalPhone
	shop            *MockShopPeer
	summary         *ReservationTracker
	recorder        *SessionRecorder
	release         func()
	subscribers     map[chan interpreter.Event]struct{}
	closed          bool
	cancel          context.CancelFunc
}

// Server는 WebSocket 없이 일반 HTTP와 SSE(EventSource)만으로 /phone UI와
// 단일 노드 전화 모듈(STT + TTS + LocalPhone + MockShopPeer) 및 번역 모듈(Translator)을 연결한다.
type Server struct {
	ctx    context.Context
	cancel context.CancelFunc
	cfg    ServerConfig
	logDir string
	mu     sync.Mutex
	active *bridgedCall
	calls  map[string]*bridgedCall
	closed bool
}

func NewServer(parent context.Context, cfg ServerConfig) *Server {
	ctx, cancel := context.WithCancel(parent)
	logDir := cfg.LogDir
	if logDir == "" && cfg.Root != "" {
		logDir = filepath.Join(cfg.Root, ".artifacts", "phone-sessions")
	}
	if logDir != "" {
		_ = RecoverStaleSessions(logDir)
	}
	return &Server{
		ctx:    ctx,
		cancel: cancel,
		cfg:    cfg,
		logDir: logDir,
		calls:  map[string]*bridgedCall{},
	}
}

func randomID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("call-%s-%s", time.Now().Format("20060102-150405"), hex.EncodeToString(b))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return origin == "" || origin == "http://"+r.Host || origin == "https://"+r.Host
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if r.Method == http.MethodGet {
		switch path {
		case "/phone":
			w.Header().Set("Cache-Control", "no-store")
			http.ServeFile(w, r, filepath.Join(s.cfg.Root, "public", "phone.html"))
			return
		case "/phone.js":
			w.Header().Set("Cache-Control", "no-store")
			http.ServeFile(w, r, filepath.Join(s.cfg.Root, "public", "phone.js"))
			return
		case "/phone-history.js":
			w.Header().Set("Cache-Control", "no-store")
			http.ServeFile(w, r, filepath.Join(s.cfg.Root, "public", "phone-history.js"))
			return
		case "/phone.css":
			w.Header().Set("Cache-Control", "no-store")
			http.ServeFile(w, r, filepath.Join(s.cfg.Root, "public", "phone.css"))
			return
		case "/api/phone/config":
			logDirDisplay := s.logDir
			if s.cfg.Root != "" && s.logDir != "" {
				if rel, err := filepath.Rel(s.cfg.Root, s.logDir); err == nil && !strings.HasPrefix(rel, "..") {
					logDirDisplay = filepath.ToSlash(rel)
				}
			}
			writeJSON(w, 200, map[string]any{
				"mode":             "single-node-bridge",
				"real_phone_ready": false,
				"mock_shop_ready":  s.cfg.ShopReply != nil,
				"shop_scenarios":   ShopScenarios,
				"shop_samples":     quickShopSamples,
				"audio_encoding":   "audio/x-mulaw",
				"sample_rate":      8000,
				"log_dir":          logDirDisplay,
			})
			return
		case "/api/phone/active":
			s.mu.Lock()
			active := s.active
			s.mu.Unlock()
			if active == nil {
				writeJSON(w, 200, map[string]any{"active": nil})
				return
			}
			writeJSON(w, 200, map[string]any{"active": s.snapshot(active)})
			return
		case "/api/phone/history":
			s.handleListHistory(w)
			return
		}
		if strings.HasPrefix(path, "/api/phone/history/") {
			s.handleHistoryRoute(w, r, strings.TrimPrefix(path, "/api/phone/history/"))
			return
		}
	}

	if r.Method == http.MethodPost && strings.HasPrefix(path, "/api/phone/") && !sameOrigin(r) {
		writeError(w, 403, "같은 화면에서 요청해 주세요.")
		return
	}
	if r.Method == http.MethodPost && path == "/api/phone/calls" {
		s.handleCreateCall(w, r)
		return
	}
	if strings.HasPrefix(path, "/api/phone/calls/") {
		parts := strings.Split(strings.TrimPrefix(path, "/api/phone/calls/"), "/")
		call := s.getCall(parts[0])
		if call == nil {
			writeError(w, 404, "통화 세션을 찾을 수 없습니다.")
			return
		}
		if r.Method == http.MethodGet && len(parts) == 1 {
			writeJSON(w, 200, s.snapshot(call))
			return
		}
		if r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "events" {
			s.handleEvents(w, r, call)
			return
		}
		if r.Method == http.MethodPost && len(parts) == 2 {
			switch parts[1] {
			case "audio":
				s.handleUserAudio(w, r, call)
				return
			case "end":
				s.handleEndCall(w, r, call)
				return
			case "stop":
				s.handleStopOutput(w, r, call)
				return
			case "inject-phone":
				s.handleInjectPhone(w, r, call)
				return
			case "inject-user":
				s.handleInjectUser(w, r, call)
				return
			case "shop-say":
				s.handleShopSay(w, r, call)
				return
			}
		}
	}
	writeError(w, 404, "요청을 찾을 수 없습니다.")
}

func (s *Server) getCall(id string) *bridgedCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[id]
}

func (s *Server) snapshot(c *bridgedCall) map[string]any {
	c.mu.Lock()
	out := map[string]any{
		"id":                c.id,
		"model":             c.model,
		"status":            c.status,
		"mock_shop_enabled": c.mockShopEnabled,
		"shop_scenario":     c.shopScenario,
		"shop_situation":    c.shopSituation,
		"closed":            c.closed,
	}
	bridge := c.bridge
	rec := c.recorder
	c.mu.Unlock()
	if rec != nil {
		out["log_path"] = rec.LogPath()
	}
	if bridge != nil {
		out["stats"] = bridge.Stats()
	}
	return out
}

func (s *Server) handleCreateCall(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AutoGreeting    *bool  `json:"auto_greeting"`
		AutoBargeIn     *bool  `json:"auto_barge_in"`
		MockShopEnabled *bool  `json:"mock_shop_enabled"`
		ShopScenario    string `json:"shop_scenario"`
		ShopSituation   string `json:"shop_situation"`
	}
	if r.Body != nil {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16384))
		if err != nil {
			writeError(w, 400, "요청이 너무 큽니다.")
			return
		}
		if len(strings.TrimSpace(string(data))) > 0 {
			if err := json.Unmarshal(data, &body); err != nil {
				writeError(w, 400, "JSON 형식이 올바르지 않습니다.")
				return
			}
		}
	}
	autoGreeting := true
	if body.AutoGreeting != nil {
		autoGreeting = *body.AutoGreeting
	}
	autoBargeIn := true
	if body.AutoBargeIn != nil {
		autoBargeIn = *body.AutoBargeIn
	}
	mockShopEnabled := s.cfg.ShopReply != nil
	if body.MockShopEnabled != nil {
		mockShopEnabled = *body.MockShopEnabled && s.cfg.ShopReply != nil
	}
	preset := findShopScenario(body.ShopScenario)
	situation := strings.TrimSpace(body.ShopSituation)
	if situation == "" {
		situation = preset.Situation
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		writeError(w, 503, "전화 브리지가 종료되었습니다.")
		return
	}
	if s.active != nil {
		s.mu.Unlock()
		writeError(w, 409, "이미 진행 중인 전화 통역 세션이 있습니다.")
		return
	}
	s.mu.Unlock()

	release := func() {}
	modelName := ""
	if s.cfg.AcquireLive != nil {
		var err error
		release, modelName, err = s.cfg.AcquireLive(r.Context())
		if err != nil {
			status := 503
			if errors.Is(err, ErrSessionBusy) {
				status = 409
			}
			writeError(w, status, err.Error())
			return
		}
	}
	if s.cfg.NewTranslator == nil {
		release()
		writeError(w, 503, "번역 모듈이 연결되지 않았습니다.")
		return
	}
	if s.cfg.Transcriber == nil {
		release()
		writeError(w, 503, "음성 인식기(STT)가 연결되지 않았습니다.")
		return
	}

	callCtx, callCancel := context.WithCancel(s.ctx)
	translator, err := s.cfg.NewTranslator(callCtx, modelName)
	if err != nil {
		callCancel()
		release()
		writeError(w, 503, err.Error())
		return
	}

	id := randomID()
	call := &bridgedCall{
		id:              id,
		model:           modelName,
		status:          "in-progress",
		mockShopEnabled: mockShopEnabled,
		shopScenario:    preset.ID,
		shopSituation:   situation,
		release:         release,
		subscribers:     map[chan interpreter.Event]struct{}{},
		cancel:          callCancel,
	}

	var rec *SessionRecorder
	if s.logDir != "" {
		if r, recErr := NewSessionRecorder(s.logDir, s.cfg.Root, SessionMeta{
			ID:              id,
			Status:          "in-progress",
			Model:           modelName,
			MockShopEnabled: mockShopEnabled,
			ShopScenario:    preset.ID,
			ShopSituation:   situation,
		}, func(ev interpreter.Event) {
			s.broadcast(call, ev)
		}); recErr == nil {
			rec = r
		}
	}
	call.recorder = rec

	var shop *MockShopPeer
	bridgeOpts := BridgeOptions{
		Recorder:    rec,
		AutoBargeIn: autoBargeIn,
		OnPhoneDelivered: func(ja string) {
			if shop != nil {
				shop.ReceiveCustomerSpeech(ja)
			}
		},
	}
	bridge := NewBridge(callCtx, translator, s.cfg.Transcriber, s.cfg.Synthesizer, bridgeOpts)
	line := NewLocalPhone(callCtx, bridge.ReceivePhonePCMU, bridge.HandlePhoneMark, s.cfg.PhoneOptions)
	bridge.AttachPhone(line)
	if mockShopEnabled {
		shop = NewMockShopPeer(callCtx, preset.ID, situation, s.cfg.ShopReply, s.cfg.Synthesizer, line, func(ev interpreter.Event) {
			s.broadcast(call, ev)
		})
		shop.SetRecorder(rec)
	}
	var tracker *ReservationTracker
	if s.cfg.Summarize != nil {
		tracker = NewReservationTracker(callCtx, modelName, s.cfg.Summarize, s.cfg.SummaryDebounce, rec, func(ev interpreter.Event) {
			s.broadcast(call, ev)
		})
	}
	call.bridge = bridge
	call.line = line
	call.shop = shop
	call.summary = tracker

	s.mu.Lock()
	if s.active != nil || s.closed {
		s.mu.Unlock()
		if tracker != nil {
			tracker.Close()
		}
		if shop != nil {
			shop.Close()
		}
		line.Close()
		bridge.Close()
		rec.Finalize("canceled", bridge.Stats())
		callCancel()
		release()
		writeError(w, 409, "이미 진행 중인 전화 통역 세션이 있습니다.")
		return
	}
	s.active = call
	s.calls[id] = call
	s.mu.Unlock()

	rec.Log(CommLogEntry{
		From: "browser", To: "phone_module", Kind: "call.start", Track: "system",
		Summary: fmt.Sprintf("통화 세션 시작 (모델=%s, 모의 매장=%v, 프리셋=%s)", modelName, mockShopEnabled, preset.ID),
		Payload: map[string]any{
			"call_id":           id,
			"model":             modelName,
			"mock_shop_enabled": mockShopEnabled,
			"shop_scenario":     preset.ID,
			"auto_greeting":     autoGreeting,
			"log_path":          rec.LogPath(),
		},
	})

	go s.fanoutEvents(call)

	if autoGreeting {
		if shop != nil {
			go shop.StartGreeting()
		} else if s.cfg.Synthesizer != nil {
			go func() {
				if wav, err := s.cfg.Synthesizer.Synthesize(callCtx, preset.Greeting); err == nil {
					if pcmu, err := pcm.WAVToPCMU8k(wav); err == nil {
						var audioFile string
						if clip, cErr := rec.SavePCMUClip("shop_phone_in", "shop", "매장 첫 인사 (8 kHz PCMU)", preset.Greeting, "greeting", pcmu); cErr == nil {
							audioFile = clip.Filename
						}
						rec.Log(CommLogEntry{
							From: "phone_module", To: "phone_line", Kind: "phone.inbound.inject", Track: "shop",
							AudioFile: audioFile,
							Summary:   fmt.Sprintf("고정 첫 인사 8 kHz PCMU 주입: %q", preset.Greeting),
							Payload:   map[string]any{"text": preset.Greeting, "pcmu_bytes": len(pcmu)},
						})
						_ = line.InjectPCMU(pcmu)
					}
				}
			}()
		}
	}

	writeJSON(w, 201, s.snapshot(call))
}

func (s *Server) handleUserAudio(w http.ResponseWriter, r *http.Request, c *bridgedCall) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		writeError(w, 409, "종료된 통화입니다.")
		return
	}
	windowID := r.Header.Get("X-Window-ID")
	seq, err1 := strconv.ParseInt(r.Header.Get("X-Sequence"), 10, 64)
	quietMS, err2 := strconv.ParseFloat(r.Header.Get("X-Quiet-MS"), 64)
	if windowID == "" || err1 != nil || err2 != nil {
		writeError(w, 400, "오디오 윈도우 헤더(X-Window-ID, X-Sequence, X-Quiet-MS)가 필요합니다.")
		return
	}
	wav, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 640044))
	if err != nil {
		writeError(w, 413, "20초 이하 WAV만 보낼 수 있습니다.")
		return
	}
	if err := validateCanonical16kWAV(wav); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	meta := interpreter.Audio{
		Type:     "audio",
		Track:    "user",
		WindowID: windowID,
		Sequence: seq,
		Samples:  (len(wav) - 44) / 2,
		QuietMS:  quietMS,
	}
	c.recorder.Log(CommLogEntry{
		From: "browser", To: "phone_module", Kind: "mic.wav.recv", Track: "user",
		WindowID: windowID,
		Summary:  fmt.Sprintf("마이크 한국어 WAV 수신 (seq=%d, %.2fs, quiet=%.0fms, %dB)", seq, float64(meta.Samples)/16000.0, quietMS, len(wav)),
		Payload:  map[string]any{"window_id": windowID, "sequence": seq, "samples": meta.Samples, "quiet_ms": quietMS, "wav_bytes": len(wav)},
	})
	if err := c.bridge.SendUserAudio(meta, wav); err != nil {
		writeError(w, 400, err.Error())
		return
	}
	writeJSON(w, 202, map[string]any{"accepted": true, "window_id": windowID, "sequence": seq})
}

func (s *Server) handleEndCall(w http.ResponseWriter, _ *http.Request, c *bridgedCall) {
	s.closeCall(c, "completed")
	writeJSON(w, 200, s.snapshot(c))
}

func (s *Server) handleStopOutput(w http.ResponseWriter, r *http.Request, c *bridgedCall) {
	var body struct {
		CommandID string `json:"command_id"`
		Reason    string `json:"reason"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body)
	if body.CommandID == "" {
		body.CommandID = fmt.Sprintf("phone-stop-%d", time.Now().UnixNano())
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = "user_requested"
	}
	summary := fmt.Sprintf("사용자 일본어 송출 중단 요청 (command=%s)", body.CommandID)
	kind := "playback.stop_request"
	if reason == "barge_in" {
		summary = fmt.Sprintf("자동 끼어들기(barge-in)로 일본어 송출 중단 요청 (command=%s)", body.CommandID)
		kind = "playback.barge_in"
	}
	c.recorder.Log(CommLogEntry{
		From: "browser", To: "phone_module", Kind: kind, Track: "user",
		Summary: summary,
		Payload: map[string]any{"command_id": body.CommandID, "reason": reason},
	})
	if err := c.bridge.StopOutput(body.CommandID, reason); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"command_id": body.CommandID, "reason": reason, "stats": c.bridge.Stats()})
}

func (s *Server) handleInjectPhone(w http.ResponseWriter, r *http.Request, c *bridgedCall) {
	c.mu.Lock()
	closed := c.closed
	line := c.line
	c.mu.Unlock()
	if closed || line == nil {
		writeError(w, 409, "종료된 통화입니다.")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16*1024*1024))
	if err != nil {
		writeError(w, 413, "오디오 파일이 너무 큽니다.")
		return
	}
	pcmu, err := pcm.WAVToPCMU8k(raw)
	if err != nil {
		writeError(w, 400, "PCM16 모노 WAV가 필요합니다.")
		return
	}
	var audioFile string
	if clip, cErr := c.recorder.SavePCMUClip("shop_phone_in", "shop", "수동 주입 · 매장 일본어 (8 kHz PCMU)", "", "manual-phone", pcmu); cErr == nil {
		audioFile = clip.Filename
	}
	c.recorder.Log(CommLogEntry{
		From: "browser", To: "phone_line", Kind: "manual.inject_phone", Track: "shop",
		AudioFile: audioFile,
		Summary:   fmt.Sprintf("매장 WAV 수동 주입 → 8 kHz PCMU (%dB WAV → %dB PCMU)", len(raw), len(pcmu)),
		Payload:   map[string]any{"wav_bytes": len(raw), "pcmu_bytes": len(pcmu), "frames": len(pcmu) / 160},
	})
	if err := line.InjectPCMU(pcmu); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, 202, map[string]any{"accepted": true, "pcmu_bytes": len(pcmu), "frames": len(pcmu) / 160, "audio_file": audioFile})
}

func (s *Server) handleShopSay(w http.ResponseWriter, r *http.Request, c *bridgedCall) {
	c.mu.Lock()
	closed := c.closed
	line := c.line
	c.mu.Unlock()
	if closed || line == nil {
		writeError(w, 409, "종료된 통화입니다.")
		return
	}
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeError(w, 400, "JSON 형식이 올바르지 않습니다.")
		return
	}
	body.Text = strings.TrimSpace(body.Text)
	if body.Text == "" {
		writeError(w, 400, "일본어 문장을 입력해 주세요.")
		return
	}
	if s.cfg.Synthesizer == nil {
		writeError(w, 503, "일본어 음성 합성기가 설정되지 않았습니다.")
		return
	}
	started := time.Now()
	wav, err := s.cfg.Synthesizer.Synthesize(r.Context(), body.Text)
	synthLatency := time.Since(started).Milliseconds()
	if err != nil {
		writeError(w, 503, "일본어 음성 합성에 실패했습니다.")
		return
	}
	pcmu, err := pcm.WAVToPCMU8k(wav)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	var audioFile string
	if clip, cErr := c.recorder.SavePCMUClip("shop_phone_in", "shop", "수동 점원 대사 (8 kHz PCMU)", body.Text, "manual-say", pcmu); cErr == nil {
		audioFile = clip.Filename
	}
	c.recorder.Log(CommLogEntry{
		From: "browser", To: "phone_line", Kind: "manual.shop_say", Track: "shop",
		LatencyMS: int64Ptr(synthLatency), AudioFile: audioFile,
		Summary: fmt.Sprintf("수동 점원 대사 TTS → 8 kHz PCMU 주입: %q", body.Text),
		Payload: map[string]any{"text": body.Text, "pcmu_bytes": len(pcmu)},
	})
	if err := line.InjectPCMU(pcmu); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	writeJSON(w, 202, map[string]any{"accepted": true, "text": body.Text, "pcmu_bytes": len(pcmu), "audio_file": audioFile})
}

func (s *Server) handleInjectUser(w http.ResponseWriter, r *http.Request, c *bridgedCall) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16*1024*1024))
	if err != nil {
		writeError(w, 413, "오디오 파일이 너무 큽니다.")
		return
	}
	if _, err := pcm.Decode16k(raw, 120); err != nil {
		writeError(w, 400, "PCM16 모노 WAV가 필요합니다.")
		return
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		writeError(w, 409, "종료된 통화입니다.")
		return
	}
	c.recorder.Log(CommLogEntry{
		From: "browser", To: "phone_module", Kind: "manual.inject_user", Track: "user",
		Summary: fmt.Sprintf("사용자 한국어 WAV 수동 주입 시작 (%dB)", len(raw)),
		Payload: map[string]any{"wav_bytes": len(raw)},
	})
	go func() {
		_ = c.bridge.FeedUserWAV(s.ctx, raw, 100*time.Millisecond)
	}()
	writeJSON(w, 202, map[string]any{"accepted": true, "bytes": len(raw)})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, c *bridgedCall) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, 500, "Streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := make(chan interpreter.Event, 128)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		writeError(w, 409, "종료된 통화입니다.")
		return
	}
	if len(c.subscribers) >= 8 {
		c.mu.Unlock()
		writeError(w, 429, "이벤트 구독자가 너무 많습니다.")
		return
	}
	c.subscribers[ch] = struct{}{}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.subscribers, ch)
		c.mu.Unlock()
	}()

	writeSSE := func(ev any) bool {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Second))
		data, err := json.Marshal(ev)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !writeSSE(map[string]any{"type": "ready", "call": s.snapshot(c)}) {
		return
	}
	// SSE 연결 시점까지 이미 기록된 로그·오디오가 있으면 바로 동기화한다(자동 첫 인사 등 누락 방지).
	if c.recorder != nil {
		meta, logs := c.recorder.Snapshot(c.bridge.Stats())
		if len(logs) > 0 || len(meta.AudioFiles) > 0 || len(meta.Turns) > 0 {
			if !writeSSE(map[string]any{"type": "debug.sync", "meta": meta, "logs": logs}) {
				return
			}
		}
	}

	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-r.Context().Done():
			return
		case <-c.bridge.Done():
			_ = writeSSE(map[string]any{"type": "phone.status", "status": "completed"})
			return
		case ev := <-ch:
			if !writeSSE(ev) {
				return
			}
		case <-ping.C:
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) broadcast(c *bridgedCall, ev interpreter.Event) {
	c.mu.Lock()
	for ch := range c.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
	c.mu.Unlock()
}

func (s *Server) fanoutEvents(c *bridgedCall) {
	for {
		select {
		case <-c.bridge.Done():
			return
		case ev, ok := <-c.bridge.Events():
			if !ok {
				return
			}
			c.summary.RecordEvent(ev)
			s.broadcast(c, ev)
		}
	}
}

func (s *Server) closeCall(c *bridgedCall, status string) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if status != "" {
		c.status = status
	}
	shop := c.shop
	c.shop = nil
	tracker := c.summary
	c.summary = nil
	line := c.line
	c.line = nil
	rec := c.recorder
	release := c.release
	c.release = nil
	c.mu.Unlock()

	rec.Log(CommLogEntry{
		From: "browser", To: "phone_module", Kind: "call.end", Track: "system",
		Summary: fmt.Sprintf("통화 세션 종료 (%s)", status),
		Payload: map[string]any{"status": status},
	})

	if tracker != nil {
		tracker.Close()
	}
	if shop != nil {
		shop.Close()
	}
	if line != nil {
		line.Close()
	}
	c.bridge.Close()
	rec.Finalize(status, c.bridge.Stats())
	c.cancel()

	s.mu.Lock()
	if s.active == c {
		s.active = nil
	}
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

func (s *Server) handleListHistory(w http.ResponseWriter) {
	list, err := ListSessionHistory(s.logDir)
	if err != nil {
		writeError(w, 500, "통화 히스토리 목록을 읽지 못했습니다.")
		return
	}
	s.mu.Lock()
	active := s.active
	s.mu.Unlock()
	if active != nil && active.recorder != nil {
		liveMeta, _ := active.recorder.Snapshot(active.bridge.Stats())
		liveMeta.Turns = nil
		liveMeta.AudioFiles = nil
		replaced := false
		for i := range list {
			if list[i].ID == liveMeta.ID {
				list[i] = liveMeta
				replaced = true
				break
			}
		}
		if !replaced {
			list = append([]SessionMeta{liveMeta}, list...)
		}
	}
	writeJSON(w, 200, map[string]any{"sessions": list})
}

func (s *Server) handleHistoryRoute(w http.ResponseWriter, r *http.Request, tail string) {
	parts := strings.Split(strings.Trim(tail, "/"), "/")
	if len(parts) == 0 || !isSafeSessionID(parts[0]) {
		writeError(w, 404, "통화 히스토리를 찾을 수 없습니다.")
		return
	}
	callID := parts[0]

	if len(parts) == 1 {
		s.mu.Lock()
		active := s.active
		s.mu.Unlock()
		if active != nil && active.id == callID && active.recorder != nil {
			meta, logs := active.recorder.Snapshot(active.bridge.Stats())
			writeJSON(w, 200, SessionDetail{Meta: meta, Logs: logs})
			return
		}
		detail, err := LoadSessionDetail(s.logDir, callID)
		if err != nil {
			writeError(w, 404, "저장된 통화 기록을 찾을 수 없습니다.")
			return
		}
		writeJSON(w, 200, detail)
		return
	}

	if len(parts) == 2 && parts[1] == "log" {
		logPath, err := SessionLogPath(s.logDir, callID)
		if err != nil {
			writeError(w, 404, "모듈 통신 로그 파일을 찾을 수 없습니다.")
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Query().Get("download") == "1" {
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-module-comm.jsonl"`, callID))
		}
		http.ServeFile(w, r, logPath)
		return
	}

	if len(parts) == 3 && parts[1] == "audio" {
		audioPath, err := SessionAudioPath(s.logDir, callID, parts[2])
		if err != nil {
			writeError(w, 404, "녹음 WAV 파일을 찾을 수 없습니다.")
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Query().Get("download") == "1" {
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, parts[2]))
		}
		http.ServeFile(w, r, audioPath)
		return
	}

	writeError(w, 404, "요청을 찾을 수 없습니다.")
}

func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	active := s.active
	s.mu.Unlock()
	if active != nil {
		s.closeCall(active, "canceled")
	}
	s.cancel()
}

func validateCanonical16kWAV(wav []byte) error {
	bad := errors.New("0.3~20초의 16kHz 모노 PCM16 WAV가 필요합니다.")
	if len(wav) < 9644 || len(wav) > 640044 || (len(wav)-44)%2 != 0 {
		return bad
	}
	u16 := func(n int) uint16 { return binary.LittleEndian.Uint16(wav[n:]) }
	u32 := func(n int) uint32 { return binary.LittleEndian.Uint32(wav[n:]) }
	if string(wav[:4]) != "RIFF" || u32(4) != uint32(len(wav)-8) || string(wav[8:12]) != "WAVE" || string(wav[12:16]) != "fmt " || u32(16) != 16 || u16(20) != 1 || u16(22) != 1 || u32(24) != 16000 || u32(28) != 32000 || u16(32) != 2 || u16(34) != 16 || string(wav[36:40]) != "data" || u32(40) != uint32(len(wav)-44) {
		return bad
	}
	return nil
}
