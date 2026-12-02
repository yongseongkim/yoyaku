package interpreter

import (
	"context"
	"errors"
	"time"
	"yoyaku/internal/decision"
)

type Event map[string]any

type Audio struct {
	Type      string  `json:"type"`
	Track     string  `json:"track"`
	WindowID  string  `json:"window_id"`
	Sequence  int64   `json:"sequence"`
	Samples   int     `json:"samples"`
	QuietMS   float64 `json:"quiet_ms"`
	WAV       string  `json:"wav"`
	CommandID string  `json:"command_id"`
	Reason    string  `json:"reason,omitempty"`
}

type Word struct {
	Word  string  `json:"word"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}
type Recognition struct {
	Text          string  `json:"text"`
	Words         []Word  `json:"words"`
	Language      string  `json:"language"`
	LatencyMS     float64 `json:"latency_ms"`
	DurationMS    float64 `json:"audio_duration_ms"`
	PromptVersion string  `json:"prompt_version"`
	Model         string  `json:"model"`
}
type ChunkInput = decision.Input

// Turn은 문맥 참조용으로 번역 모델에 전달하는 직전 확정 발화 한 턴이다.
type Turn struct {
	Speaker string `json:"speaker"`
	Text    string `json:"text"`
}

// Warning은 숫자 불일치나 음성 인식 오인식 의심 등 사용자가 원문을 다시 확인해야 할 때 붙이는 결정론적 경고다.
type Warning struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

type TranslationInput struct {
	Text        string `json:"text"`
	Source      string `json:"source_language"`
	Target      string `json:"target_language"`
	Recent      []Turn `json:"recent_turns,omitempty"`
	Provisional bool   `json:"-"`
}
type Result struct {
	Text          string
	LatencyMS     float64
	PromptVersion string
}
type Backend interface {
	Transcribe(context.Context, []byte, string, bool) (Recognition, error)
	Judge(context.Context, ChunkInput, string) (Result, error)
	Translate(context.Context, TranslationInput, string) (Result, error)
}

// StreamingBackend는 번역 토큰을 실시간으로 흘려보낼 수 있는 백엔드가 선택적으로 구현한다.
type StreamingBackend interface {
	TranslateStream(ctx context.Context, input TranslationInput, expected string, onDelta func(delta string)) (Result, error)
}

type Options struct {
	Now             func() time.Time
	StableFor       time.Duration
	Lookahead       time.Duration
	QuietFor        float64
	CaptionDebounce time.Duration
	CaptionMaxWait  time.Duration
	Deadline        time.Duration
	// FastJudge가 참이면 추임새·미완성 꼬리(W)나 고정 짧은 인사·응대(R)는 LLM 호출 없이 규칙으로 즉시 판단한다.
	FastJudge bool
	// StreamTTS가 참이고 백엔드가 StreamingBackend를 구현하면 사용자 일본어 번역을 절 단위로 먼저 TTS에 넘긴다.
	StreamTTS bool
}

// LowLatencyOptions는 실시간 통화(/live, /phone)에서 체감 지연을 줄이기 위한 기본 설정이다.
// 오프라인 스트림 리플레이 테스트(Options{})와 분리해 기존 600 ms / 700 ms 계약을 유지한다.
func LowLatencyOptions() Options {
	return Options{
		StableFor:       350 * time.Millisecond,
		Lookahead:       300 * time.Millisecond,
		QuietFor:        500,
		CaptionDebounce: 90 * time.Millisecond,
		CaptionMaxWait:  250 * time.Millisecond,
		FastJudge:       true,
		StreamTTS:       true,
	}
}

func (o Options) defaults() Options {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.StableFor <= 0 {
		o.StableFor = 600 * time.Millisecond
	}
	if o.Lookahead <= 0 {
		o.Lookahead = 400 * time.Millisecond
	}
	if o.QuietFor <= 0 {
		o.QuietFor = 700
	}
	if o.CaptionDebounce <= 0 {
		o.CaptionDebounce = 120 * time.Millisecond
	}
	if o.CaptionMaxWait <= 0 {
		o.CaptionMaxWait = 350 * time.Millisecond
	}
	if o.Deadline <= 0 {
		o.Deadline = 15 * time.Second
	}
	return o
}

var ErrCapacity = errors.New("live session capacity reached")

// ErrDeferred는 더 급한 실시간 추론이 대기 중이어서 낮은 우선순위 작업(잠정 자막·예약 요약)을 미뤘을 때 반환한다.
var ErrDeferred = errors.New("deferred due to higher priority work")
