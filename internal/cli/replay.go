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
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/coder/websocket"
	"yoyaku/internal/pcm"
	"yoyaku/internal/phonebridge"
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
	fs.IntVar(&cfg.StepMS, "step-ms", 350, "연속 누적 윈도우 전송 간격(ms)")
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
		buf               = phonebridge.NewStreamBuffer(track, phonebridge.BufferOptions{IntervalMS: cfg.StepMS})
		lastSendAt        time.Time
		lastWindowID      string
		lastEventAt       = time.Now()
		committedSegments = map[string]bool{}
		finalizedSegments = map[string]bool{}
		eventCh           = make(chan struct{}, 64)
		readErrCh         = make(chan error, 1)
		modelName         string
		pendingQueue      []*phonebridge.AudioWindow
		sendMu            sync.Mutex
	)
	sendWindow := func(p *phonebridge.AudioWindow) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		if !cfg.Realtime && p.Meta.WindowID == lastWindowID && cfg.MinPace > 0 {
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
			"track":     p.Meta.Track,
			"window_id": p.Meta.WindowID,
			"sequence":  p.Meta.Sequence,
			"samples":   p.Meta.Samples,
			"quiet_ms":  p.Meta.QuietMS,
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
		lastWindowID = p.Meta.WindowID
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
			var follow *phonebridge.AudioWindow
			mu.Lock()
			events = append(events, ev)
			lastEventAt = time.Now()
			kind, _ := ev["type"].(string)
			switch kind {
			case "audio.processed":
				wid, _ := ev["window_id"].(string)
				seq := int64(numberField(ev["sequence"]))
				reason, _ := ev["reason"].(string)
				follow = buf.Ack(wid, seq, reason)
			case "audio.consume":
				wid, _ := ev["window_id"].(string)
				through := int(numberField(ev["through_samples"]))
				follow = buf.Consume(wid, through)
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
			if err := flushPending(); err != nil {
				return err
			}
			mu.Lock()
			busy := buf.InFlight()
			hasPending := len(pendingQueue) > 0
			mu.Unlock()
			if hasPending {
				continue
			}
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
		payload, limitErr := buf.Add(padded[offset:end])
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
		doneWaiting := (!buf.InFlight() && allFinalizedLocked() && len(pendingQueue) == 0 && quietFor >= settle) || time.Now().After(settleDeadline)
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
