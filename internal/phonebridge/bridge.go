package phonebridge

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"yoyaku/internal/interpreter"
	"yoyaku/internal/pcm"
)

// Translator는 번역 모듈과의 순수 텍스트 스트림 인터페이스다.
// 오디오(WAV/PCMU)는 알지 못하고, 텍스트와 단어 끝 시각 스트림을 받아
// 번역 시점 판단(R/W)·번역·출력 이벤트(자막, tts.request, audio.consume)를 생성한다.
// *interpreter.Session이 이 인터페이스를 그대로 만족한다.
type Translator interface {
	Observe(meta interpreter.Audio, rec interpreter.Recognition) error
	StopOutput(commandID string) error
	Cleared(commandID string)
	Events() <-chan interpreter.Event
	Done() <-chan struct{}
	Close()
}

// Transcriber는 전화 모듈에서 16 kHz WAV를 텍스트와 단어 타임스탬프로 변환하는 인터페이스다.
type Transcriber interface {
	Transcribe(ctx context.Context, wav []byte, language string, timestamps bool) (interpreter.Recognition, error)
}

type TranscriberFunc func(ctx context.Context, wav []byte, language string, timestamps bool) (interpreter.Recognition, error)

func (f TranscriberFunc) Transcribe(ctx context.Context, wav []byte, language string, timestamps bool) (interpreter.Recognition, error) {
	return f(ctx, wav, language, timestamps)
}

// Synthesizer는 확정된 일본어 번역문을 WAV 오디오로 합성하는 인터페이스다.
type Synthesizer interface {
	Synthesize(ctx context.Context, text string) ([]byte, error)
}

type SynthesizerFunc func(ctx context.Context, text string) ([]byte, error)

func (f SynthesizerFunc) Synthesize(ctx context.Context, text string) ([]byte, error) {
	return f(ctx, text)
}

// PhoneSink는 전화선으로 나가는 8 kHz PCMU 오디오와 재생 제어(mark/clear)를 받는 인터페이스다.
// 단일 노드에서는 LocalPhone을 직접 호출하고, 추후 Twilio/SIP를 붙일 때는 이 인터페이스만 교체한다.
type PhoneSink interface {
	SendPCMU(pcmu []byte) error
	SendMark(name string) error
	SendClear() error
}

type BridgeOptions struct {
	PhoneBuffer BufferOptions
	UserBuffer  BufferOptions
	// SilenceTick은 전화에서 패킷이 멈춘 무음 구간을 보충하는 주기다.
	// 0이면 기본값 100 ms, 음수면 자동 타이머를 끄고 TickPhoneSilence로 직접 제어한다.
	SilenceTick time.Duration
	// MarkTimeout은 전화 쪽 mark 확인을 기다리는 최대 시간이다. 0 이하이면 30초를 쓴다.
	MarkTimeout time.Duration
	// STTTimeout은 전화 모듈의 음성 인식 1회 기한이다. 0 이하이면 15초를 쓴다.
	STTTimeout time.Duration
	// OnPhoneDelivered는 사용자 일본어 음성이 전화 재생(mark 확인)까지 완료됐을 때 호출된다.
	OnPhoneDelivered func(japaneseText string)
	// Recorder가 설정되면 모든 모듈 간 통신 로그(JSONL)와 발화·전체 WAV 녹음을 기록한다.
	Recorder *SessionRecorder
	// AutoBargeIn이 참이면 일본어 송출 중 사용자가 다시 말하기 시작할 때 자동으로 clear를 보내고 새 발화로 전환한다.
	AutoBargeIn      bool
	BargeInThreshold float64
	BargeInMS        int
}

type BridgeStats struct {
	PhoneConnected    bool  `json:"phone_connected"`
	InboundFrames     int64 `json:"inbound_frames"`
	InboundBytes      int64 `json:"inbound_bytes"`
	OutboundFrames    int64 `json:"outbound_frames"`
	OutboundBytes     int64 `json:"outbound_bytes"`
	MarksSent         int64 `json:"marks_sent"`
	MarksCompleted    int64 `json:"marks_completed"`
	ClearsSent        int64 `json:"clears_sent"`
	BargeIns          int64 `json:"barge_ins"`
	Generation        int   `json:"generation"`
	OutboundDelivered int64 `json:"outbound_delivered"`
}

type outboundSpeech struct {
	segmentID  string
	sourceText string
	text       string
	fullText   string
	generation int
	sequence   int
	chunkIndex int
	finalChunk bool
}

type pendingMark struct {
	generation int
	segmentID  string
	sourceText string
	text       string
	fullText   string
	sequence   int
	chunkIndex int
	finalChunk bool
	done       chan struct{}
}

// Bridge는 전화 모듈로서 다음 두 역할을 전담한다.
//  1. 소리 → 텍스트: 전화선(8 kHz PCMU)과 사용자 마이크(16 kHz WAV)를 STT로 텍스트화해 번역 모듈(Translator.Observe)에 전달
//  2. 텍스트 → 소리: 번역 모듈이 확정한 일본어 출력(tts.request)을 TTS → 8 kHz PCMU로 변환해 전화선(PhoneSink)에 송출
type Bridge struct {
	ctx         context.Context
	cancel      context.CancelFunc
	translator  Translator
	transcriber Transcriber
	synth       Synthesizer
	opts        BridgeOptions

	mu                sync.Mutex
	phone             PhoneSink
	upsampler         pcm.PCMUUpsampler
	phoneBuf          *StreamBuffer
	userBuf           *StreamBuffer
	sttWorking        map[string]bool
	lastPhoneAudioAt  time.Time
	generation        int
	outboundQueue     []outboundSpeech
	outboundWake      chan struct{}
	activeSynthCancel context.CancelFunc
	pendingMarks      map[string]*pendingMark
	bargeInVoicedMS   float64
	lastBargeInAt     time.Time
	bargeInSeq        int64
	stats             BridgeStats
	events            chan interpreter.Event
	closed            bool
	wg                sync.WaitGroup
}

func NewBridge(parent context.Context, translator Translator, transcriber Transcriber, synth Synthesizer, opts BridgeOptions) *Bridge {
	ctx, cancel := context.WithCancel(parent)
	if opts.SilenceTick == 0 {
		opts.SilenceTick = 100 * time.Millisecond
	}
	if opts.MarkTimeout <= 0 {
		opts.MarkTimeout = 30 * time.Second
	}
	if opts.STTTimeout <= 0 {
		opts.STTTimeout = 15 * time.Second
	}
	if opts.BargeInThreshold <= 0 {
		opts.BargeInThreshold = 0.022
	}
	if opts.BargeInMS <= 0 {
		opts.BargeInMS = 260
	}
	b := &Bridge{
		ctx:          ctx,
		cancel:       cancel,
		translator:   translator,
		transcriber:  transcriber,
		synth:        synth,
		opts:         opts,
		phoneBuf:     NewStreamBuffer("shop", opts.PhoneBuffer),
		userBuf:      NewStreamBuffer("user", opts.UserBuffer),
		sttWorking:   map[string]bool{},
		outboundWake: make(chan struct{}, 1),
		pendingMarks: map[string]*pendingMark{},
		events:       make(chan interpreter.Event, 256),
	}
	b.wg.Add(2)
	go b.eventLoop()
	go b.speakerLoop()
	if opts.SilenceTick > 0 {
		b.wg.Add(1)
		go b.silenceLoop()
	}
	return b
}

func (b *Bridge) Events() <-chan interpreter.Event { return b.events }

func (b *Bridge) Done() <-chan struct{} { return b.ctx.Done() }

func (b *Bridge) DoneContext() context.Context { return b.ctx }

func (b *Bridge) Stats() BridgeStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.stats
	s.PhoneConnected = b.phone != nil
	s.Generation = b.generation
	return s
}

func (b *Bridge) emit(e interpreter.Event) {
	select {
	case b.events <- e:
	case <-b.ctx.Done():
	default:
	}
}

func (b *Bridge) wakeSpeaker() {
	select {
	case b.outboundWake <- struct{}{}:
	default:
	}
}

func (b *Bridge) AttachPhone(sink PhoneSink) {
	b.mu.Lock()
	b.phone = sink
	b.upsampler.Reset()
	b.lastPhoneAudioAt = time.Now()
	b.mu.Unlock()
	b.emit(interpreter.Event{"type": "phone.attached", "phone_connected": sink != nil})
	b.wakeSpeaker()
}

// DetachPhone은 전화 송신 대상을 분리하고 대기 중인 mark 채널을 모두 닫아 송출 고루틴이 멈추지 않게 한다.
func (b *Bridge) DetachPhone(sink PhoneSink) {
	b.mu.Lock()
	if sink != nil && b.phone != sink {
		b.mu.Unlock()
		return
	}
	b.phone = nil
	if b.activeSynthCancel != nil {
		b.activeSynthCancel()
		b.activeSynthCancel = nil
	}
	for id, pm := range b.pendingMarks {
		close(pm.done)
		delete(b.pendingMarks, id)
	}
	b.mu.Unlock()
	b.emit(interpreter.Event{"type": "phone.detached", "phone_connected": false})
}

// ReceivePhonePCMU는 전화에서 들어온 8 kHz PCMU 바이트를 16 kHz로 복원해 전화 모듈 STT를 거쳐 번역 모듈(shop)로 보낸다.
func (b *Bridge) ReceivePhonePCMU(rawPCMU []byte) error {
	if len(rawPCMU) == 0 {
		return nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errors.New("phone bridge is closed")
	}
	b.stats.InboundFrames++
	b.stats.InboundBytes += int64(len(rawPCMU))
	b.lastPhoneAudioAt = time.Now()
	samples16k := b.upsampler.Push(rawPCMU)
	win, limitErr := b.phoneBuf.Add(samples16k)
	b.mu.Unlock()
	b.opts.Recorder.AppendPhoneInboundPCMU(rawPCMU)
	if limitErr != nil {
		b.opts.Recorder.Log(CommLogEntry{
			From: "phone_line", To: "phone_module", Kind: "phone.inbound.window_limit", Track: "shop",
			Summary: "매장 오디오 윈도우 상한 초과: " + limitErr.Error(),
		})
		b.emit(interpreter.Event{"type": "recovery", "track": "shop", "reason": "window_limit", "message": limitErr.Error()})
		return nil
	}
	if win != nil {
		b.opts.Recorder.Log(CommLogEntry{
			From: "phone_line", To: "phone_module", Kind: "phone.inbound.window", Track: "shop",
			WindowID: win.Meta.WindowID,
			Summary:  fmt.Sprintf("전화 회선 8 kHz PCMU → 16 kHz 윈도우 준비 (seq=%d, %.2fs, quiet=%.0fms)", win.Meta.Sequence, float64(win.Meta.Samples)/16000.0, win.Meta.QuietMS),
			Payload: map[string]any{
				"window_id": win.Meta.WindowID,
				"sequence":  win.Meta.Sequence,
				"samples":   win.Meta.Samples,
				"quiet_ms":  win.Meta.QuietMS,
				"wav_bytes": len(win.WAV),
			},
		})
		return b.transcribeAndObserve(win.Meta, win.WAV)
	}
	return nil
}

// TickPhoneSilence는 전화에서 패킷이 멈춘 무음 구간을 보충해 quiet_ms가 자연스럽게 누적되도록 한다.
func (b *Bridge) TickPhoneSilence(ms int) error {
	if ms <= 0 {
		return nil
	}
	b.mu.Lock()
	if b.closed || !b.phoneBuf.HasAudio() {
		b.mu.Unlock()
		return nil
	}
	silence := make([]float32, ms*16)
	win, limitErr := b.phoneBuf.Add(silence)
	b.mu.Unlock()
	if limitErr != nil {
		b.emit(interpreter.Event{"type": "recovery", "track": "shop", "reason": "window_limit", "message": limitErr.Error()})
		return nil
	}
	if win != nil {
		return b.transcribeAndObserve(win.Meta, win.WAV)
	}
	return nil
}

// SendUserAudio는 사용자 마이크가 만든 16 kHz WAV 윈도우를 전화 모듈 STT로 텍스트화한 뒤 번역 모듈(user)로 전달한다.
func (b *Bridge) SendUserAudio(meta interpreter.Audio, wav []byte) error {
	if meta.Track != "user" {
		return errors.New("user audio must use track=user")
	}
	return b.transcribeAndObserve(meta, wav)
}

// ObserveText는 이미 텍스트화된 인식 결과를 번역 모듈에 직접 전달한다(테스트나 외부 STT 연결용).
func (b *Bridge) ObserveText(meta interpreter.Audio, rec interpreter.Recognition) error {
	return b.translator.Observe(meta, rec)
}

// transcribeAndObserve는 같은 트랙의 STT가 이미 진행 중이면 busy로 돌려보내 동시 인식을 막고,
// 인식이 끝나면 텍스트와 단어 시각만 번역 모듈(Translator.Observe)로 넘긴다.
func (b *Bridge) transcribeAndObserve(meta interpreter.Audio, wav []byte) error {
	if meta.Track != "user" && meta.Track != "shop" {
		return errors.New("invalid audio track")
	}
	if b.transcriber == nil {
		return errors.New("transcriber is not configured")
	}
	if meta.Track == "user" {
		b.opts.Recorder.AppendUserWindowWAV(meta.WindowID, wav)
	} else {
		b.opts.Recorder.TrackShopWindowWAV(meta.WindowID, wav)
	}
	b.mu.Lock()
	if b.closed || b.ctx.Err() != nil {
		b.mu.Unlock()
		return nil
	}
	if b.sttWorking[meta.Track] {
		var next *AudioWindow
		if meta.Track == "shop" {
			next = b.phoneBuf.Ack(meta.WindowID, meta.Sequence, "busy")
		} else if b.userBuf.InFlight() {
			next = b.userBuf.Ack(meta.WindowID, meta.Sequence, "busy")
		}
		b.mu.Unlock()
		b.emit(interpreter.Event{"type": "audio.processed", "track": meta.Track, "window_id": meta.WindowID, "sequence": meta.Sequence, "reason": "busy"})
		if next != nil {
			return b.transcribeAndObserve(next.Meta, next.WAV)
		}
		return nil
	}
	b.sttWorking[meta.Track] = true
	b.wg.Add(1)
	b.mu.Unlock()

	wavCopy := append([]byte(nil), wav...)
	go func() {
		defer b.wg.Done()
		sttCtx, cancel := context.WithTimeout(b.ctx, b.opts.STTTimeout)
		defer cancel()
		lang := "ko"
		if meta.Track == "shop" {
			lang = "ja"
		}
		b.opts.Recorder.Log(CommLogEntry{
			From: "phone_module", To: "stt", Kind: "stt.request", Track: meta.Track,
			WindowID: meta.WindowID,
			Summary:  fmt.Sprintf("음성 인식 요청 (%s, seq=%d, %.2fs, quiet=%.0fms)", lang, meta.Sequence, float64(meta.Samples)/16000.0, meta.QuietMS),
			Payload: map[string]any{
				"language":  lang,
				"window_id": meta.WindowID,
				"sequence":  meta.Sequence,
				"samples":   meta.Samples,
				"quiet_ms":  meta.QuietMS,
				"wav_bytes": len(wavCopy),
			},
		})
		started := time.Now()
		rec, err := b.transcriber.Transcribe(sttCtx, wavCopy, lang, true)
		latency := time.Since(started).Milliseconds()
		if err == nil {
			err = sttCtx.Err()
		}

		b.mu.Lock()
		b.sttWorking[meta.Track] = false
		closed := b.closed || b.ctx.Err() != nil
		b.mu.Unlock()
		if closed {
			return
		}
		if err != nil {
			b.opts.Recorder.Log(CommLogEntry{
				From: "stt", To: "phone_module", Kind: "stt.error", Track: meta.Track,
				WindowID: meta.WindowID, LatencyMS: int64Ptr(latency),
				Summary: "음성 인식 실패: " + err.Error(),
				Payload: map[string]any{"error": err.Error(), "sequence": meta.Sequence},
			})
			b.ackBufferOnError(meta, "recognition_error", err.Error())
			return
		}
		lastEnd := 0.0
		if len(rec.Words) > 0 {
			lastEnd = rec.Words[len(rec.Words)-1].End
		}
		sttLatency := latency
		if rec.LatencyMS > 0 {
			sttLatency = int64(rec.LatencyMS)
		}
		b.opts.Recorder.Log(CommLogEntry{
			From: "stt", To: "phone_module", Kind: "stt.response", Track: meta.Track,
			WindowID: meta.WindowID, LatencyMS: int64Ptr(sttLatency),
			Summary: fmt.Sprintf("인식 완료 (%s): %q (단어 %d개, 끝 %.2fs)", lang, rec.Text, len(rec.Words), lastEnd),
			Payload: map[string]any{
				"language":       lang,
				"text":           rec.Text,
				"word_count":     len(rec.Words),
				"last_word_end":  lastEnd,
				"prompt_version": rec.PromptVersion,
				"sequence":       meta.Sequence,
			},
		})
		b.opts.Recorder.Log(CommLogEntry{
			From: "phone_module", To: "translator", Kind: "translator.observe", Track: meta.Track,
			WindowID: meta.WindowID,
			Summary:  fmt.Sprintf("텍스트 스트림 전달 → 번역 모듈.Observe (%q, seq=%d, quiet=%.0fms)", rec.Text, meta.Sequence, meta.QuietMS),
			Payload: map[string]any{
				"window_id":     meta.WindowID,
				"sequence":      meta.Sequence,
				"samples":       meta.Samples,
				"quiet_ms":      meta.QuietMS,
				"text":          rec.Text,
				"word_count":    len(rec.Words),
				"last_word_end": lastEnd,
			},
		})
		if obsErr := b.translator.Observe(meta, rec); obsErr != nil {
			b.opts.Recorder.Log(CommLogEntry{
				From: "translator", To: "phone_module", Kind: "translator.observe_error", Track: meta.Track,
				WindowID: meta.WindowID,
				Summary:  "번역 모듈 Observe 오류: " + obsErr.Error(),
				Payload:  map[string]any{"error": obsErr.Error()},
			})
			b.ackBufferOnError(meta, "observe_error", obsErr.Error())
		}
	}()
	return nil
}

func (b *Bridge) ackBufferOnError(meta interpreter.Audio, reason, msg string) {
	var next *AudioWindow
	b.mu.Lock()
	if meta.Track == "shop" {
		next = b.phoneBuf.Ack(meta.WindowID, meta.Sequence, reason)
	} else if b.userBuf.InFlight() {
		next = b.userBuf.Ack(meta.WindowID, meta.Sequence, reason)
	}
	b.mu.Unlock()
	b.emit(interpreter.Event{"type": "recovery", "track": meta.Track, "reason": reason, "message": msg})
	b.emit(interpreter.Event{"type": "audio.processed", "track": meta.Track, "window_id": meta.WindowID, "sequence": meta.Sequence, "reason": reason})
	if next != nil {
		_ = b.transcribeAndObserve(next.Meta, next.WAV)
	}
}

func (b *Bridge) isOutboundActiveLocked() bool {
	return len(b.outboundQueue) > 0 || b.activeSynthCancel != nil || len(b.pendingMarks) > 0
}

// FeedUserPCM은 16 kHz 한국어 PCM 샘플을 누적 버퍼와 STT를 거쳐 번역 모듈로 보낸다.
// AutoBargeIn이 켜져 있고 일본어 송출이 진행 중일 때 사용자가 일정 시간 이상 말하면 자동으로 clear를 걸고 새 발화를 보존한다.
func (b *Bridge) FeedUserPCM(samples16k []float32) error {
	if len(samples16k) == 0 {
		return nil
	}
	var bargeCmd string
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errors.New("phone bridge is closed")
	}
	if b.opts.AutoBargeIn && b.isOutboundActiveLocked() {
		if sampleRMS(samples16k) >= b.opts.BargeInThreshold {
			b.bargeInVoicedMS += float64(len(samples16k)) / 16.0
			if b.bargeInVoicedMS >= float64(b.opts.BargeInMS) && time.Since(b.lastBargeInAt) >= 600*time.Millisecond {
				b.bargeInVoicedMS = 0
				b.lastBargeInAt = time.Now()
				b.bargeInSeq++
				bargeCmd = fmt.Sprintf("auto-barge-%d", b.bargeInSeq)
			}
		} else {
			b.bargeInVoicedMS = 0
		}
	} else {
		b.bargeInVoicedMS = 0
	}
	b.mu.Unlock()

	if bargeCmd != "" {
		b.opts.Recorder.Log(CommLogEntry{
			From: "phone_module", To: "translator", Kind: "playback.barge_in", Track: "user",
			Summary: fmt.Sprintf("사용자 음성 감지로 자동 끼어들기(barge-in) 중단 (command=%s)", bargeCmd),
			Payload: map[string]any{"command_id": bargeCmd},
		})
		_ = b.StopOutputWithReason(bargeCmd, "barge_in", true)
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return errors.New("phone bridge is closed")
	}
	win, limitErr := b.userBuf.Add(samples16k)
	b.mu.Unlock()
	if limitErr != nil {
		b.emit(interpreter.Event{"type": "recovery", "track": "user", "reason": "window_limit", "message": limitErr.Error()})
		return nil
	}
	if win != nil {
		return b.transcribeAndObserve(win.Meta, win.WAV)
	}
	return nil
}

// FeedUserWAV는 PCM16 모노 WAV를 프레임 단위로 나누어 사용자 입력(user 트랙)으로 주입한다.
func (b *Bridge) FeedUserWAV(ctx context.Context, wav []byte, pace time.Duration) error {
	samples, err := pcm.Decode16k(wav, 120)
	if err != nil {
		return err
	}
	// 마지막 발화가 무음 기준(900 ms)을 채울 수 있도록 2.2초 무음을 뒤에 붙인다.
	padded := append(samples, make([]float32, 16000*22/10)...)
	for off := 0; off < len(padded); off += 1600 {
		end := off + 1600
		if end > len(padded) {
			end = len(padded)
		}
		if err := b.FeedUserPCM(padded[off:end]); err != nil {
			return err
		}
		if pace > 0 {
			t := time.NewTimer(pace)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-b.ctx.Done():
				t.Stop()
				return b.ctx.Err()
			case <-t.C:
			}
		}
	}
	return nil
}

// StopOutput은 사용자의 일본어 송출 중단 요청을 번역 모듈에 전달하고 내부 사용자 버퍼를 비운다.
func (b *Bridge) StopOutput(commandID string) error {
	return b.StopOutputWithReason(commandID, "user_requested", false)
}

// StopOutputWithReason은 중단 사유와 버퍼 보존 여부(자동 끼어들기 시 true)를 지정해 송출을 중단한다.
func (b *Bridge) StopOutputWithReason(commandID, reason string, preserveUserBuffer bool) error {
	if reason == "" {
		reason = "user_requested"
	}
	b.mu.Lock()
	if preserveUserBuffer {
		b.userBuf.ReopenWindow()
	} else {
		b.userBuf.Discard("")
	}
	if reason == "barge_in" {
		b.stats.BargeIns++
	}
	b.mu.Unlock()
	if r, ok := b.translator.(interface {
		StopOutputWithReason(commandID, reason string) error
	}); ok {
		return r.StopOutputWithReason(commandID, reason)
	}
	return b.translator.StopOutput(commandID)
}

// HandlePhoneMark는 전화 회선에서 재생 완료(mark)를 받으면 대기 중인 송출을 완료로 알린다.
// 중단(clear)으로 취소된 세대의 mark는 무시해 전달 완료로 오인하지 않는다.
func (b *Bridge) HandlePhoneMark(name string) {
	if name == "" {
		return
	}
	b.mu.Lock()
	pm, ok := b.pendingMarks[name]
	if !ok || pm.generation != b.generation {
		b.mu.Unlock()
		return
	}
	delete(b.pendingMarks, name)
	b.stats.MarksCompleted++
	b.stats.OutboundDelivered++
	close(pm.done)
	cb := b.opts.OnPhoneDelivered
	b.mu.Unlock()

	completedEv := interpreter.Event{
		"type":        "playback.completed",
		"track":       "user",
		"segment_id":  pm.segmentID,
		"source_text": pm.sourceText,
		"text":        pm.text,
		"full_text":   pm.fullText,
		"generation":  pm.generation,
		"sequence":    pm.sequence,
		"chunk_index": pm.chunkIndex,
		"final_chunk": pm.finalChunk,
		"mark":        name,
	}
	b.opts.Recorder.RecordTurnEvent(completedEv)
	b.opts.Recorder.Log(CommLogEntry{
		From: "phone_line", To: "phone_module", Kind: "phone.mark.ack", Track: "user",
		SegmentID: pm.segmentID,
		Summary:   fmt.Sprintf("전화 재생 완료 확인(mark=%s): %q", name, pm.text),
		Payload: map[string]any{
			"mark":        name,
			"segment_id":  pm.segmentID,
			"source_text": pm.sourceText,
			"text":        pm.text,
			"full_text":   pm.fullText,
			"generation":  pm.generation,
			"sequence":    pm.sequence,
			"chunk_index": pm.chunkIndex,
			"final_chunk": pm.finalChunk,
		},
	})
	b.emit(completedEv)
	// 절 단위 스트리밍 송출일 때는 마지막 절까지 전화 재생(mark)이 끝났을 때만 전체 문장을 상대(MockShopPeer)에 전달한다.
	if cb != nil && pm.finalChunk {
		delivered := pm.fullText
		if delivered == "" {
			delivered = pm.text
		}
		cb(delivered)
	}
}

// Close는 연결된 번역 세션까지 닫고 백그라운드 고루틴 종료를 기다린다.
func (b *Bridge) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	if b.activeSynthCancel != nil {
		b.activeSynthCancel()
		b.activeSynthCancel = nil
	}
	b.outboundQueue = nil
	for id, pm := range b.pendingMarks {
		close(pm.done)
		delete(b.pendingMarks, id)
	}
	b.phoneBuf.Close()
	b.userBuf.Close()
	b.mu.Unlock()

	b.cancel()
	b.translator.Close()
	b.wg.Wait()
}

func (b *Bridge) silenceLoop() {
	defer b.wg.Done()
	ticker := time.NewTicker(b.opts.SilenceTick)
	defer ticker.Stop()
	ms := int(b.opts.SilenceTick / time.Millisecond)
	if ms < 20 {
		ms = 20
	}
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			b.mu.Lock()
			shouldTick := b.phoneBuf.HasAudio() && !b.phoneBuf.InFlight() && !b.sttWorking["shop"] && time.Since(b.lastPhoneAudioAt) >= b.opts.SilenceTick
			b.mu.Unlock()
			if shouldTick {
				_ = b.TickPhoneSilence(ms)
			}
		}
	}
}

func (b *Bridge) eventLoop() {
	defer b.wg.Done()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-b.translator.Done():
			b.emit(interpreter.Event{"type": "translator.closed"})
			return
		case ev, ok := <-b.translator.Events():
			if !ok {
				return
			}
			b.handleTranslatorEvent(ev)
		}
	}
}

func (b *Bridge) handleTranslatorEvent(ev interpreter.Event) {
	kind, _ := ev["type"].(string)
	track, _ := ev["track"].(string)

	var audioFile string
	if kind == "source.commit" {
		wid := asString(ev["window_id"])
		through := asInt(ev["through_samples"])
		if track == "user" {
			if clip, ok := b.opts.Recorder.CommitUserMicClip(wid, asString(ev["text"]), through); ok {
				audioFile = clip.Filename
				ev["audio_file"] = clip.Filename
			}
		} else if track == "shop" {
			if clip, ok := b.opts.Recorder.CommitShopAudioClip(wid, asString(ev["text"]), through); ok {
				audioFile = clip.Filename
				ev["audio_file"] = clip.Filename
			}
		}
	}

	b.opts.Recorder.RecordTurnEvent(ev)
	if b.opts.Recorder != nil {
		entry := CommLogEntry{
			From:      "translator",
			To:        "phone_module",
			Kind:      "translator." + kind,
			Track:     track,
			WindowID:  asString(ev["window_id"]),
			SegmentID: asString(ev["segment_id"]),
			Summary:   summarizeTranslatorEvent(ev),
			AudioFile: audioFile,
			Payload:   cloneEventPayload(ev),
		}
		if ms := asInt(ev["latency_ms"]); ms > 0 {
			entry.LatencyMS = int64Ptr(int64(ms))
		}
		b.opts.Recorder.Log(entry)
	}

	switch kind {
	case "audio.processed":
		wid, _ := ev["window_id"].(string)
		seq := int64(asInt(ev["sequence"]))
		reason, _ := ev["reason"].(string)
		var next *AudioWindow
		b.mu.Lock()
		if track == "shop" {
			next = b.phoneBuf.Ack(wid, seq, reason)
		} else if track == "user" && b.userBuf.InFlight() {
			next = b.userBuf.Ack(wid, seq, reason)
		}
		b.mu.Unlock()
		if next != nil {
			_ = b.transcribeAndObserve(next.Meta, next.WAV)
		}
	case "audio.consume":
		wid, _ := ev["window_id"].(string)
		through := asInt(ev["through_samples"])
		if track == "user" {
			b.opts.Recorder.ConsumeUserWindow(wid)
		} else if track == "shop" {
			b.opts.Recorder.ConsumeShopWindow(wid)
		}
		var next *AudioWindow
		b.mu.Lock()
		if track == "shop" {
			next = b.phoneBuf.Consume(wid, through)
		} else if track == "user" && b.userBuf.HasAudio() {
			next = b.userBuf.Consume(wid, through)
		}
		b.mu.Unlock()
		if next != nil {
			_ = b.transcribeAndObserve(next.Meta, next.WAV)
		}
	case "audio.discard":
		wid, _ := ev["window_id"].(string)
		if track == "user" {
			b.opts.Recorder.ConsumeUserWindow(wid)
		} else if track == "shop" {
			b.opts.Recorder.ConsumeShopWindow(wid)
		}
		b.mu.Lock()
		if track == "shop" {
			b.phoneBuf.Discard(wid)
		} else if track == "user" {
			b.userBuf.Discard(wid)
		}
		b.mu.Unlock()
	case "tts.request":
		finalChunk := true
		if fc, ok := ev["final_chunk"].(bool); ok {
			finalChunk = fc
		}
		text := asString(ev["text"])
		fullText := asString(ev["full_text"])
		if fullText == "" {
			fullText = text
		}
		item := outboundSpeech{
			segmentID:  asString(ev["segment_id"]),
			sourceText: asString(ev["source_text"]),
			text:       text,
			fullText:   fullText,
			generation: asInt(ev["generation"]),
			sequence:   asInt(ev["sequence"]),
			chunkIndex: asInt(ev["chunk_index"]),
			finalChunk: finalChunk,
		}
		b.mu.Lock()
		if !b.closed && item.generation == b.generation && item.text != "" {
			if len(b.outboundQueue) >= 32 {
				b.mu.Unlock()
				b.emit(interpreter.Event{"type": "recovery", "track": "user", "reason": "phone_output_capacity", "message": "전화 송출 대기열이 가득 찼습니다. 송출을 중단한 뒤 다시 말해 주세요."})
				return
			}
			b.outboundQueue = append(b.outboundQueue, item)
			b.mu.Unlock()
			b.wakeSpeaker()
		} else {
			b.mu.Unlock()
		}
	case "playback.clear":
		commandID := asString(ev["command_id"])
		nextGen := asInt(ev["next_generation"])
		b.clearOutbound(commandID, nextGen)
	}

	b.emit(ev)
}

func (b *Bridge) clearOutbound(commandID string, nextGen int) {
	b.mu.Lock()
	b.generation = nextGen
	b.outboundQueue = nil
	if b.activeSynthCancel != nil {
		b.activeSynthCancel()
		b.activeSynthCancel = nil
	}
	cancelled := make([]*pendingMark, 0, len(b.pendingMarks))
	for id, pm := range b.pendingMarks {
		cancelled = append(cancelled, pm)
		close(pm.done)
		delete(b.pendingMarks, id)
	}
	sink := b.phone
	b.mu.Unlock()

	if sink != nil {
		b.opts.Recorder.Log(CommLogEntry{
			From: "phone_module", To: "phone_line", Kind: "phone.outbound.clear", Track: "user",
			Summary: fmt.Sprintf("전화 재생 중단 신호 전송 (command=%s, next_gen=%d, 취소 %d건)", commandID, nextGen, len(cancelled)),
			Payload: map[string]any{"command_id": commandID, "next_generation": nextGen, "cancelled_count": len(cancelled)},
		})
		if err := sink.SendClear(); err != nil {
			b.emit(interpreter.Event{"type": "recovery", "track": "user", "reason": "phone_clear_error", "message": "전화 재생 중단 신호를 보내지 못했습니다."})
		} else {
			b.mu.Lock()
			b.stats.ClearsSent++
			b.mu.Unlock()
		}
	}
	for _, pm := range cancelled {
		ev := interpreter.Event{
			"type":        "playback.cancelled",
			"track":       "user",
			"segment_id":  pm.segmentID,
			"source_text": pm.sourceText,
			"text":        pm.text,
			"generation":  pm.generation,
		}
		b.opts.Recorder.RecordTurnEvent(ev)
		b.emit(ev)
	}
	if commandID != "" {
		b.opts.Recorder.Log(CommLogEntry{
			From: "phone_module", To: "translator", Kind: "translator.cleared", Track: "user",
			Summary: fmt.Sprintf("재생 중단 완료 보고 → 번역 모듈.Cleared (command=%s)", commandID),
			Payload: map[string]any{"command_id": commandID},
		})
		b.translator.Cleared(commandID)
	}
}

func (b *Bridge) speakerLoop() {
	defer b.wg.Done()
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return
		}
		if len(b.outboundQueue) == 0 || b.phone == nil {
			b.mu.Unlock()
			select {
			case <-b.ctx.Done():
				return
			case <-b.outboundWake:
				continue
			}
		}
		item := b.outboundQueue[0]
		b.outboundQueue = b.outboundQueue[1:]
		if item.generation != b.generation {
			b.mu.Unlock()
			continue
		}
		sink := b.phone
		synthCtx, synthCancel := context.WithTimeout(b.ctx, 15*time.Second)
		b.activeSynthCancel = synthCancel
		b.mu.Unlock()

		b.deliverToPhone(synthCtx, synthCancel, sink, item)
	}
}

func (b *Bridge) deliverToPhone(synthCtx context.Context, synthCancel context.CancelFunc, sink PhoneSink, item outboundSpeech) {
	defer func() {
		synthCancel()
		b.mu.Lock()
		b.activeSynthCancel = nil
		b.mu.Unlock()
	}()
	if b.synth == nil {
		b.emit(interpreter.Event{"type": "recovery", "track": "user", "reason": "tts_unavailable", "message": "일본어 음성 합성기가 설정되지 않았습니다."})
		return
	}
	b.opts.Recorder.Log(CommLogEntry{
		From: "phone_module", To: "tts", Kind: "tts.synthesize.request", Track: "user",
		SegmentID: item.segmentID,
		Summary:   fmt.Sprintf("일본어 TTS 합성 요청: %q", item.text),
		Payload:   map[string]any{"segment_id": item.segmentID, "source_text": item.sourceText, "text": item.text, "generation": item.generation},
	})
	started := time.Now()
	wav, err := b.synth.Synthesize(synthCtx, item.text)
	synthLatency := time.Since(started).Milliseconds()
	if err != nil {
		b.opts.Recorder.Log(CommLogEntry{
			From: "tts", To: "phone_module", Kind: "tts.synthesize.error", Track: "user",
			SegmentID: item.segmentID, LatencyMS: int64Ptr(synthLatency),
			Summary: "일본어 TTS 합성 실패: " + err.Error(),
		})
		if synthCtx.Err() == nil && b.ctx.Err() == nil {
			b.emit(interpreter.Event{"type": "recovery", "track": "user", "reason": "tts_error", "message": "일본어 음성 합성에 실패했습니다."})
		}
		return
	}
	pcmu, err := pcm.WAVToPCMU8k(wav)
	if err != nil || len(pcmu) == 0 {
		b.emit(interpreter.Event{"type": "recovery", "track": "user", "reason": "pcmu_encode_error", "message": "전화용 8 kHz PCMU 변환에 실패했습니다."})
		return
	}
	var outClipFile string
	if clip, err := b.opts.Recorder.SavePCMUClip("user_phone_out", "user", "매장 송출 일본어 (8 kHz PCMU)", item.text, item.segmentID, pcmu); err == nil {
		outClipFile = clip.Filename
	}
	b.opts.Recorder.Log(CommLogEntry{
		From: "tts", To: "phone_module", Kind: "tts.synthesize.response", Track: "user",
		SegmentID: item.segmentID, LatencyMS: int64Ptr(synthLatency), AudioFile: outClipFile,
		Summary: fmt.Sprintf("일본어 TTS → 8 kHz PCMU 변환 완료 (%dB WAV → %dB PCMU, %.2fs)", len(wav), len(pcmu), float64(len(pcmu))/8000.0),
		Payload: map[string]any{"segment_id": item.segmentID, "text": item.text, "wav_bytes": len(wav), "pcmu_bytes": len(pcmu), "frames": (len(pcmu) + 159) / 160},
	})

	markID := fmt.Sprintf("seg-%s-g%d-s%d", item.segmentID, item.generation, item.sequence)
	pm := &pendingMark{
		generation: item.generation,
		segmentID:  item.segmentID,
		sourceText: item.sourceText,
		text:       item.text,
		fullText:   item.fullText,
		sequence:   item.sequence,
		chunkIndex: item.chunkIndex,
		finalChunk: item.finalChunk,
		done:       make(chan struct{}),
	}

	b.mu.Lock()
	if b.closed || b.generation != item.generation || b.phone != sink {
		b.mu.Unlock()
		return
	}
	b.pendingMarks[markID] = pm
	b.mu.Unlock()

	startedEv := interpreter.Event{
		"type":        "playback.started",
		"track":       "user",
		"segment_id":  item.segmentID,
		"source_text": item.sourceText,
		"text":        item.text,
		"full_text":   item.fullText,
		"generation":  item.generation,
		"sequence":    item.sequence,
		"chunk_index": item.chunkIndex,
		"final_chunk": item.finalChunk,
		"mark":        markID,
		"pcmu_bytes":  len(pcmu),
	}
	if outClipFile != "" {
		startedEv["audio_file"] = outClipFile
	}
	b.opts.Recorder.RecordTurnEvent(startedEv)
	b.emit(startedEv)

	framesSent := 0
	// 8 kHz PCMU는 20 ms당 160바이트 프레임 단위로 전화 송신기(PhoneSink)에 넘긴다.
	for off := 0; off < len(pcmu); off += 160 {
		b.mu.Lock()
		stale := b.closed || b.generation != item.generation || b.phone != sink
		b.mu.Unlock()
		if stale {
			return
		}
		end := off + 160
		if end > len(pcmu) {
			end = len(pcmu)
		}
		chunk := pcmu[off:end]
		if err := sink.SendPCMU(chunk); err != nil {
			b.mu.Lock()
			if cur, ok := b.pendingMarks[markID]; ok && cur == pm {
				delete(b.pendingMarks, markID)
				close(pm.done)
			}
			b.mu.Unlock()
			b.emit(interpreter.Event{"type": "recovery", "track": "user", "reason": "phone_send_error", "message": "전화 오디오 송출에 실패했습니다."})
			return
		}
		b.opts.Recorder.AppendPhoneOutboundPCMU(chunk)
		framesSent++
		b.mu.Lock()
		b.stats.OutboundFrames++
		b.stats.OutboundBytes += int64(end - off)
		b.mu.Unlock()
	}

	b.mu.Lock()
	stale := b.closed || b.generation != item.generation || b.phone != sink
	b.mu.Unlock()
	if stale {
		return
	}
	b.opts.Recorder.Log(CommLogEntry{
		From: "phone_module", To: "phone_line", Kind: "phone.outbound.pcmu", Track: "user",
		SegmentID: item.segmentID, AudioFile: outClipFile,
		Summary: fmt.Sprintf("8 kHz PCMU %d프레임(%dB) + mark(%s) 송출: %q", framesSent, len(pcmu), markID, item.text),
		Payload: map[string]any{"segment_id": item.segmentID, "mark": markID, "frames": framesSent, "pcmu_bytes": len(pcmu), "text": item.text},
	})
	if err := sink.SendMark(markID); err != nil {
		b.mu.Lock()
		if cur, ok := b.pendingMarks[markID]; ok && cur == pm {
			delete(b.pendingMarks, markID)
			close(pm.done)
		}
		b.mu.Unlock()
		b.emit(interpreter.Event{"type": "recovery", "track": "user", "reason": "phone_mark_error", "message": "전화 재생 확인(mark) 전송에 실패했습니다."})
		return
	}
	b.mu.Lock()
	b.stats.MarksSent++
	b.mu.Unlock()

	timer := time.NewTimer(b.opts.MarkTimeout)
	defer timer.Stop()
	select {
	case <-pm.done:
	case <-b.ctx.Done():
	case <-timer.C:
		b.mu.Lock()
		if cur, ok := b.pendingMarks[markID]; ok && cur == pm {
			delete(b.pendingMarks, markID)
			close(pm.done)
		}
		b.mu.Unlock()
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func cloneEventPayload(ev interpreter.Event) map[string]any {
	out := make(map[string]any, len(ev))
	for k, v := range ev {
		out[k] = v
	}
	return out
}

func summarizeTranslatorEvent(ev interpreter.Event) string {
	kind := asString(ev["type"])
	track := asString(ev["track"])
	warnSuffix := ""
	if ws, ok := ev["warnings"].([]interpreter.Warning); ok && len(ws) > 0 {
		warnSuffix = fmt.Sprintf(" [확인 경고 %d건]", len(ws))
	}
	switch kind {
	case "transcript":
		return fmt.Sprintf("잠정 원문 (%s): %q%s", track, asString(ev["text"]), warnSuffix)
	case "chunk.request":
		return fmt.Sprintf("번역 시점 판단 요청 (%s): %q", track, asString(ev["text"]))
	case "chunk.wait":
		return fmt.Sprintf("대기 (%s, %s): %q", track, asString(ev["reason"]), asString(ev["text"]))
	case "chunk.decision":
		if fast, _ := ev["fast_path"].(bool); fast {
			return fmt.Sprintf("규칙 즉시 판단=%s (%s, %s): %q", asString(ev["label"]), track, asString(ev["fast_reason"]), asString(ev["text"]))
		}
		return fmt.Sprintf("판단 결과=%s (%s): %q", asString(ev["label"]), track, asString(ev["text"]))
	case "source.commit":
		return fmt.Sprintf("원문 구간 1회 확정 (%s, through=%d): %q%s", track, asInt(ev["through_samples"]), asString(ev["text"]), warnSuffix)
	case "caption.update":
		tag := "확정"
		if prov, _ := ev["provisional"].(bool); prov {
			tag = "잠정"
		}
		return fmt.Sprintf("매장 한국어 자막(%s): %q%s", tag, asString(ev["text"]), warnSuffix)
	case "caption.invalidate":
		return fmt.Sprintf("자막 무효화 (%s): %s", asString(ev["segment_id"]), asString(ev["reason"]))
	case "tts.request":
		return fmt.Sprintf("확정 일본어 송출 요청: %q → %q%s", asString(ev["source_text"]), asString(ev["text"]), warnSuffix)
	case "playback.clear":
		return fmt.Sprintf("재생 중단 지시 (command=%s, next_gen=%d)", asString(ev["command_id"]), asInt(ev["next_generation"]))
	case "audio.consume":
		return fmt.Sprintf("앞부분 오디오 소비 (%s, %s, through=%d)", track, asString(ev["window_id"]), asInt(ev["through_samples"]))
	case "audio.discard":
		return fmt.Sprintf("오디오 윈도우 폐기 (%s, %s)", track, asString(ev["window_id"]))
	case "audio.processed":
		return fmt.Sprintf("오디오 처리 확인 (%s, seq=%d, %s)", track, asInt(ev["sequence"]), asString(ev["reason"]))
	case "recovery":
		return fmt.Sprintf("복구 안내 (%s, %s): %s", track, asString(ev["reason"]), asString(ev["message"]))
	default:
		return kind
	}
}
