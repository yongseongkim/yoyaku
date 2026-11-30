package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yoyaku/internal/app"
	"yoyaku/internal/interpreter"
	"yoyaku/internal/pcm"
	"yoyaku/internal/worker"
)

func makeUtteranceWAV(t *testing.T, utterances []float64, gapSec float64) []byte {
	t.Helper()
	var samples []float32
	for i, dur := range utterances {
		n := int(dur * 16000)
		for j := 0; j < n; j++ {
			samples = append(samples, float32(math.Sin(2*math.Pi*800*float64(j)/16000))*0.25)
		}
		if i < len(utterances)-1 {
			samples = append(samples, make([]float32, int(gapSec*16000))...)
		}
	}
	return pcm.Encode(samples)
}

func TestStreamBufferAccumulatesAndConsumesPrefix(t *testing.T) {
	b := newStreamBuffer("shop", 900)
	voiceFrame := make([]float32, 1600)
	for i := range voiceFrame {
		voiceFrame[i] = float32(math.Sin(2*math.Pi*600*float64(i)/16000)) * 0.25
	}
	silentFrame := make([]float32, 1600)
	var first *windowPayload
	for i := 0; i < 12; i++ {
		p, err := b.add(voiceFrame)
		if err != nil {
			t.Fatal(err)
		}
		if p != nil && first == nil {
			first = p
		}
	}
	if first == nil || first.WindowID != "shop-1" || first.Sequence != 1 || first.Samples < 14400 {
		t.Fatalf("unexpected first window: %#v", first)
	}
	// 앞부분 8,000샘플만 덜어내면 다음 윈도우 ID(shop-2)로 넘어가고 뒷부분 오디오를 남겨야 한다.
	b.ack(first.WindowID, first.Sequence, "processed")
	next := b.consume("shop-1", 8000)
	if b.id() != "shop-2" || b.frames == 0 {
		t.Fatalf("tail audio lost after prefix consume: id=%s frames=%d", b.id(), b.frames)
	}
	if next != nil && next.WindowID != "shop-2" {
		t.Fatalf("unexpected window after consume: %#v", next)
	}
	// 전체를 덜어내면 버퍼가 비고 이후 무음은 프리버퍼로만 쌓인다.
	b.consume(b.id(), b.frames)
	if b.frames != 0 {
		t.Fatalf("expected empty buffer, got %d frames", b.frames)
	}
	if p, err := b.add(silentFrame); err != nil || p != nil {
		t.Fatalf("silence triggered send: %#v %v", p, err)
	}
}

func TestReplayAudioStreamsDegradedWAVAndSavesReport(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"/models/gemma-4-26b-a4b-it-4bit"}]}`)
		case "/health":
			_, _ = io.WriteString(w, `{"ready":true,"languages":["ko","ja"],"incremental_windows":true}`)
		case "/transcribe":
			wav, _ := io.ReadAll(r.Body)
			sec := float64(len(wav)-44) / 32000.0
			text := "お電話ありがとうございます。"
			if r.Header.Get("X-Source-Language") == "ko" {
				text = "예약하고 싶습니다."
			}
			_ = json.NewEncoder(w).Encode(interpreter.Recognition{
				Text:          text,
				Words:         []interpreter.Word{{Word: text, End: math.Min(sec, 0.8)}},
				Language:      r.Header.Get("X-Source-Language"),
				PromptVersion: "reservation-asr-v2-native",
			})
		case "/v1/chat/completions":
			var body struct {
				Messages []struct{ Role, Content string }
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			reply := "전화 주셔서 감사합니다."
			if body.Messages[0].Content == worker.Prompts.Chunk {
				reply = "R"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": reply}, "finish_reason": "stop"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	client, err := worker.New(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	client.LLMURL = backend.URL
	client.SpeechURL = backend.URL
	client.ControlURL = backend.URL
	webApp, err := app.New(ctx, root, client)
	if err != nil {
		t.Fatal(err)
	}
	defer webApp.Close()
	srv := httptest.NewServer(webApp)
	defer srv.Close()

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "shop-call.wav")
	degradedPath := filepath.Join(dir, "shop-phone.wav")
	reportPath := filepath.Join(dir, "report.json")
	if err := os.WriteFile(srcPath, makeUtteranceWAV(t, []float64{1.1}, 0), 0600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err = runReplayAudio(ctx, root, replayConfig{
		Addr:         strings.TrimPrefix(srv.URL, "http://"),
		WAVPath:      srcPath,
		Language:     "ja",
		Phone:        true,
		SNRDB:        12,
		Seed:         7,
		StepMS:       900,
		FrameMS:      100,
		SaveDegraded: degradedPath,
		OutPath:      reportPath,
		MinPace:      650 * time.Millisecond,
		SettleWait:   300 * time.Millisecond,
	}, &out)
	if err != nil {
		t.Fatalf("replay failed: %v\noutput: %s", err, out.String())
	}
	degraded, err := os.ReadFile(degradedPath)
	if err != nil || app.ValidateWAV(degraded) != nil {
		t.Fatalf("saved degraded WAV invalid: %v", err)
	}
	reportBytes, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Degraded bool          `json:"degraded_telephony"`
		Summary  replaySummary `json:"summary"`
	}
	if err := json.Unmarshal(reportBytes, &report); err != nil {
		t.Fatal(err)
	}
	if !report.Degraded || len(report.Summary.Commits) == 0 || len(report.Summary.FinalTranslations) == 0 {
		t.Fatalf("unexpected replay summary: %+v", report)
	}
}
