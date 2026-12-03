package phonebridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"yoyaku/internal/interpreter"
)

// ReservationSummary는 확정된 통화 대화에서 유휴 시점에만 추출하는 사용자 참고용 예약 요약이다.
// 통역기(internal/interpreter) 바깥에서 동작하며 예약을 대신 승인하거나 확정하지 않는다.
type ReservationSummary struct {
	Status             string  `json:"status"`
	Date               string  `json:"date"`
	Time               string  `json:"time"`
	PartySize          string  `json:"party_size"`
	Seating            string  `json:"seating"`
	Name               string  `json:"name"`
	Phone              string  `json:"phone"`
	Allergies          string  `json:"allergies"`
	CancellationPolicy string  `json:"cancellation_policy"`
	Notes              string  `json:"notes"`
	PromptVersion      string  `json:"prompt_version,omitempty"`
	LatencyMS          float64 `json:"latency_ms,omitempty"`
	UpdatedAt          string  `json:"updated_at,omitempty"`
	TurnCount          int     `json:"turn_count,omitempty"`
}

// SummarizeFunc는 확정된 대화 턴을 받아 구조화된 예약 정보 요약을 돌려주는 함수 타입이다.
type SummarizeFunc func(ctx context.Context, turns []interpreter.Turn, model string) (ReservationSummary, error)

// BuildSummaryPayload는 확정 대화 이력을 최근 20턴·턴당 400자로 정리해 LLM 입력 JSON 문자열을 만든다.
func BuildSummaryPayload(turns []interpreter.Turn) (string, error) {
	if len(turns) > 20 {
		turns = turns[len(turns)-20:]
	}
	clean := make([]interpreter.Turn, 0, len(turns))
	for _, t := range turns {
		text := strings.TrimSpace(t.Text)
		if text == "" || (t.Speaker != "shop" && t.Speaker != "user") {
			continue
		}
		r := []rune(text)
		if len(r) > 400 {
			text = string(r[:400])
		}
		clean = append(clean, interpreter.Turn{Speaker: t.Speaker, Text: text})
	}
	if len(clean) == 0 {
		return "", errors.New("Empty dialogue turns")
	}
	data, err := json.Marshal(map[string]any{"turns": clean})
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ParseReservationSummary는 LLM이 출력한 JSON 문자열에서 사용자 참고용 예약 요약 필드를 정규화해 파싱한다.
func ParseReservationSummary(raw string) (ReservationSummary, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return ReservationSummary{}, errors.New("Invalid reservation summary JSON")
	}
	var out ReservationSummary
	if err := json.Unmarshal([]byte(s[start:end+1]), &out); err != nil {
		return ReservationSummary{}, err
	}
	switch strings.TrimSpace(out.Status) {
	case "unconfirmed", "requested", "waitlist", "confirmed_by_shop", "cancelled":
		out.Status = strings.TrimSpace(out.Status)
	default:
		out.Status = "unconfirmed"
	}
	trimField := func(v string) string {
		v = strings.TrimSpace(v)
		r := []rune(v)
		if len(r) > 120 {
			return string(r[:120])
		}
		return v
	}
	out.Date = trimField(out.Date)
	out.Time = trimField(out.Time)
	out.PartySize = trimField(out.PartySize)
	out.Seating = trimField(out.Seating)
	out.Name = trimField(out.Name)
	out.Phone = trimField(out.Phone)
	out.Allergies = trimField(out.Allergies)
	out.CancellationPolicy = trimField(out.CancellationPolicy)
	out.Notes = trimField(out.Notes)
	return out, nil
}

// ReservationTracker는 확정된 대화(source.commit)를 모아 두었다가 LLM 큐가 한가할 때만
// 비동기로 예약 정보 요약 카드를 갱신하고 SSE·세션 메타·파일 로그에 기록한다.
type ReservationTracker struct {
	ctx        context.Context
	cancel     context.CancelFunc
	model      string
	summarize  SummarizeFunc
	debounce   time.Duration
	retryDelay time.Duration
	recorder   *SessionRecorder
	emit       func(interpreter.Event)

	mu        sync.Mutex
	turns     []interpreter.Turn
	seenSeg   map[string]bool
	version   int64
	lastDone  int64
	timer     *time.Timer
	wake      chan struct{}
	closed    bool
	wg        sync.WaitGroup
}

func NewReservationTracker(parent context.Context, model string, summarize SummarizeFunc, debounce time.Duration, rec *SessionRecorder, emit func(interpreter.Event)) *ReservationTracker {
	if summarize == nil {
		return nil
	}
	if debounce <= 0 {
		debounce = 600 * time.Millisecond
	}
	ctx, cancel := context.WithCancel(parent)
	t := &ReservationTracker{
		ctx:        ctx,
		cancel:     cancel,
		model:      model,
		summarize:  summarize,
		debounce:   debounce,
		retryDelay: 900 * time.Millisecond,
		recorder:   rec,
		emit:       emit,
		seenSeg:    map[string]bool{},
		wake:       make(chan struct{}, 1),
	}
	t.wg.Add(1)
	go t.loop()
	return t
}

func (t *ReservationTracker) scheduleLocked(delay time.Duration) {
	if t.closed {
		return
	}
	if t.timer != nil {
		t.timer.Stop()
	}
	t.timer = time.AfterFunc(delay, func() {
		select {
		case t.wake <- struct{}{}:
		default:
		}
	})
}

// RecordEvent는 번역 모듈의 확정 발화(source.commit)만 추려 예약 요약 갱신을 예약한다.
func (t *ReservationTracker) RecordEvent(ev interpreter.Event) {
	if t == nil {
		return
	}
	if asString(ev["type"]) != "source.commit" {
		return
	}
	track := asString(ev["track"])
	text := strings.TrimSpace(asString(ev["text"]))
	if (track != "shop" && track != "user") || text == "" {
		return
	}
	segKey := track + ":" + asString(ev["window_id"]) + ":" + text

	t.mu.Lock()
	if t.closed || t.seenSeg[segKey] {
		t.mu.Unlock()
		return
	}
	t.seenSeg[segKey] = true
	t.turns = append(t.turns, interpreter.Turn{Speaker: track, Text: text})
	if len(t.turns) > 20 {
		t.turns = t.turns[len(t.turns)-20:]
	}
	t.version++
	t.scheduleLocked(t.debounce)
	t.mu.Unlock()
}

func (t *ReservationTracker) loop() {
	defer t.wg.Done()
	for {
		select {
		case <-t.ctx.Done():
			return
		case <-t.wake:
			t.runOnce()
		}
	}
}

func (t *ReservationTracker) runOnce() {
	t.mu.Lock()
	if t.closed || len(t.turns) == 0 || t.version == t.lastDone {
		t.mu.Unlock()
		return
	}
	ver := t.version
	turns := append([]interpreter.Turn(nil), t.turns...)
	t.mu.Unlock()

	callCtx, cancel := context.WithTimeout(t.ctx, 15*time.Second)
	defer cancel()

	summary, err := t.summarize(callCtx, turns, t.model)
	if err != nil {
		if errors.Is(err, interpreter.ErrDeferred) {
			// 실시간 통역 작업이 진행 중이면 방해하지 않고 잠시 뒤 유휴 시점에 다시 시도한다.
			t.mu.Lock()
			if !t.closed && t.version == ver {
				t.scheduleLocked(t.retryDelay)
			}
			t.mu.Unlock()
			return
		}
		if t.ctx.Err() == nil {
			t.recorder.Log(CommLogEntry{
				From: "local_llm", To: "phone_module", Kind: "reservation.summary.error", Track: "system",
				Summary: "예약 정보 요약 추출 실패(통역은 계속 진행): " + err.Error(),
			})
		}
		return
	}

	summary.UpdatedAt = time.Now().Format(time.RFC3339Nano)
	summary.TurnCount = len(turns)

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	if ver > t.lastDone {
		t.lastDone = ver
	}
	needsMore := t.version > t.lastDone
	if needsMore {
		t.scheduleLocked(t.debounce)
	}
	t.mu.Unlock()

	t.recorder.SetReservationSummary(summary)
	lat := int64(summary.LatencyMS)
	t.recorder.Log(CommLogEntry{
		From: "local_llm", To: "phone_module", Kind: "reservation.summary", Track: "system",
		LatencyMS: &lat,
		Summary:   fmt.Sprintf("예약 메모 갱신 (상태=%s, 인원=%s, 일시=%s %s)", summary.Status, summary.PartySize, summary.Date, summary.Time),
		Payload: map[string]any{
			"summary": summary,
		},
	})
	if t.emit != nil {
		t.emit(interpreter.Event{
			"type":    "reservation.summary",
			"summary": summary,
		})
	}
}

func (t *ReservationTracker) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.mu.Unlock()
	t.cancel()
	t.wg.Wait()
}
