package phonebridge

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"yoyaku/internal/interpreter"
	"yoyaku/internal/pcm"
)

// ShopTurn은 통역기 바깥의 모의 매장 직원 역할극 대화 이력의 한 턴이다.
type ShopTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ShopResponder는 설정된 매장 상황을 바탕으로 손님의 일본어 발화에 응답할 매장 직원 대사를 생성하는 인터페이스다.
// 실제 통화 상대(Twilio)를 대신하는 테스트 전용 모의 상대역에서만 사용한다.
type ShopResponder interface {
	Reply(ctx context.Context, systemPrompt string, history []ShopTurn) (string, error)
}

// ShopResponderFunc는 함수를 ShopResponder 인터페이스로 감싼다.
type ShopResponderFunc func(ctx context.Context, systemPrompt string, history []ShopTurn) (string, error)

func (f ShopResponderFunc) Reply(ctx context.Context, systemPrompt string, history []ShopTurn) (string, error) {
	return f(ctx, systemPrompt, history)
}

// ShopScenario는 모의 매장 직원(로컬 LLM)에게 미리 부여할 매장 상황 프리셋이다.
type ShopScenario struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Situation   string `json:"situation"`
	Greeting    string `json:"greeting"`
}

// ShopScenarios는 실제 전화 연결 없이 로컬 LLM 매장 직원과 대화 테스트를 할 때 고를 수 있는 프리셋이다.
var ShopScenarios = []ShopScenario{
	{
		ID:          "available",
		Title:       "기본 예약 가능 · 이자카야 사쿠라",
		Description: "원하는 시간(2~6명)에 예약이 가능합니다. 날짜·시간·인원·좌석·성함을 차례로 확인합니다.",
		Situation:   "東京・渋谷の居酒屋「さくら」。2名〜6名の席は希望日時に空きがある。カウンター席とテーブル席から選べる。日時・人数・席の希望・お名前・電話番号を順番に確認し、すべて揃ったら復唱して予約を承る。",
		Greeting:    "はい、お電話ありがとうございます。居酒屋さくらでございます。",
	},
	{
		ID:          "full-19-alt-20",
		Title:       "19시 만석 · 20시 제안 · 리베라 시부야",
		Description: "19시는 만석이고 19시 30분 또는 20시부터만 자리가 있습니다. 대체 시간을 제안합니다.",
		Situation:   "渋谷のレストラン「リベラ渋谷」。19時は満席だが、19時半または20時からならお席を用意できる。19時を希望されたら丁寧に満席を伝え、19時半か20時を提案する。お客様が承諾したら人数とお名前を確認する。",
		Greeting:    "お電話ありがとうございます。リベラ渋谷でございます。",
	},
	{
		ID:          "course-and-allergy",
		Title:       "코스·취소 수수료·알레르기 · 와쇼쿠 키쿠치",
		Description: "1인 5,000엔 코스 필수이며 당일 취소 전액 수수료와 알레르기 여부를 반드시 확인합니다.",
		Situation:   "和食店「和食きくち」。ディナー予約はお一人様5,000円のコースが必須で、当日キャンセルは全額のキャンセル料がかかる。アレルギー食材の有無とコース料金・キャンセル規定への同意を必ず確認してから予約を承る。",
		Greeting:    "はい、お電話ありがとうございます。和食きくちでございます。",
	},
	{
		ID:          "party-mishear",
		Title:       "인원·날짜 되묻기 정정 · 야키니쿠 타나카",
		Description: "매장이 시끄러워 인원이나 시간을 한 번 다르게 되묻습니다. 손님이 정정하면 사과하고 바로잡습니다.",
		Situation:   "焼肉店「焼肉たなか」。店内が少し賑やかで、最初に聞いた人数や時間を一度だけ聞き間違えて確認する（例：2名と言われたら「4名様でよろしいでしょうか」と確認）。お客様に訂正されたらすぐ謝罪して正しい内容で復唱する。",
		Greeting:    "お電話ありがとうございます。焼肉たなかです。",
	},
	{
		ID:          "custom",
		Title:       "직접 매장 상황 입력",
		Description: "아래 입력란에 원하는 일본 가게 상황과 조건을 자유롭게 적어 테스트합니다.",
		Situation:   "東京の飲食店。お客様の希望を丁寧に聞き取り、日時・人数・お名前を確認して予約を受ける。",
		Greeting:    "はい、お電話ありがとうございます。ご予約のお電話でしょうか。",
	},
}

func findShopScenario(id string) ShopScenario {
	for _, s := range ShopScenarios {
		if s.ID == id {
			return s
		}
	}
	return ShopScenarios[0]
}

func buildShopSystemPrompt(situation string) string {
	return "あなたは日本の飲食店の電話応対スタッフです。以下の店舗設定に従って、電話をかけてきたお客様に自然で丁寧な日本語で返答してください。\n" +
		"出力ルール:\n" +
		"- 返答は実際の電話で話す日本語のセリフだけを1〜2文で短く出力してください。\n" +
		"- 説明、翻訳、カッコ書き、ト書き、記号の箇条書きは一切出力しないでください。\n" +
		"- 一度に質問しすぎず、日時・人数・席・お名前・電話番号などを会話の流れに合わせて順に確認してください。\n" +
		"- お客様がまだ同意していない予約を勝手に確定しないでください。\n\n" +
		"店舗設定:\n" + strings.TrimSpace(situation)
}

// MockShopPeer는 Twilio 실제 매장 상대를 대신해 로컬 LLM으로 일본어 점원 응답을 만들고,
// 그 음성을 8 kHz PCMU로 전화 회선(LocalPhone)에 흘려 보내는 테스트 전용 상대역이다.
type MockShopPeer struct {
	ctx          context.Context
	cancel       context.CancelFunc
	responder    ShopResponder
	synth        Synthesizer
	line         *LocalPhone
	systemPrompt string
	greeting     string
	emit         func(interpreter.Event)
	recorder     *SessionRecorder

	mu      sync.Mutex
	history []ShopTurn
	queue   chan string
	closed  bool
	wg      sync.WaitGroup
}

// SetRecorder는 모의 매장 직원의 LLM 요청·응답 및 8 kHz PCMU 송출을 세션 파일 로그에 기록하도록 연결한다.
func (p *MockShopPeer) SetRecorder(rec *SessionRecorder) {
	p.mu.Lock()
	p.recorder = rec
	p.mu.Unlock()
}

func (p *MockShopPeer) getRecorder() *SessionRecorder {
	p.mu.Lock()
	rec := p.recorder
	p.mu.Unlock()
	return rec
}

// NewMockShopPeer는 지정한 매장 상황 프리셋/사용자 설명으로 로컬 LLM 가상 매장 직원을 시작한다.
func NewMockShopPeer(parent context.Context, scenarioID, customSituation string, responder ShopResponder, synth Synthesizer, line *LocalPhone, emit func(interpreter.Event)) *MockShopPeer {
	ctx, cancel := context.WithCancel(parent)
	preset := findShopScenario(scenarioID)
	situation := strings.TrimSpace(customSituation)
	if situation == "" {
		situation = preset.Situation
	}
	p := &MockShopPeer{
		ctx:          ctx,
		cancel:       cancel,
		responder:    responder,
		synth:        synth,
		line:         line,
		systemPrompt: buildShopSystemPrompt(situation),
		greeting:     preset.Greeting,
		emit:         emit,
		queue:        make(chan string, 16),
	}
	p.wg.Add(1)
	go p.replyLoop()
	return p
}

func (p *MockShopPeer) notify(ev interpreter.Event) {
	if p.emit != nil {
		p.emit(ev)
	}
}

// StartGreeting은 통화 연결 직후 매장 직원의 첫 인사를 8 kHz PCMU 음성으로 전화 회선에 흘린다.
func (p *MockShopPeer) StartGreeting() {
	if p.greeting == "" {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.history = append(p.history, ShopTurn{Role: "assistant", Content: p.greeting})
	p.mu.Unlock()
	p.speakToPhone(p.greeting, "greeting")
}

// ReceiveCustomerSpeech는 전화 회선에 송출 완료(mark 확인)된 손님의 일본어 발화를 받아 응답 대기열에 넣는다.
func (p *MockShopPeer) ReceiveCustomerSpeech(japaneseText string) {
	text := strings.TrimSpace(japaneseText)
	if text == "" {
		return
	}
	p.mu.Lock()
	closed := p.closed
	rec := p.recorder
	p.mu.Unlock()
	if closed {
		return
	}
	rec.Log(CommLogEntry{
		From: "phone_line", To: "mock_shop", Kind: "mock_shop.recv_customer", Track: "shop",
		Summary: fmt.Sprintf("손님 일본어 발화 수신(mark 완료): %q", text),
		Payload: map[string]any{"customer_text": text},
	})
	select {
	case p.queue <- text:
	case <-p.ctx.Done():
	default:
	}
}

func (p *MockShopPeer) replyLoop() {
	defer p.wg.Done()
	for {
		select {
		case <-p.ctx.Done():
			return
		case customerText := <-p.queue:
			p.handleTurn(customerText)
		}
	}
}

func (p *MockShopPeer) handleTurn(customerText string) {
	if p.responder == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.history = append(p.history, ShopTurn{Role: "user", Content: customerText})
	if len(p.history) > 20 {
		p.history = append([]ShopTurn(nil), p.history[len(p.history)-20:]...)
	}
	historyCopy := append([]ShopTurn(nil), p.history...)
	p.mu.Unlock()

	p.notify(interpreter.Event{
		"type":          "mock_shop.thinking",
		"track":         "shop",
		"customer_text": customerText,
	})
	rec := p.getRecorder()
	rec.Log(CommLogEntry{
		From: "mock_shop", To: "local_llm", Kind: "mock_shop.llm.request", Track: "shop",
		Summary: fmt.Sprintf("로컬 LLM 매장 응답 생성 요청 (이력 %d턴): %q", len(historyCopy), customerText),
		Payload: map[string]any{"customer_text": customerText, "history_turns": len(historyCopy)},
	})

	replyCtx, cancel := context.WithTimeout(p.ctx, 25*time.Second)
	started := time.Now()
	reply, err := p.responder.Reply(replyCtx, p.systemPrompt, historyCopy)
	latency := time.Since(started).Milliseconds()
	cancel()
	if err != nil {
		rec.Log(CommLogEntry{
			From: "local_llm", To: "mock_shop", Kind: "mock_shop.llm.error", Track: "shop",
			LatencyMS: int64Ptr(latency),
			Summary:   "모의 매장 LLM 응답 실패: " + err.Error(),
			Payload:   map[string]any{"error": err.Error()},
		})
		if p.ctx.Err() == nil {
			p.notify(interpreter.Event{
				"type":    "recovery",
				"track":   "shop",
				"reason":  "mock_shop_error",
				"message": "모의 매장 직원 응답 생성에 실패했습니다: " + err.Error(),
			})
		}
		return
	}
	reply = strings.TrimSpace(reply)
	rec.Log(CommLogEntry{
		From: "local_llm", To: "mock_shop", Kind: "mock_shop.llm.response", Track: "shop",
		LatencyMS: int64Ptr(latency),
		Summary:   fmt.Sprintf("모의 매장 일본어 응답 생성: %q", reply),
		Payload:   map[string]any{"reply": reply},
	})
	if reply == "" {
		return
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.history = append(p.history, ShopTurn{Role: "assistant", Content: reply})
	p.mu.Unlock()

	p.speakToPhone(reply, "reply")
}

func (p *MockShopPeer) speakToPhone(japaneseText, kind string) {
	if p.synth == nil || p.line == nil {
		return
	}
	rec := p.getRecorder()
	rec.Log(CommLogEntry{
		From: "mock_shop", To: "tts", Kind: "mock_shop.tts.request", Track: "shop",
		Summary: fmt.Sprintf("모의 매장(%s) 일본어 TTS 요청: %q", kind, japaneseText),
		Payload: map[string]any{"kind": kind, "text": japaneseText},
	})
	synthCtx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
	started := time.Now()
	wav, err := p.synth.Synthesize(synthCtx, japaneseText)
	synthLatency := time.Since(started).Milliseconds()
	cancel()
	if err != nil {
		rec.Log(CommLogEntry{
			From: "tts", To: "mock_shop", Kind: "mock_shop.tts.error", Track: "shop",
			LatencyMS: int64Ptr(synthLatency),
			Summary:   "모의 매장 일본어 TTS 실패: " + err.Error(),
		})
		if p.ctx.Err() == nil {
			p.notify(interpreter.Event{
				"type":    "recovery",
				"track":   "shop",
				"reason":  "mock_shop_tts_error",
				"message": "모의 매장 직원 일본어 음성 합성에 실패했습니다.",
			})
		}
		return
	}
	pcmu, err := pcm.WAVToPCMU8k(wav)
	if err != nil || len(pcmu) == 0 {
		return
	}
	var audioFile string
	label := "모의 매장 응답 (8 kHz PCMU)"
	if kind == "greeting" {
		label = "모의 매장 첫 인사 (8 kHz PCMU)"
	}
	if clip, err := rec.SavePCMUClip("shop_phone_in", "shop", label, japaneseText, "mock-"+kind, pcmu); err == nil {
		audioFile = clip.Filename
	}
	rec.Log(CommLogEntry{
		From: "tts", To: "mock_shop", Kind: "mock_shop.tts.response", Track: "shop",
		LatencyMS: int64Ptr(synthLatency), AudioFile: audioFile,
		Summary: fmt.Sprintf("모의 매장 일본어 → 8 kHz PCMU 변환 완료 (%dB PCMU, %.2fs)", len(pcmu), float64(len(pcmu))/8000.0),
		Payload: map[string]any{"kind": kind, "text": japaneseText, "wav_bytes": len(wav), "pcmu_bytes": len(pcmu)},
	})
	if err := p.line.InjectPCMU(pcmu); err != nil {
		return
	}
	rec.Log(CommLogEntry{
		From: "mock_shop", To: "phone_line", Kind: "phone.inbound.inject", Track: "shop",
		AudioFile: audioFile,
		Summary:   fmt.Sprintf("모의 매장 8 kHz PCMU %d프레임 전화 회선 주입: %q", (len(pcmu)+159)/160, japaneseText),
		Payload:   map[string]any{"kind": kind, "text": japaneseText, "pcmu_bytes": len(pcmu), "frames": (len(pcmu) + 159) / 160},
	})
	ev := interpreter.Event{
		"type":       "mock_shop.spoke",
		"track":      "shop",
		"kind":       kind,
		"text":       japaneseText,
		"pcmu_bytes": len(pcmu),
	}
	if audioFile != "" {
		ev["audio_file"] = audioFile
	}
	p.notify(ev)
}

// Close는 모의 매장 직원 루프를 중단하고 종료를 기다린다.
func (p *MockShopPeer) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
}
