package cli

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/coder/websocket"
	"yoyaku/internal/pcm"
)

type replayConfig struct {
	Addr         string
	WAVPath      string
	Language     string
	Phone        bool
	SNRDB        float64
	Seed         int64
	StepMS       int
	FrameMS      int
	Realtime     bool
	SaveDegraded string
	DegradeOnly  bool
	OutPath      string
	MinPace      time.Duration
	SettleWait   time.Duration
}

type windowPayload struct {
	Track    string
	WindowID string
	Sequence int
	Samples  int
	QuietMS  int
	WAV      []byte
	Quiet    bool
}

// streamBuffer는 브라우저 public/continuous-audio.js의 ContinuousAudioBuffer 동작을 Go에서 재현한다.
// 유성 구간 감지, 프리버퍼, 900 ms 간격 누적 전송, 무음 확인 상한, audio.consume 시 앞부분 덜어내기를 같은 규칙으로 수행한다.
type streamBuffer struct {
	track         string
	intervalMS    float64
	maxMS         float64
	counter       int
	sequence      int
	chunks        [][]float32
	pre           [][]float32
	frames        int
	clockMS       float64
	lastVoiceMS   float64
	hasVoice      bool
	voicedMS      float64
	lastSentMS    float64
	confirmations int
	inFlight      *windowPayload
	closed        bool
	limitErr      error
}

func newStreamBuffer(track string, intervalMS int) *streamBuffer {
	if intervalMS < 100 {
		intervalMS = 900
	}
	return &streamBuffer{
		track:      track,
		intervalMS: float64(intervalMS),
		maxMS:      20000,
		counter:    1,
		lastSentMS: math.Inf(-1),
	}
}

func (b *streamBuffer) id() string { return fmt.Sprintf("%s-%d", b.track, b.counter) }

func frameRMS(samples []float32) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum / float64(len(samples)))
}

func (b *streamBuffer) add(samples []float32) (*windowPayload, error) {
	if b.closed || len(samples) == 0 {
		return nil, b.limitErr
	}
	ms := float64(len(samples)) / 16.0
	b.clockMS += ms
	voiced := frameRMS(samples) >= 0.012
	if b.frames == 0 && !voiced {
		b.pre = append(b.pre, samples)
		if len(b.pre) > 3 {
			b.pre = b.pre[1:]
		}
		return nil, nil
	}
	if b.frames == 0 {
		b.chunks = append(b.chunks[:0], b.pre...)
		b.pre = nil
		for _, c := range b.chunks {
			b.frames += len(c)
		}
	}
	if voiced {
		b.lastVoiceMS = b.clockMS
		b.hasVoice = true
		b.voicedMS += ms
		b.confirmations = 0
	}
	if voiced || (b.hasVoice && b.clockMS-b.lastVoiceMS <= 1000) {
		b.chunks = append(b.chunks, samples)
		b.frames += len(samples)
	}
	if float64(b.frames)/16.0 > b.maxMS {
		b.closed = true
		b.limitErr = errors.New("20초 안에 안정된 의미 구간을 확정하지 못했습니다")
		return nil, b.limitErr
	}
	return b.pump(), nil
}

func (b *streamBuffer) pump() *windowPayload {
	if b.closed || b.inFlight != nil || float64(b.frames)/16000.0 < 0.9 || b.voicedMS < 120 || b.clockMS-b.lastSentMS < b.intervalMS {
		return nil
	}
	quiet := 0.0
	if b.hasVoice {
		quiet = b.clockMS - b.lastVoiceMS
	}
	if quiet >= 900 && b.confirmations >= 2 {
		return nil
	}
	if quiet >= 900 {
		b.confirmations++
	}
	flat := make([]float32, 0, b.frames)
	for _, c := range b.chunks {
		flat = append(flat, c...)
	}
	wav := pcm.Encode(flat)
	b.sequence++
	qms := int(math.Round(quiet))
	if qms > 5000 {
		qms = 5000
	}
	if qms < 0 {
		qms = 0
	}
	payload := &windowPayload{
		Track:    b.track,
		WindowID: b.id(),
		Sequence: b.sequence,
		Samples:  len(flat),
		QuietMS:  qms,
		WAV:      wav,
		Quiet:    quiet >= 900,
	}
	b.inFlight = payload
	b.lastSentMS = b.clockMS
	return payload
}

func (b *streamBuffer) ack(windowID string, sequence int, reason string) *windowPayload {
	if b.inFlight != nil && b.inFlight.WindowID == windowID && b.inFlight.Sequence == sequence {
		if reason == "busy" && b.inFlight.Quiet && b.confirmations > 0 {
			b.confirmations--
		}
		b.inFlight = nil
		return b.pump()
	}
	return nil
}

func (b *streamBuffer) consume(windowID string, throughSamples int) *windowPayload {
	if windowID != b.id() || throughSamples < 1 || throughSamples > b.frames {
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
		if frameRMS(c) >= 0.012 {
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

type replaySummary struct {
	WindowsSent         int      `json:"windows_sent"`
	TranscriptRevisions int      `json:"transcript_revisions"`
	CaptionUpdates      int      `json:"caption_updates"`
	CaptionInvalidated  int      `json:"caption_invalidated"`
	DecisionsR          int      `json:"decisions_r"`
	DecisionsW          int      `json:"decisions_w"`
	Commits             []string `json:"commits"`
	FinalTranslations   []string `json:"final_translations"`
	Recoveries          int      `json:"recoveries"`
}

func replayAudioCommand(ctx context.Context, root, addr string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("replay-audio", flag.ContinueOnError)
	fs.SetOutput(out)
	cfg := replayConfig{Addr: addr, MinPace: 650 * time.Millisecond, SettleWait: 2500 * time.Millisecond}
	fs.BoolVar(&cfg.Phone, "phone", false, "300~3,400 Hz 대역통과와 8 kHz G.711 PCMU 전화 음질 열화 적용")
	fs.Float64Var(&cfg.SNRDB, "snr", 12, "전화 음질 열화 시 식당 배경 소음 SNR(dB). 0이면 소음 제외")
	fs.Int64Var(&cfg.Seed, "seed", 1, "배경 소음 난수 시드")
	fs.IntVar(&cfg.StepMS, "step-ms", 900, "연속 누적 윈도우 전송 간격(ms)")
	fs.IntVar(&cfg.FrameMS, "frame-ms", 100, "오디오 프레임 공급 단위(ms)")
	fs.BoolVar(&cfg.Realtime, "realtime", false, "실제 발화 속도로 대기하며 전송")
	fs.StringVar(&cfg.SaveDegraded, "save-degraded", "", "열화한 16 kHz WAV를 저장할 경로")
	fs.BoolVar(&cfg.DegradeOnly, "degrade-only", false, "통역 서버에 연결하지 않고 열화 WAV만 생성")
	fs.StringVar(&cfg.OutPath, "out", "", "리포트 JSON 저장 경로")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 2 || (rest[1] != "ko" && rest[1] != "ja") {
		return errors.New("Use replay-audio [--phone] [--snr 12] [--realtime] PATH.wav ko|ja")
	}
	cfg.WAVPath = rest[0]
	cfg.Language = rest[1]
	return runReplayAudio(ctx, root, cfg, out)
}

func runReplayAudio(parent context.Context, root string, cfg replayConfig, out io.Writer) error {
	raw, err := os.ReadFile(cfg.WAVPath)
	if err != nil {
		return err
	}
	sourceHash := sha256.Sum256(raw)
	samples, err := pcm.Decode16k(raw, 120)
	if err != nil {
		return err
	}
	if cfg.Phone {
		samples = pcm.DegradeTelephonySamples(samples, pcm.TelephonyOptions{NoiseSNRDB: cfg.SNRDB, Seed: cfg.Seed})
	}
	if cfg.SaveDegraded != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.SaveDegraded), 0755); err != nil {
			return err
		}
		if err := os.WriteFile(cfg.SaveDegraded, pcm.Encode(samples), 0644); err != nil {
			return err
		}
		fmt.Fprintln(out, "Saved audio:", cfg.SaveDegraded)
	}
	if cfg.DegradeOnly {
		return nil
	}
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:3002"
	}
	track := "user"
	if cfg.Language == "ja" {
		track = "shop"
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	base := "http://" + cfg.Addr
	conn, _, err := websocket.Dial(ctx, "ws://"+cfg.Addr+"/api/live", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {base}}})
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(2 * 1024 * 1024)

	var (
		mu                sync.Mutex
		events            []map[string]any
		summary           = replaySummary{Commits: []string{}, FinalTranslations: []string{}}
		buf               = newStreamBuffer(track, cfg.StepMS)
		lastSendAt        time.Time
		lastWindowID      string
		lastEventAt       = time.Now()
		committedSegments = map[string]bool{}
		finalizedSegments = map[string]bool{}
		eventCh           = make(chan struct{}, 64)
		readErrCh         = make(chan error, 1)
		modelName         string
		pendingQueue      []*windowPayload
		sendMu            sync.Mutex
	)
	sendWindow := func(p *windowPayload) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		if !cfg.Realtime && p.WindowID == lastWindowID && cfg.MinPace > 0 {
			if wait := cfg.MinPace - time.Since(lastSendAt); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					t.Stop()
					return ctx.Err()
				case <-t.C:
				}
			}
		}
		msg := map[string]any{
			"type":      "audio",
			"track":     p.Track,
			"window_id": p.WindowID,
			"sequence":  p.Sequence,
			"samples":   p.Samples,
			"quiet_ms":  p.QuietMS,
			"wav":       base64.StdEncoding.EncodeToString(p.WAV),
		}
		data, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
			return err
		}
		lastSendAt = time.Now()
		lastWindowID = p.WindowID
		mu.Lock()
		summary.WindowsSent++
		mu.Unlock()
		return nil
	}

	_, readyRaw, err := conn.Read(ctx)
	if err != nil {
		return err
	}
	var ready map[string]any
	if err := json.Unmarshal(readyRaw, &ready); err != nil || ready["type"] != "ready" {
		return errors.New("Live socket did not become ready")
	}
	modelName, _ = ready["model"].(string)
	events = append(events, ready)

	go func() {
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				readErrCh <- err
				return
			}
			var ev map[string]any
			if err := json.Unmarshal(data, &ev); err != nil {
				readErrCh <- err
				return
			}
			var follow *windowPayload
			mu.Lock()
			events = append(events, ev)
			lastEventAt = time.Now()
			kind, _ := ev["type"].(string)
			switch kind {
			case "audio.processed":
				wid, _ := ev["window_id"].(string)
				seq := int(numberField(ev["sequence"]))
				reason, _ := ev["reason"].(string)
				follow = buf.ack(wid, seq, reason)
			case "audio.consume":
				wid, _ := ev["window_id"].(string)
				through := int(numberField(ev["through_samples"]))
				follow = buf.consume(wid, through)
			case "transcript":
				summary.TranscriptRevisions++
			case "caption.update":
				summary.CaptionUpdates++
				if prov, _ := ev["provisional"].(bool); !prov {
					if text, _ := ev["text"].(string); text != "" {
						summary.FinalTranslations = append(summary.FinalTranslations, text)
					}
					if seg, _ := ev["segment_id"].(string); seg != "" {
						finalizedSegments[seg] = true
					}
				}
			case "caption.invalidate":
				summary.CaptionInvalidated++
			case "chunk.decision":
				switch ev["label"] {
				case "R":
					summary.DecisionsR++
				case "W":
					summary.DecisionsW++
				}
			case "source.commit":
				if text, _ := ev["text"].(string); text != "" {
					summary.Commits = append(summary.Commits, text)
				}
				if wid, _ := ev["window_id"].(string); wid != "" {
					committedSegments[wid] = true
				}
			case "tts.request":
				if text, _ := ev["text"].(string); text != "" {
					summary.FinalTranslations = append(summary.FinalTranslations, text)
				}
				if seg, _ := ev["segment_id"].(string); seg != "" {
					finalizedSegments[seg] = true
				}
			case "recovery":
				summary.Recoveries++
			case "error":
				mu.Unlock()
				readErrCh <- fmt.Errorf("live error: %v", ev["message"])
				return
			}
			if follow != nil {
				pendingQueue = append(pendingQueue, follow)
			}
			mu.Unlock()
			select {
			case eventCh <- struct{}{}:
			default:
			}
		}
	}()

	flushPending := func() error {
		for {
			mu.Lock()
			if len(pendingQueue) == 0 {
				mu.Unlock()
				return nil
			}
			next := pendingQueue[0]
			pendingQueue = pendingQueue[1:]
			mu.Unlock()
			if err := sendWindow(next); err != nil {
				return err
			}
		}
	}

	waitIdle := func() error {
		for {
			mu.Lock()
			busy := buf.inFlight != nil
			mu.Unlock()
			if !busy {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case err := <-readErrCh:
				return err
			case <-eventCh:
			}
		}
	}
	allFinalizedLocked := func() bool {
		for wid := range committedSegments {
			if !finalizedSegments[wid] {
				return false
			}
		}
		return true
	}

	frameSamples := cfg.FrameMS * 16
	if frameSamples < 160 {
		frameSamples = 1600
	}
	// 녹음 끝의 마지막 발화가 안정화되고 무음 기준(900 ms)을 채울 수 있도록 2.5초 무음을 덧붙인다.
	padded := append(append([]float32(nil), samples...), make([]float32, 16000*25/10)...)
	for offset := 0; offset < len(padded); offset += frameSamples {
		end := offset + frameSamples
		if end > len(padded) {
			end = len(padded)
		}
		if cfg.Realtime {
			d := time.Duration(end-offset) * time.Second / 16000
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case err := <-readErrCh:
				t.Stop()
				return err
			case <-t.C:
			}
		}
		if err := flushPending(); err != nil {
			return err
		}
		mu.Lock()
		payload, limitErr := buf.add(padded[offset:end])
		mu.Unlock()
		if limitErr != nil {
			return limitErr
		}
		if payload != nil {
			if err := sendWindow(payload); err != nil {
				return err
			}
			// 비실시간 모드에서는 직전 인식 응답을 기다린 뒤 다음 프레임을 진행해 불필요한 busy 드롭을 막는다.
			if !cfg.Realtime {
				if err := waitIdle(); err != nil {
					return err
				}
			}
		} else if !cfg.Realtime {
			if err := waitIdle(); err != nil {
				return err
			}
		}
	}

	// 마지막 프레임 전송 뒤 비동기로 도착하는 확정·번역 이벤트를 놓치지 않도록 잠시 기다린다.
	settle := cfg.SettleWait
	if settle <= 0 {
		settle = 2500 * time.Millisecond
	}
	settleDeadline := time.Now().Add(settle * 4)
	idleTimer := time.NewTimer(100 * time.Millisecond)
	defer idleTimer.Stop()
	for {
		if err := flushPending(); err != nil {
			return err
		}
		mu.Lock()
		quietFor := time.Since(lastEventAt)
		doneWaiting := (buf.inFlight == nil && allFinalizedLocked() && len(pendingQueue) == 0 && quietFor >= settle) || time.Now().After(settleDeadline)
		mu.Unlock()
		if doneWaiting {
			break
		}
		idleTimer.Reset(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-readErrCh:
			return err
		case <-eventCh:
		case <-idleTimer.C:
		}
	}
	mu.Lock()
	report := map[string]any{
		"protocol":            "go-audio-stream-replay-v1",
		"at":                  time.Now().UTC(),
		"model":               modelName,
		"track":               track,
		"language":            cfg.Language,
		"source_wav":          cfg.WAVPath,
		"source_sha256":       hex.EncodeToString(sourceHash[:]),
		"audio_duration_s":    float64(len(samples)) / 16000.0,
		"degraded_telephony":  cfg.Phone,
		"noise_snr_db":        cfg.SNRDB,
		"noise_seed":          cfg.Seed,
		"step_ms":             cfg.StepMS,
		"frame_ms":            cfg.FrameMS,
		"realtime":            cfg.Realtime,
		"summary":             summary,
		"events":              events,
		"translation_quality": "Requires human semantic review; delivery and commit counts do not prove translation accuracy.",
	}
	mu.Unlock()

	outPath := cfg.OutPath
	if outPath == "" {
		dir := filepath.Join(root, ".artifacts/replay-audio")
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
		outPath = filepath.Join(dir, time.Now().UTC().Format("20060102T150405.000000000Z")+".json")
	} else if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(report, "", "  ")
	if err := os.WriteFile(outPath, append(data, '\n'), 0644); err != nil {
		return err
	}
	fmt.Fprintf(out, "Audio replay (%s, phone=%v): windows=%d revisions=%d R=%d W=%d commits=%d invalidated=%d recoveries=%d\n",
		track, cfg.Phone, summary.WindowsSent, summary.TranscriptRevisions, summary.DecisionsR, summary.DecisionsW, len(summary.Commits), summary.CaptionInvalidated, summary.Recoveries)
	for i, c := range summary.Commits {
		fmt.Fprintf(out, "  commit[%d]: %s\n", i+1, c)
	}
	for i, tr := range summary.FinalTranslations {
		fmt.Fprintf(out, "  final[%d]:  %s\n", i+1, tr)
	}
	fmt.Fprintln(out, "Report:", outPath)
	return nil
}

func numberField(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	default:
		return 0
	}
}
