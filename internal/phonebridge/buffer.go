// phonebridge 패키지는 한 Go 프로세스 안에서 WebSocket 없이
// 전화 모듈(STT·TTS·8 kHz PCMU 회선)과 번역 모듈(Translator 인터페이스)을 연결한다.
package phonebridge

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"yoyaku/internal/interpreter"
	"yoyaku/internal/pcm"
)

// AudioWindow는 전화 모듈 STT에 넘길 16 kHz 모노 PCM16 WAV 누적 구간이다.
type AudioWindow struct {
	Meta  interpreter.Audio
	WAV   []byte
	Quiet bool
}

// BufferOptions는 연속 오디오 누적 버퍼의 임계값이다. 0 이하 필드는 continuous-audio.js와 같은 저지연 기본값을 쓴다.
type BufferOptions struct {
	VADThreshold   float64
	IntervalMS     int
	MinAudioMS     int
	QuietConfirmMS int
	MaxMS          int
}

func (o BufferOptions) defaults() BufferOptions {
	if o.VADThreshold <= 0 {
		o.VADThreshold = 0.012
	}
	if o.IntervalMS <= 0 {
		o.IntervalMS = 350
	}
	if o.MinAudioMS <= 0 {
		o.MinAudioMS = 450
	}
	if o.QuietConfirmMS <= 0 {
		o.QuietConfirmMS = 500
	}
	if o.MaxMS <= 0 {
		o.MaxMS = 20000
	}
	return o
}

// StreamBuffer는 16 kHz float32 오디오 프레임을 누적해 브라우저 continuous-audio.js와 같은 규칙으로
// WAV 윈도우(기본 0.45~20초)를 만들고, audio.consume을 받으면 확정된 앞부분만 덜어낸다.
type StreamBuffer struct {
	track         string
	opts          BufferOptions
	counter       int64
	sequence      int64
	chunks        [][]float32
	pre           [][]float32
	preFrames     int
	frames        int
	clockMS       float64
	lastVoiceMS   float64
	hasVoice      bool
	voicedMS      float64
	lastSentMS    float64
	confirmations int
	inFlight      *AudioWindow
	closed        bool
}

func NewStreamBuffer(track string, opts BufferOptions) *StreamBuffer {
	return &StreamBuffer{
		track:      track,
		opts:       opts.defaults(),
		counter:    1,
		lastSentMS: math.Inf(-1),
	}
}

func (b *StreamBuffer) WindowID() string { return fmt.Sprintf("%s-%d", b.track, b.counter) }
func (b *StreamBuffer) HasAudio() bool   { return b.frames > 0 }
func (b *StreamBuffer) InFlight() bool   { return b.inFlight != nil }

func sampleRMS(samples []float32) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum / float64(len(samples)))
}

// Add는 16 kHz float32 샘플 조각을 버퍼에 추가하고, 전송 조건이 되면 새 AudioWindow를 반환한다.
func (b *StreamBuffer) Add(samples []float32) (*AudioWindow, error) {
	if b.closed || len(samples) == 0 {
		return nil, nil
	}
	copied := append([]float32(nil), samples...)
	ms := float64(len(copied)) / 16.0
	b.clockMS += ms
	voiced := sampleRMS(copied) >= b.opts.VADThreshold
	if b.frames == 0 && !voiced {
		b.pre = append(b.pre, copied)
		b.preFrames += len(copied)
		// 최대 약 200 ms(3,200샘플)의 프리버퍼를 유지해 어두 자음이 잘리지 않게 한다.
		for len(b.pre) > 1 && b.preFrames > 3200 {
			b.preFrames -= len(b.pre[0])
			b.pre = b.pre[1:]
		}
		return nil, nil
	}
	if b.frames == 0 {
		b.chunks = append(b.chunks[:0], b.pre...)
		b.frames = b.preFrames
		b.pre = nil
		b.preFrames = 0
	}
	if voiced {
		b.lastVoiceMS = b.clockMS
		b.hasVoice = true
		b.voicedMS += ms
		b.confirmations = 0
	}
	if voiced || (b.hasVoice && b.clockMS-b.lastVoiceMS <= 1000) {
		b.chunks = append(b.chunks, copied)
		b.frames += len(copied)
	}
	if float64(b.frames)/16.0 > float64(b.opts.MaxMS) {
		b.Discard("")
		return nil, errors.New("20초 안에 안정된 의미 구간을 확정하지 못해 오디오 버퍼를 초기화했습니다.")
	}
	return b.pump(), nil
}

func (b *StreamBuffer) pump() *AudioWindow {
	minFrames := b.opts.MinAudioMS * 16
	if minFrames < 4800 {
		minFrames = 4800
	}
	if b.closed || b.inFlight != nil || b.frames < minFrames || b.voicedMS < 120 || b.clockMS-b.lastSentMS < float64(b.opts.IntervalMS) {
		return nil
	}
	quiet := 0.0
	if b.hasVoice {
		quiet = b.clockMS - b.lastVoiceMS
	}
	quietThreshold := float64(b.opts.QuietConfirmMS)
	if quiet >= quietThreshold && b.confirmations >= 2 {
		return nil
	}
	if quiet >= quietThreshold {
		b.confirmations++
	}
	flat := make([]float32, 0, b.frames)
	for _, c := range b.chunks {
		flat = append(flat, c...)
	}
	wav := pcm.Encode(flat)
	b.sequence++
	qms := math.Round(quiet)
	if qms > 5000 {
		qms = 5000
	}
	if qms < 0 {
		qms = 0
	}
	w := &AudioWindow{
		Meta: interpreter.Audio{
			Type:     "audio",
			Track:    b.track,
			WindowID: b.WindowID(),
			Sequence: b.sequence,
			Samples:  len(flat),
			QuietMS:  qms,
		},
		WAV:   wav,
		Quiet: quiet >= quietThreshold,
	}
	b.inFlight = w
	b.lastSentMS = b.clockMS
	return w
}

// Ack는 번역 모듈의 audio.processed 응답을 반영하고 대기 중인 다음 윈도우를 돌려준다.
func (b *StreamBuffer) Ack(windowID string, sequence int64, reason string) *AudioWindow {
	if b.inFlight != nil && b.inFlight.Meta.WindowID == windowID && b.inFlight.Meta.Sequence == sequence {
		if reason == "busy" && b.inFlight.Quiet && b.confirmations > 0 {
			b.confirmations--
		}
		b.inFlight = nil
		return b.pump()
	}
	return nil
}

// Consume은 번역 모듈이 확정한 앞부분 샘플만 덜어내고, 남은 오디오로 다음 윈도우를 이어간다.
func (b *StreamBuffer) Consume(windowID string, throughSamples int) *AudioWindow {
	if windowID != b.WindowID() || throughSamples < 1 || throughSamples > b.frames {
		return nil
	}
	remove := throughSamples
	left := make([][]float32, 0, len(b.chunks))
	for _, c := range b.chunks {
		if remove >= len(c) {
			remove -= len(c)
		} else if remove > 0 {
			left = append(left, c[remove:])
			remove = 0
		} else {
			left = append(left, c)
		}
	}
	b.counter++
	b.sequence = 0
	b.chunks = left
	b.frames = 0
	b.voicedMS = 0
	for _, c := range left {
		b.frames += len(c)
		if sampleRMS(c) >= b.opts.VADThreshold {
			b.voicedMS += float64(len(c)) / 16.0
		}
	}
	b.inFlight = nil
	b.lastSentMS = math.Inf(-1)
	b.confirmations = 0
	if b.voicedMS == 0 {
		b.frames = 0
		b.chunks = nil
		b.hasVoice = false
	}
	return b.pump()
}

// AdvancePast는 외부(브라우저 마이크 등)에서 이미 사용한 윈도우 번호보다
// 내부 버퍼의 다음 윈도우 번호가 항상 크도록 맞춰 obsolete 드롭을 막는다.
func (b *StreamBuffer) AdvancePast(windowID string) {
	prefix := b.track + "-"
	if !strings.HasPrefix(windowID, prefix) {
		return
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(windowID, prefix), 10, 64)
	if err != nil || n < b.counter {
		return
	}
	b.counter = n + 1
	b.sequence = 0
	b.inFlight = nil
}

// ReopenWindow는 자동 끼어들기(barge-in)로 이전 윈도우가 중단됐을 때,
// 이미 쌓여 있는 새 발화 앞부분 오디오를 버리지 않고 다음 윈도우 번호로 이어서 전송할 수 있게 한다.
func (b *StreamBuffer) ReopenWindow() {
	if b.sequence == 0 && b.inFlight == nil {
		return
	}
	b.counter++
	b.sequence = 0
	b.inFlight = nil
	b.confirmations = 0
	b.lastSentMS = math.Inf(-1)
}

// Discard는 아직 덜어내지 않은 윈도우를 비우고 다음 윈도우 번호로 넘어간다.
// interpreter.Session은 닫힌 윈도우 번호를 재사용할 수 없어 번호를 올려야 한다.
func (b *StreamBuffer) Discard(windowID string) {
	if windowID != "" && windowID != b.WindowID() {
		return
	}
	b.counter++
	b.sequence = 0
	b.chunks = nil
	b.pre = nil
	b.preFrames = 0
	b.frames = 0
	b.voicedMS = 0
	b.hasVoice = false
	b.inFlight = nil
	b.confirmations = 0
	b.lastSentMS = math.Inf(-1)
}

func (b *StreamBuffer) Close() {
	b.closed = true
	b.chunks = nil
	b.pre = nil
	b.preFrames = 0
	b.frames = 0
	b.inFlight = nil
}
