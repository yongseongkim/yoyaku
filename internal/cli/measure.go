package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"yoyaku/internal/app"
	"yoyaku/internal/interpreter"
	"yoyaku/internal/pcm"
	"yoyaku/internal/phonebridge"
	"yoyaku/internal/worker"
)

type latencyStats struct {
	N        int     `json:"n"`
	MinMS    float64 `json:"min_ms"`
	P50MS    float64 `json:"p50_ms"`
	P95MS    float64 `json:"p95_ms"`
	MaxMS    float64 `json:"max_ms"`
	SpreadMS float64 `json:"spread_ms"`
}

func summarizeMS(vals []float64) latencyStats {
	if len(vals) == 0 {
		return latencyStats{}
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	pct := func(p float64) float64 {
		if len(cp) == 1 {
			return round1(cp[0])
		}
		rank := p * float64(len(cp)-1)
		lo := int(math.Floor(rank))
		hi := int(math.Ceil(rank))
		if lo == hi {
			return round1(cp[lo])
		}
		frac := rank - float64(lo)
		return round1(cp[lo]*(1-frac) + cp[hi]*frac)
	}
	return latencyStats{
		N:        len(cp),
		MinMS:    round1(cp[0]),
		P50MS:    pct(0.50),
		P95MS:    pct(0.95),
		MaxMS:    round1(cp[len(cp)-1]),
		SpreadMS: round1(cp[len(cp)-1] - cp[0]),
	}
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

type audioTrial struct {
	Trial               int      `json:"trial"`
	Config              string   `json:"config"`
	CommitAfterEndMS    float64  `json:"commit_after_speech_end_ms"`
	FirstOutAfterEndMS  float64  `json:"first_output_after_speech_end_ms"`
	FinalOutAfterEndMS  float64  `json:"final_output_after_speech_end_ms"`
	STTWindows          int      `json:"stt_windows"`
	STTTotalMS          float64  `json:"stt_total_ms"`
	STTLastMS           float64  `json:"stt_last_ms"`
	JudgeCalls          int      `json:"judge_calls"`
	JudgeFastHits       int      `json:"judge_fast_hits"`
	JudgeLLMTotalMS     float64  `json:"judge_llm_total_ms"`
	TranslateFirstMS    float64  `json:"translate_first_ms"`
	TranslateTotalMS    float64  `json:"translate_total_ms"`
	TTSChunks           int      `json:"tts_chunks"`
	TranscriptRevisions int      `json:"transcript_revisions"`
	CaptionInvalidated  int      `json:"caption_invalidated"`
	Commits             []string `json:"commits"`
	FinalOutputs        []string `json:"final_outputs"`
}

type audioScenarioSummary struct {
	Name             string       `json:"name"`
	Track            string       `json:"track"`
	Degraded         bool         `json:"degraded_telephony"`
	SpeechDurationMS float64      `json:"speech_duration_ms"`
	Baseline         armSummary   `json:"baseline"`
	LowLatency       armSummary   `json:"low_latency"`
	Trials           []audioTrial `json:"trials"`
}

type armSummary struct {
	CommitAfterEndMS   latencyStats `json:"commit_after_speech_end_ms"`
	FirstOutAfterEndMS latencyStats `json:"first_output_after_speech_end_ms"`
	FinalOutAfterEndMS latencyStats `json:"final_output_after_speech_end_ms"`
	STTLastMS          latencyStats `json:"stt_last_ms"`
	JudgeLLMTotalMS    latencyStats `json:"judge_llm_total_ms"`
	TranslateTotalMS   latencyStats `json:"translate_total_ms"`
	AvgSTTWindows      float64      `json:"avg_stt_windows"`
	AvgRevisions       float64      `json:"avg_transcript_revisions"`
	AvgInvalidated     float64      `json:"avg_caption_invalidated"`
	AvgFastJudgeHits   float64      `json:"avg_fast_judge_hits"`
	SampleCommit       string       `json:"sample_commit"`
	SampleOutput       string       `json:"sample_output"`
}

type streamTTSTrial struct {
	Trial             int      `json:"trial"`
	Mode              string   `json:"mode"`
	LLMFirstClauseMS  float64  `json:"llm_first_clause_ms"`
	LLMFullMS         float64  `json:"llm_full_ms"`
	FirstAudioReadyMS float64  `json:"first_audio_ready_ms"`
	AllAudioReadyMS   float64  `json:"all_audio_ready_ms"`
	KyokoFirstMS      float64  `json:"kyoko_first_ms"`
	Chunks            int      `json:"chunks"`
	ChunkTexts        []string `json:"chunk_texts"`
	FullText          string   `json:"full_text"`
}

type streamTTSCaseReport struct {
	ID         string           `json:"id"`
	Korean     string           `json:"korean"`
	NonStream  streamArmSummary `json:"non_stream"`
	Streaming  streamArmSummary `json:"streaming"`
	Trials     []streamTTSTrial `json:"trials"`
}

type streamArmSummary struct {
	LLMFirstClauseMS  latencyStats `json:"llm_first_clause_ms"`
	LLMFullMS         latencyStats `json:"llm_full_ms"`
	FirstAudioReadyMS latencyStats `json:"first_audio_ready_ms"`
	AllAudioReadyMS   latencyStats `json:"all_audio_ready_ms"`
	KyokoFirstMS      latencyStats `json:"kyoko_first_ms"`
	SplitTrials       int          `json:"split_trials"`
	SampleChunks      []string     `json:"sample_chunks"`
}

type summaryCaseReport struct {
	ID           string                         `json:"id"`
	Expected     map[string]string              `json:"expected"`
	ValidJSON    int                            `json:"valid_json"`
	StatusMatch  int                            `json:"status_match"`
	LatencyMS    latencyStats                   `json:"latency_ms"`
	SampleOutput phonebridge.ReservationSummary `json:"sample_output"`
}

func measureLatencyCommand(ctx context.Context, root string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("measure-latency", flag.ContinueOnError)
	fs.SetOutput(out)
	trials := fs.Int("trials", 5, "시나리오별 반복 횟수 (워밍업 1회 별도 제외)")
	outPath := fs.String("out", "", "결과 JSON 저장 경로")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *trials < 1 {
		return errors.New("trials must be >= 1")
	}

	client, err := worker.New(ctx, root)
	if err != nil {
		return err
	}
	activeModel, err := client.Model(ctx)
	if err != nil {
		return fmt.Errorf("로컬 LLM(:8091)에 연결할 수 없습니다. ./yoyaku serve를 먼저 실행해 주세요: %w", err)
	}
	if activeModel.TranslationOnly {
		return errors.New("실시간 통역 실측에는 범용 LLM이 필요합니다")
	}
	if _, err := client.SpeechHealth(ctx); err != nil {
		return fmt.Errorf("로컬 음성 서버(:8092)에 연결할 수 없습니다: %w", err)
	}

	fmt.Fprintf(out, "=== Yoyaku 실측 시작 (model=%s, trials=%d + warmup 1) ===\n", activeModel.Profile, *trials)

	// 1. 오디오 스트리밍 파이프라인 실측 (Baseline 900/600/700 vs LowLatency 350/350/500)
	userWAV, err := os.ReadFile(filepath.Join(root, "testdata/audio/user.wav"))
	if err != nil {
		return err
	}
	shopWAV, err := os.ReadFile(filepath.Join(root, "testdata/audio/shop.wav"))
	if err != nil {
		return err
	}
	userSamples, err := pcm.Decode16k(userWAV, 120)
	if err != nil {
		return err
	}
	shopSamples, err := pcm.Decode16k(shopWAV, 120)
	if err != nil {
		return err
	}
	shopPhoneSamples := pcm.DegradeTelephonySamples(shopSamples, pcm.TelephonyOptions{NoiseSNRDB: 12, Seed: 1})

	audioSpecs := []struct {
		name     string
		track    string
		degraded bool
		samples  []float32
	}{
		{"user_clean_ko", "user", false, userSamples},
		{"shop_clean_ja", "shop", false, shopSamples},
		{"shop_phone_snr12_ja", "shop", true, shopPhoneSamples},
	}

	var audioReports []audioScenarioSummary
	for _, spec := range audioSpecs {
		fmt.Fprintf(out, "\n[1/3 오디오 스트리밍] %s (track=%s, phone=%v)\n", spec.name, spec.track, spec.degraded)
		// 워밍업 1회씩 (결과에서 제외)
		if _, err := runAudioArm(ctx, client, activeModel.Profile, spec.track, spec.samples, false); err != nil {
			return fmt.Errorf("warmup baseline %s: %w", spec.name, err)
		}
		if _, err := runAudioArm(ctx, client, activeModel.Profile, spec.track, spec.samples, true); err != nil {
			return fmt.Errorf("warmup low_latency %s: %w", spec.name, err)
		}

		var allTrials []audioTrial
		var baseTrials, lowTrials []audioTrial
		for i := 1; i <= *trials; i++ {
			// 교차 실행(A/B 인터리빙)으로 캐시·발열 드리프트 편향을 배제한다.
			runLowFirst := i%2 == 0
			order := []bool{false, true}
			if runLowFirst {
				order = []bool{true, false}
			}
			for _, low := range order {
				tr, err := runAudioArm(ctx, client, activeModel.Profile, spec.track, spec.samples, low)
				if err != nil {
					return fmt.Errorf("trial %d %s (low=%v): %w", i, spec.name, low, err)
				}
				tr.Trial = i
				allTrials = append(allTrials, tr)
				if low {
					lowTrials = append(lowTrials, tr)
				} else {
					baseTrials = append(baseTrials, tr)
				}
			}
		}
		rep := audioScenarioSummary{
			Name:             spec.name,
			Track:            spec.track,
			Degraded:         spec.degraded,
			SpeechDurationMS: round1(lastVoicedMS(spec.samples)),
			Baseline:         aggregateAudioArm(baseTrials),
			LowLatency:       aggregateAudioArm(lowTrials),
			Trials:           allTrials,
		}
		audioReports = append(audioReports, rep)
		fmt.Fprintf(out, "  baseline    commit p50=%.0fms (p95=%.0f, spread=%.0f) | first_out p50=%.0fms | final_out p50=%.0fms | win=%.1f rev=%.1f inv=%.1f\n",
			rep.Baseline.CommitAfterEndMS.P50MS, rep.Baseline.CommitAfterEndMS.P95MS, rep.Baseline.CommitAfterEndMS.SpreadMS,
			rep.Baseline.FirstOutAfterEndMS.P50MS, rep.Baseline.FinalOutAfterEndMS.P50MS,
			rep.Baseline.AvgSTTWindows, rep.Baseline.AvgRevisions, rep.Baseline.AvgInvalidated)
		fmt.Fprintf(out, "  low_latency commit p50=%.0fms (p95=%.0f, spread=%.0f) | first_out p50=%.0fms | final_out p50=%.0fms | win=%.1f rev=%.1f inv=%.1f fast=%.1f\n",
			rep.LowLatency.CommitAfterEndMS.P50MS, rep.LowLatency.CommitAfterEndMS.P95MS, rep.LowLatency.CommitAfterEndMS.SpreadMS,
			rep.LowLatency.FirstOutAfterEndMS.P50MS, rep.LowLatency.FinalOutAfterEndMS.P50MS,
			rep.LowLatency.AvgSTTWindows, rep.LowLatency.AvgRevisions, rep.LowLatency.AvgInvalidated, rep.LowLatency.AvgFastJudgeHits)
	}

	// 2. 다절 스트리밍 TTS TTFB + Kyoko 합성 실측
	streamCases := []struct {
		id     string
		korean string
	}{
		{"two-sentences-booking", "11월 14일 저녁 7시에 네 명으로 예약하고 싶은데요. 자리는 카운터로 부탁드립니다."},
		{"allergy-long-clause", "새우 알레르기가 있어서요, 새우로 우려낸 육수도 못 먹습니다."},
		{"correction-and-name", "두 명이 아니라 네 명으로 바꾸고 싶고요, 이름은 김민수입니다."},
	}
	fmt.Fprintf(out, "\n[2/3 다절 스트리밍 TTS TTFB + Kyoko]\n")
	var streamReports []streamTTSCaseReport
	for _, sc := range streamCases {
		// 워밍업 1회씩
		if _, err := runStreamTTSArm(ctx, client, activeModel.Profile, sc.korean, false); err != nil {
			return fmt.Errorf("warmup stream non-stream %s: %w", sc.id, err)
		}
		if _, err := runStreamTTSArm(ctx, client, activeModel.Profile, sc.korean, true); err != nil {
			return fmt.Errorf("warmup stream streaming %s: %w", sc.id, err)
		}
		var trialsList, nonList, strList []streamTTSTrial
		for i := 1; i <= *trials; i++ {
			order := []bool{false, true}
			if i%2 == 0 {
				order = []bool{true, false}
			}
			for _, streaming := range order {
				tr, err := runStreamTTSArm(ctx, client, activeModel.Profile, sc.korean, streaming)
				if err != nil {
					return fmt.Errorf("stream trial %d %s (stream=%v): %w", i, sc.id, streaming, err)
				}
				tr.Trial = i
				trialsList = append(trialsList, tr)
				if streaming {
					strList = append(strList, tr)
				} else {
					nonList = append(nonList, tr)
				}
			}
		}
		rep := streamTTSCaseReport{
			ID:        sc.id,
			Korean:    sc.korean,
			NonStream: aggregateStreamArm(nonList),
			Streaming: aggregateStreamArm(strList),
			Trials:    trialsList,
		}
		streamReports = append(streamReports, rep)
		fmt.Fprintf(out, "  %s: non_stream audio_ready p50=%.0fms (llm=%.0fms) vs streaming first_audio p50=%.0fms (llm_first=%.0fms, all_audio=%.0fms, split=%d/%d)\n",
			sc.id, rep.NonStream.FirstAudioReadyMS.P50MS, rep.NonStream.LLMFullMS.P50MS,
			rep.Streaming.FirstAudioReadyMS.P50MS, rep.Streaming.LLMFirstClauseMS.P50MS,
			rep.Streaming.AllAudioReadyMS.P50MS, rep.Streaming.SplitTrials, *trials)
	}

	// 3. 실제 로컬 LLM 예약 요약 추출(CompleteIdle + ParseReservationSummary) 정확도·지연 실측
	summaryCases := []struct {
		id       string
		turns    []interpreter.Turn
		expected map[string]string
	}{
		{
			id: "requested-correction-allergy",
			turns: []interpreter.Turn{
				{Speaker: "shop", Text: "はい、お電話ありがとうございます。居酒屋さくらでございます。"},
				{Speaker: "user", Text: "12월 5일 저녁 7시 반에 두 명, 아니 네 명으로 카운터 예약하고 싶어요."},
				{Speaker: "shop", Text: "12月5日19時半から4名様、カウンター席ですね。お名前とアレルギーの有無を教えていただけますか。"},
				{Speaker: "user", Text: "이름은 강유리고요, 메밀 알레르기가 있어요."},
			},
			expected: map[string]string{"status": "requested", "party_size": "4", "name": "강유리"},
		},
		{
			id: "confirmed-by-shop",
			turns: []interpreter.Turn{
				{Speaker: "user", Text: "11월 14일 19시에 2명 김민수로 예약 부탁합니다."},
				{Speaker: "shop", Text: "当日キャンセルは全額キャンセル料がかかりますがよろしいでしょうか。"},
				{Speaker: "user", Text: "네, 괜찮습니다."},
				{Speaker: "shop", Text: "かしこまりました。11月14日19時から2名様、キム・ミンス様のご予約で承りました。"},
			},
			expected: map[string]string{"status": "confirmed_by_shop", "party_size": "2", "name": "김민수"},
		},
		{
			id: "full-waitlist-unconfirmed",
			turns: []interpreter.Turn{
				{Speaker: "user", Text: "내일 저녁 7시에 세 명 자리 있을까요?"},
				{Speaker: "shop", Text: "申し訳ございません、19時は満席でございまして、20時からでしたらご案内できます。いかがでしょうか。"},
				{Speaker: "user", Text: "아, 그럼 잠깐만요, 일행한테 물어볼게요."},
			},
			expected: map[string]string{"status": "unconfirmed", "party_size": "3"},
		},
	}
	fmt.Fprintf(out, "\n[3/3 예약 정보 요약 추출 (CompleteIdle + ParseReservationSummary)]\n")
	var summaryReports []summaryCaseReport
	for _, sc := range summaryCases {
		payload, err := phonebridge.BuildSummaryPayload(sc.turns)
		if err != nil {
			return err
		}
		// 워밍업 1회
		_, _ = client.CompleteIdle(ctx, worker.Prompts.Summary, payload, activeModel.Profile, 256)

		var lats []float64
		validJSON := 0
		statusMatch := 0
		var sample phonebridge.ReservationSummary
		for i := 0; i < *trials; i++ {
			res, err := client.CompleteIdle(ctx, worker.Prompts.Summary, payload, activeModel.Profile, 256)
			if err != nil {
				return fmt.Errorf("summary trial %d %s: %w", i+1, sc.id, err)
			}
			lats = append(lats, res.LatencyMS)
			parsed, err := phonebridge.ParseReservationSummary(res.Text)
			if err == nil {
				validJSON++
				parsed.PromptVersion = worker.Prompts.SummaryVersion
				parsed.LatencyMS = res.LatencyMS
				sample = parsed
				if parsed.Status == sc.expected["status"] {
					statusMatch++
				}
			}
		}
		rep := summaryCaseReport{
			ID:           sc.id,
			Expected:     sc.expected,
			ValidJSON:    validJSON,
			StatusMatch:  statusMatch,
			LatencyMS:    summarizeMS(lats),
			SampleOutput: sample,
		}
		summaryReports = append(summaryReports, rep)
		fmt.Fprintf(out, "  %s: valid_json=%d/%d status_match=%d/%d latency p50=%.0fms (p95=%.0f, spread=%.0f) -> status=%s party=%q date=%q time=%q name=%q\n",
			sc.id, validJSON, *trials, statusMatch, *trials,
			rep.LatencyMS.P50MS, rep.LatencyMS.P95MS, rep.LatencyMS.SpreadMS,
			sample.Status, sample.PartySize, sample.Date, sample.Time, sample.Name)
	}

	report := map[string]any{
		"protocol":          "yoyaku-measure-latency-v1",
		"at":                time.Now().UTC(),
		"model":             activeModel.Profile,
		"trials":            *trials,
		"warmup_discarded":  1,
		"audio_streaming":   audioReports,
		"multi_clause_tts":  streamReports,
		"summary_extract":   summaryReports,
	}
	target := *outPath
	if target == "" {
		dir := filepath.Join(root, ".artifacts/measure-latency")
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
		target = filepath.Join(dir, time.Now().UTC().Format("20060102T150405Z")+".json")
	} else if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(target, append(data, '\n'), 0644); err != nil {
		return err
	}
	fmt.Fprintln(out, "\nSaved measurement report:", target)
	return nil
}

func lastVoicedMS(samples []float32) float64 {
	frame := 1600
	lastEnd := 0
	for off := 0; off < len(samples); off += frame {
		end := off + frame
		if end > len(samples) {
			end = len(samples)
		}
		var sum float64
		for _, s := range samples[off:end] {
			sum += float64(s) * float64(s)
		}
		if math.Sqrt(sum/float64(end-off)) >= 0.012 {
			lastEnd = end
		}
	}
	return float64(lastEnd) / 16.0
}

func runAudioArm(parent context.Context, client *worker.Client, modelName, track string, samples []float32, lowLatency bool) (audioTrial, error) {
	ctx, cancel := context.WithTimeout(parent, 45*time.Second)
	defer cancel()

	cfgName := "baseline"
	bufOpts := phonebridge.BufferOptions{IntervalMS: 900, MinAudioMS: 900, QuietConfirmMS: 900}
	sessOpts := interpreter.Options{
		StableFor:       600 * time.Millisecond,
		Lookahead:       400 * time.Millisecond,
		QuietFor:        700,
		CaptionDebounce: 120 * time.Millisecond,
		CaptionMaxWait:  350 * time.Millisecond,
		FastJudge:       false,
		StreamTTS:       false,
	}
	if lowLatency {
		cfgName = "low_latency"
		bufOpts = phonebridge.BufferOptions{} // defaults: 350 / 450 / 500
		sessOpts = interpreter.LowLatencyOptions()
	}

	buf := phonebridge.NewStreamBuffer(track, bufOpts)
	session := interpreter.New(ctx, client, modelName, sessOpts)
	defer session.Close()

	speechEndSample := int(lastVoicedMS(samples) * 16.0)
	if speechEndSample <= 0 || speechEndSample > len(samples) {
		speechEndSample = len(samples)
	}
	padded := append(append([]float32(nil), samples...), make([]float32, 16000*3)...)

	var (
		mu            sync.Mutex
		tr            = audioTrial{Config: cfgName}
		speechEndAt   time.Time
		lastCommitSeg string
		commitAt      time.Time
		segFirstOut   = map[string]time.Time{}
		segFinalOut   = map[string]time.Time{}
		committedSegs = map[string]bool{}
		finalizedSegs = map[string]bool{}
		doneCh        = make(chan struct{}, 1)
	)
	allFinalizedLocked := func() bool {
		if len(committedSegs) == 0 {
			return false
		}
		for seg := range committedSegs {
			if !finalizedSegs[seg] {
				return false
			}
		}
		return true
	}
	checkDoneLocked := func() bool {
		return !speechEndAt.IsZero() && !buf.HasAudio() && !buf.InFlight() && allFinalizedLocked()
	}

	evDone := make(chan struct{})
	go func() {
		defer close(evDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-session.Done():
				return
			case ev, ok := <-session.Events():
				if !ok {
					return
				}
				now := time.Now()
				kind, _ := ev["type"].(string)
				var follow *phonebridge.AudioWindow
				mu.Lock()
				switch kind {
				case "audio.processed":
					wid, _ := ev["window_id"].(string)
					seq, _ := ev["sequence"].(int64)
					reason, _ := ev["reason"].(string)
					follow = buf.Ack(wid, seq, reason)
				case "audio.consume":
					wid, _ := ev["window_id"].(string)
					through, _ := ev["through_samples"].(int)
					follow = buf.Consume(wid, through)
				case "transcript":
					tr.TranscriptRevisions++
					if ms, ok := ev["latency_ms"].(float64); ok && ms > 0 {
						tr.STTTotalMS += ms
						tr.STTLastMS = ms
					}
				case "chunk.decision":
					tr.JudgeCalls++
					if fp, _ := ev["fast_path"].(bool); fp {
						tr.JudgeFastHits++
					} else if ms, ok := ev["latency_ms"].(float64); ok && ms > 0 {
						tr.JudgeLLMTotalMS += ms
					}
				case "source.commit":
					if txt, _ := ev["text"].(string); txt != "" {
						tr.Commits = append(tr.Commits, txt)
					}
					if wid, _ := ev["window_id"].(string); wid != "" {
						committedSegs[wid] = true
						lastCommitSeg = wid
					}
					commitAt = now
				case "caption.invalidate":
					tr.CaptionInvalidated++
				case "caption.update":
					prov, _ := ev["provisional"].(bool)
					if !prov {
						if txt, _ := ev["text"].(string); txt != "" {
							tr.FinalOutputs = append(tr.FinalOutputs, txt)
						}
						seg, _ := ev["segment_id"].(string)
						if seg != "" {
							finalizedSegs[seg] = true
							if _, exists := segFirstOut[seg]; !exists {
								segFirstOut[seg] = now
							}
							segFinalOut[seg] = now
						}
					}
				case "tts.request":
					tr.TTSChunks++
					seg, _ := ev["segment_id"].(string)
					if seg != "" {
						if _, exists := segFirstOut[seg]; !exists {
							segFirstOut[seg] = now
						}
					}
					isFinal := true
					if fc, ok := ev["final_chunk"].(bool); ok {
						isFinal = fc
					}
					if isFinal {
						full, _ := ev["full_text"].(string)
						if full == "" {
							full, _ = ev["text"].(string)
						}
						if full != "" {
							tr.FinalOutputs = append(tr.FinalOutputs, full)
						}
						if seg != "" {
							finalizedSegs[seg] = true
							segFinalOut[seg] = now
						}
					}
				}
				if checkDoneLocked() {
					select {
					case doneCh <- struct{}{}:
					default:
					}
				}
				mu.Unlock()
				if follow != nil {
					mu.Lock()
					tr.STTWindows++
					mu.Unlock()
					_ = session.Audio(follow.Meta, follow.WAV)
				}
			}
		}
	}()

	const frameSamples = 1600 // 100 ms
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	earlyDone := false
	for off := 0; off < len(padded) && !earlyDone; off += frameSamples {
		end := off + frameSamples
		if end > len(padded) {
			end = len(padded)
		}
		select {
		case <-ctx.Done():
			return tr, ctx.Err()
		case <-doneCh:
			earlyDone = true
			continue
		case <-ticker.C:
		}
		mu.Lock()
		if speechEndAt.IsZero() && end >= speechEndSample {
			speechEndAt = time.Now()
		}
		win, err := buf.Add(padded[off:end])
		if win != nil {
			tr.STTWindows++
		}
		alreadyDone := checkDoneLocked()
		mu.Unlock()
		if err != nil {
			return tr, err
		}
		if win != nil {
			if err := session.Audio(win.Meta, win.WAV); err != nil {
				return tr, err
			}
		}
		if alreadyDone {
			earlyDone = true
		}
	}

	// 패딩 끝난 뒤 진행 중인 번역·확정 완료까지 최대 8초 대기
	if !earlyDone {
		settleEnd := time.Now().Add(8 * time.Second)
		for time.Now().Before(settleEnd) {
			mu.Lock()
			done := allFinalizedLocked() && !buf.InFlight()
			mu.Unlock()
			if done {
				break
			}
			select {
			case <-doneCh:
			case <-time.After(100 * time.Millisecond):
			case <-ctx.Done():
				return tr, ctx.Err()
			}
		}
	}

	session.Close()
	<-evDone

	mu.Lock()
	defer mu.Unlock()
	if speechEndAt.IsZero() {
		return tr, errors.New("speech end timestamp not recorded")
	}
	if !commitAt.IsZero() {
		tr.CommitAfterEndMS = round1(float64(commitAt.Sub(speechEndAt).Microseconds()) / 1000)
	}
	if firstOutAt := segFirstOut[lastCommitSeg]; !firstOutAt.IsZero() {
		tr.FirstOutAfterEndMS = round1(float64(firstOutAt.Sub(speechEndAt).Microseconds()) / 1000)
		if !commitAt.IsZero() && firstOutAt.After(commitAt) {
			tr.TranslateFirstMS = float64(firstOutAt.Sub(commitAt).Microseconds()) / 1000
		}
	}
	if finalOutAt := segFinalOut[lastCommitSeg]; !finalOutAt.IsZero() {
		tr.FinalOutAfterEndMS = round1(float64(finalOutAt.Sub(speechEndAt).Microseconds()) / 1000)
		if !commitAt.IsZero() && finalOutAt.After(commitAt) {
			tr.TranslateTotalMS = float64(finalOutAt.Sub(commitAt).Microseconds()) / 1000
		}
	}
	tr.STTTotalMS = round1(tr.STTTotalMS)
	tr.STTLastMS = round1(tr.STTLastMS)
	tr.JudgeLLMTotalMS = round1(tr.JudgeLLMTotalMS)
	tr.TranslateFirstMS = round1(tr.TranslateFirstMS)
	tr.TranslateTotalMS = round1(tr.TranslateTotalMS)
	return tr, nil
}

func aggregateAudioArm(trials []audioTrial) armSummary {
	var commitMS, firstMS, finalMS, sttLast, judgeLLM, trTotal []float64
	var sumWin, sumRev, sumInv, sumFast float64
	var sampleCommit, sampleOut string
	for _, t := range trials {
		if t.CommitAfterEndMS > 0 || len(t.Commits) > 0 {
			commitMS = append(commitMS, t.CommitAfterEndMS)
		}
		if len(t.FinalOutputs) > 0 {
			firstMS = append(firstMS, t.FirstOutAfterEndMS)
			finalMS = append(finalMS, t.FinalOutAfterEndMS)
		}
		sttLast = append(sttLast, t.STTLastMS)
		judgeLLM = append(judgeLLM, t.JudgeLLMTotalMS)
		trTotal = append(trTotal, t.TranslateTotalMS)
		sumWin += float64(t.STTWindows)
		sumRev += float64(t.TranscriptRevisions)
		sumInv += float64(t.CaptionInvalidated)
		sumFast += float64(t.JudgeFastHits)
		if len(t.Commits) > 0 {
			sampleCommit = strings.Join(t.Commits, " / ")
		}
		if len(t.FinalOutputs) > 0 {
			sampleOut = strings.Join(t.FinalOutputs, " / ")
		}
	}
	n := float64(len(trials))
	if n == 0 {
		n = 1
	}
	return armSummary{
		CommitAfterEndMS:   summarizeMS(commitMS),
		FirstOutAfterEndMS: summarizeMS(firstMS),
		FinalOutAfterEndMS: summarizeMS(finalMS),
		STTLastMS:          summarizeMS(sttLast),
		JudgeLLMTotalMS:    summarizeMS(judgeLLM),
		TranslateTotalMS:   summarizeMS(trTotal),
		AvgSTTWindows:      round1(sumWin / n),
		AvgRevisions:       round1(sumRev / n),
		AvgInvalidated:     round1(sumInv / n),
		AvgFastJudgeHits:   round1(sumFast / n),
		SampleCommit:       sampleCommit,
		SampleOutput:       sampleOut,
	}
}

func runStreamTTSArm(parent context.Context, client *worker.Client, modelName, korean string, streaming bool) (streamTTSTrial, error) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()

	mode := "non_stream"
	if streaming {
		mode = "streaming"
	}
	tr := streamTTSTrial{Mode: mode}

	// 실제 interpreter.Session + clauseSplitter + worker.Client.Translate(OnDelta) + macOS Kyoko TTS 경로를 그대로 측정한다.
	var clock int64 = 1000
	opts := interpreter.LowLatencyOptions()
	opts.StreamTTS = streaming
	opts.FastJudge = false
	opts.Now = func() time.Time { return time.UnixMilli(clock) }

	// 판정 지연을 제거하고 순수 번역 스트리밍 + 절 분할 + Kyoko TTS TTFB를 측정하기 위해 Judge만 즉시 R을 반환하는 래퍼를 쓴다.
	directBackend := &translateOnlyBackend{client: client}
	session := interpreter.New(ctx, directBackend, modelName, opts)
	defer session.Close()

	type ttsJob struct {
		text      string
		final     bool
		startedAt time.Time
	}
	type ttsResult struct {
		firstAudioMS float64
		allAudioMS   float64
		kyokoFirstMS float64
		err          error
	}
	ttsCh := make(chan ttsJob, 16)
	ttsDone := make(chan ttsResult, 1)

	go func() {
		idx := 0
		var res ttsResult
		for job := range ttsCh {
			t0 := time.Now()
			wav, err := app.SynthesizeWAV(ctx, job.text)
			synthMS := float64(time.Since(t0).Microseconds()) / 1000
			if err != nil || len(wav) <= 44 {
				if err == nil {
					err = errors.New("empty kyoko wav")
				}
				res.err = err
				ttsDone <- res
				return
			}
			elapsed := float64(time.Since(job.startedAt).Microseconds()) / 1000
			if idx == 0 {
				res.kyokoFirstMS = synthMS
				res.firstAudioMS = elapsed
			}
			idx++
			if job.final {
				res.allAudioMS = elapsed
				ttsDone <- res
				return
			}
		}
		res.err = errors.New("tts channel closed before final chunk")
		ttsDone <- res
	}()

	meta1 := interpreter.Audio{Track: "user", WindowID: "user-1", Sequence: 1, Samples: 16000, QuietMS: 600}
	rec := interpreter.Recognition{
		Text:     korean,
		Words:    []interpreter.Word{{Word: korean, Start: 0, End: 0.9}},
		Language: "ko",
	}
	if err := session.Observe(meta1, rec); err != nil {
		return tr, err
	}
	clock += 400
	startedAt := time.Now()
	meta2 := interpreter.Audio{Track: "user", WindowID: "user-1", Sequence: 2, Samples: 16000, QuietMS: 600}
	if err := session.Observe(meta2, rec); err != nil {
		return tr, err
	}

	for {
		select {
		case <-ctx.Done():
			return tr, ctx.Err()
		case ev := <-session.Events():
			kind, _ := ev["type"].(string)
			if kind == "source.commit" {
				startedAt = time.Now()
			} else if kind == "tts.request" {
				elapsed := float64(time.Since(startedAt).Microseconds()) / 1000
				chunkText, _ := ev["text"].(string)
				isFinal := true
				if fc, ok := ev["final_chunk"].(bool); ok {
					isFinal = fc
				}
				tr.Chunks++
				tr.ChunkTexts = append(tr.ChunkTexts, chunkText)
				if tr.Chunks == 1 {
					tr.LLMFirstClauseMS = round1(elapsed)
				}
				ttsCh <- ttsJob{text: chunkText, final: isFinal, startedAt: startedAt}
				if isFinal {
					tr.LLMFullMS = round1(elapsed)
					if full, _ := ev["full_text"].(string); full != "" {
						tr.FullText = full
					} else {
						tr.FullText = chunkText
					}
					close(ttsCh)
					res := <-ttsDone
					if res.err != nil {
						return tr, res.err
					}
					tr.FirstAudioReadyMS = round1(res.firstAudioMS)
					tr.AllAudioReadyMS = round1(res.allAudioMS)
					tr.KyokoFirstMS = round1(res.kyokoFirstMS)
					return tr, nil
				}
			} else if kind == "recovery" {
				close(ttsCh)
				return tr, fmt.Errorf("session recovery: %v", ev["message"])
			}
		}
	}
}

type translateOnlyBackend struct {
	client *worker.Client
}

func (b *translateOnlyBackend) Transcribe(ctx context.Context, wav []byte, lang string, ts bool) (interpreter.Recognition, error) {
	return b.client.Transcribe(ctx, wav, lang, ts)
}

func (b *translateOnlyBackend) Judge(context.Context, interpreter.ChunkInput, string) (interpreter.Result, error) {
	return interpreter.Result{Text: "R", PromptVersion: "measure-bypass"}, nil
}

func (b *translateOnlyBackend) Translate(ctx context.Context, input interpreter.TranslationInput, expected string) (interpreter.Result, error) {
	return b.client.Translate(ctx, input, expected)
}

func aggregateStreamArm(trials []streamTTSTrial) streamArmSummary {
	var firstLLM, fullLLM, firstAudio, allAudio, kyoko []float64
	splits := 0
	var sampleChunks []string
	for _, t := range trials {
		firstLLM = append(firstLLM, t.LLMFirstClauseMS)
		fullLLM = append(fullLLM, t.LLMFullMS)
		firstAudio = append(firstAudio, t.FirstAudioReadyMS)
		allAudio = append(allAudio, t.AllAudioReadyMS)
		kyoko = append(kyoko, t.KyokoFirstMS)
		if t.Chunks > 1 {
			splits++
		}
		sampleChunks = t.ChunkTexts
	}
	return streamArmSummary{
		LLMFirstClauseMS:  summarizeMS(firstLLM),
		LLMFullMS:         summarizeMS(fullLLM),
		FirstAudioReadyMS: summarizeMS(firstAudio),
		AllAudioReadyMS:   summarizeMS(allAudio),
		KyokoFirstMS:      summarizeMS(kyoko),
		SplitTrials:       splits,
		SampleChunks:      sampleChunks,
	}
}
