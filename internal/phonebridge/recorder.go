package phonebridge

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"yoyaku/internal/interpreter"
	"yoyaku/internal/pcm"
)

const (
	// 세션 연속 녹음 버퍼는 트랙당 최대 10분(16 kHz PCM16, 약 19.2 MB)으로 제한한다.
	maxContinuousSamples = 16000 * 600
	maxInMemoryLogs      = 2000
)

// CommLogEntry는 모듈 간에 주고받은 단일 통신 이벤트(JSONL 한 줄)다.
type CommLogEntry struct {
	Seq       int64          `json:"seq"`
	At        string         `json:"at"`
	ElapsedMS int64          `json:"elapsed_ms"`
	From      string         `json:"from"`
	To        string         `json:"to"`
	Kind      string         `json:"kind"`
	Track     string         `json:"track,omitempty"`
	WindowID  string         `json:"window_id,omitempty"`
	SegmentID string         `json:"segment_id,omitempty"`
	Summary   string         `json:"summary"`
	LatencyMS *int64         `json:"latency_ms,omitempty"`
	AudioFile string         `json:"audio_file,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
}

// AudioClip은 세션 중 저장된 개별 발화 또는 전체 트랙 WAV 파일 메타데이터다.
type AudioClip struct {
	ID         string `json:"id"`
	Filename   string `json:"filename"`
	Kind       string `json:"kind"` // user_mic | user_phone_out | shop_phone_in | session_user_mic | session_phone_outbound | session_phone_inbound
	Track      string `json:"track"`
	Label      string `json:"label"`
	Text       string `json:"text,omitempty"`
	SegmentID  string `json:"segment_id,omitempty"`
	SampleRate int    `json:"sample_rate"`
	DurationMS int    `json:"duration_ms"`
	Bytes      int    `json:"bytes"`
	CreatedAt  string `json:"created_at"`
}

// ConversationTurn은 메인 UI와 히스토리에서 보여 줄 화자별 원어+번역 한 턴이다.
type ConversationTurn struct {
	Key         string                `json:"key"`
	Track       string                `json:"track"`
	SegmentID   string                `json:"segment_id"`
	Original    string                `json:"original"`
	Translated  string                `json:"translated"`
	Provisional bool                  `json:"provisional"`
	Status      string                `json:"status"`
	Warnings    []interpreter.Warning `json:"warnings,omitempty"`
	AudioFiles  []string              `json:"audio_files,omitempty"`
	UpdatedAt   string                `json:"updated_at"`
}

// SessionMeta는 통화 세션 디렉터리(meta.json)에 저장되는 요약 정보와 대화·오디오 색인이다.
type SessionMeta struct {
	ID                 string              `json:"id"`
	StartedAt          string              `json:"started_at"`
	EndedAt            string              `json:"ended_at,omitempty"`
	Status             string              `json:"status"`
	Model              string              `json:"model"`
	MockShopEnabled    bool                `json:"mock_shop_enabled"`
	ShopScenario       string              `json:"shop_scenario"`
	ShopSituation      string              `json:"shop_situation"`
	LogPath            string              `json:"log_path"`
	Stats              BridgeStats         `json:"stats"`
	LogCount           int64               `json:"log_count"`
	AudioCount         int                 `json:"audio_count"`
	TurnCount          int                 `json:"turn_count"`
	Turns              []ConversationTurn  `json:"turns,omitempty"`
	AudioFiles         []AudioClip         `json:"audio_files,omitempty"`
	ReservationSummary *ReservationSummary `json:"reservation_summary,omitempty"`
}

type SessionDetail struct {
	Meta SessionMeta    `json:"meta"`
	Logs []CommLogEntry `json:"logs"`
}

// SessionRecorder는 통화 세션 하나의 모듈 통신 파일 로그(module-comm.jsonl),
// 대화·메타 요약(meta.json), 발화별·전체 트랙 WAV 녹음(audio/*.wav)을 관리한다.
type SessionRecorder struct {
	mu      sync.Mutex
	baseDir string
	dir     string
	audio   string
	relPath string
	started time.Time
	logFile *os.File
	onEvent func(interpreter.Event)

	seq        int64
	clipSeq    int
	meta       SessionMeta
	logs       []CommLogEntry
	turnIndex  map[string]int
	audioBySeg map[string][]string

	// 사용자/매장 누적 윈도우 추적 및 연속 녹음 버퍼
	userWindowWAV     map[string][]byte
	userWindowWritten map[string]int
	shopWindowWAV     map[string][]byte
	userMicPCM        []int16

	// 전화선 송수신 8 kHz PCMU 연속 녹음 버퍼
	outUpsampler pcm.PCMUUpsampler
	inUpsampler  pcm.PCMUUpsampler
	phoneOutPCM  []int16
	phoneInPCM   []int16

	finalized bool
}

func NewSessionRecorder(logDir, root string, meta SessionMeta, onEvent func(interpreter.Event)) (*SessionRecorder, error) {
	if logDir == "" {
		return nil, errors.New("log directory is empty")
	}
	if !isSafeSessionID(meta.ID) {
		return nil, errors.New("invalid session id")
	}
	dir := filepath.Join(logDir, meta.ID)
	audioDir := filepath.Join(dir, "audio")
	if err := os.MkdirAll(audioDir, 0o755); err != nil {
		return nil, err
	}
	logPath := filepath.Join(dir, "module-comm.jsonl")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}

	rel := logPath
	if root != "" {
		if r, err := filepath.Rel(root, logPath); err == nil && !strings.HasPrefix(r, "..") {
			rel = filepath.ToSlash(r)
		}
	}
	now := time.Now()
	meta.StartedAt = now.Format(time.RFC3339Nano)
	meta.LogPath = rel
	if meta.Status == "" {
		meta.Status = "in-progress"
	}

	rec := &SessionRecorder{
		baseDir:           logDir,
		dir:               dir,
		audio:             audioDir,
		relPath:           rel,
		started:           now,
		logFile:           f,
		onEvent:           onEvent,
		meta:              meta,
		turnIndex:         map[string]int{},
		audioBySeg:        map[string][]string{},
		userWindowWAV:     map[string][]byte{},
		userWindowWritten: map[string]int{},
		shopWindowWAV:     map[string][]byte{},
	}
	rec.writeMetaLocked()
	return rec, nil
}

// LogPath는 프로젝트 루트 기준 상대 경로를 우선 돌려주고, 루트 밖이면 절대 경로를 돌려준다.
func (r *SessionRecorder) LogPath() string {
	if r == nil {
		return ""
	}
	return r.relPath
}

// Log는 모듈 간 통신 한 건을 module-comm.jsonl에 기록하고 실시간 UI 구독자에게 브로드캐스트한다.
func (r *SessionRecorder) Log(entry CommLogEntry) CommLogEntry {
	if r == nil {
		return entry
	}
	r.mu.Lock()
	if r.finalized {
		r.mu.Unlock()
		return entry
	}
	now := time.Now()
	r.seq++
	entry.Seq = r.seq
	entry.At = now.Format(time.RFC3339Nano)
	entry.ElapsedMS = now.Sub(r.started).Milliseconds()
	if entry.ElapsedMS < 0 {
		entry.ElapsedMS = 0
	}

	if r.logFile != nil {
		if data, err := json.Marshal(entry); err == nil {
			_, _ = r.logFile.Write(append(data, '\n'))
		}
	}
	r.meta.LogCount = r.seq
	r.logs = append(r.logs, entry)
	if len(r.logs) > maxInMemoryLogs {
		r.logs = r.logs[len(r.logs)-maxInMemoryLogs:]
	}
	cb := r.onEvent
	r.mu.Unlock()

	if cb != nil {
		cb(interpreter.Event{"type": "debug.log", "entry": entry})
	}
	return entry
}

// AppendUserWindowWAV는 브라우저나 파일 주입에서 들어온 누적 한국어 WAV를 추적해
// 연속 녹음에는 새 샘플만 이어 붙이고, 확정 시점에 정확한 구간 클립을 잘라낼 수 있게 보관한다.
func (r *SessionRecorder) AppendUserWindowWAV(windowID string, wav []byte) {
	if r == nil || windowID == "" || len(wav) <= 44 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalized {
		return
	}
	r.userWindowWAV[windowID] = append([]byte(nil), wav...)
	totalSamples := (len(wav) - 44) / 2
	prev := r.userWindowWritten[windowID]
	if totalSamples <= prev {
		return
	}
	r.userWindowWritten[windowID] = totalSamples
	if len(r.userMicPCM) >= maxContinuousSamples {
		return
	}
	add := totalSamples - prev
	if len(r.userMicPCM)+add > maxContinuousSamples {
		add = maxContinuousSamples - len(r.userMicPCM)
	}
	raw := wav[44+prev*2 : 44+(prev+add)*2]
	for i := 0; i < len(raw); i += 2 {
		r.userMicPCM = append(r.userMicPCM, int16(binary.LittleEndian.Uint16(raw[i:])))
	}
}

// ConsumeUserWindow는 앞부분을 덜어낸 윈도우가 새 번호로 넘어갈 때 이전 누적 길이가 섞이지 않도록 추적 상태를 지운다.
func (r *SessionRecorder) ConsumeUserWindow(windowID string) {
	if r == nil || windowID == "" {
		return
	}
	r.mu.Lock()
	delete(r.userWindowWAV, windowID)
	delete(r.userWindowWritten, windowID)
	r.mu.Unlock()
}

// CommitUserMicClip은 확정된 사용자 발화 구간(throughSamples까지, 0 이하이면 현재 윈도우 전체)을 개별 WAV 파일로 저장한다.
func (r *SessionRecorder) CommitUserMicClip(windowID, text string, throughSamples int) (AudioClip, bool) {
	if r == nil || windowID == "" {
		return AudioClip{}, false
	}
	r.mu.Lock()
	wav, ok := r.userWindowWAV[windowID]
	r.mu.Unlock()
	if !ok || len(wav) <= 44 {
		return AudioClip{}, false
	}
	return r.commitWindowSlice("user_mic", "user", "내 발화 원본 (마이크 16 kHz)", windowID, text, wav, throughSamples)
}

// TrackShopWindowWAV는 전화 회선에서 누적된 매장 16 kHz 복원 WAV를 보관해 확정 구간 클립 저장에 쓴다.
func (r *SessionRecorder) TrackShopWindowWAV(windowID string, wav []byte) {
	if r == nil || windowID == "" || len(wav) <= 44 {
		return
	}
	r.mu.Lock()
	if !r.finalized {
		r.shopWindowWAV[windowID] = append([]byte(nil), wav...)
	}
	r.mu.Unlock()
}

func (r *SessionRecorder) ConsumeShopWindow(windowID string) {
	if r == nil || windowID == "" {
		return
	}
	r.mu.Lock()
	delete(r.shopWindowWAV, windowID)
	r.mu.Unlock()
}

// CommitShopAudioClip은 확정된 매장 발화 구간(throughSamples까지, 0 이하이면 현재 윈도우 전체)을 개별 WAV 파일로 저장한다.
func (r *SessionRecorder) CommitShopAudioClip(windowID, text string, throughSamples int) (AudioClip, bool) {
	if r == nil || windowID == "" {
		return AudioClip{}, false
	}
	r.mu.Lock()
	wav, ok := r.shopWindowWAV[windowID]
	r.mu.Unlock()
	if !ok || len(wav) <= 44 {
		return AudioClip{}, false
	}
	return r.commitWindowSlice("shop_phone_in", "shop", "매장 수신 일본어 구간 (8 kHz → 16 kHz)", windowID, text, wav, throughSamples)
}

func (r *SessionRecorder) commitWindowSlice(kind, track, label, windowID, text string, wav []byte, throughSamples int) (AudioClip, bool) {
	totalSamples := (len(wav) - 44) / 2
	n := totalSamples
	if throughSamples > 0 && throughSamples < n {
		n = throughSamples
	}
	if n <= 0 {
		return AudioClip{}, false
	}
	samples := make([]int16, n)
	for i := 0; i < n; i++ {
		samples[i] = int16(binary.LittleEndian.Uint16(wav[44+i*2:]))
	}
	clipWAV := encodePCM16WAV(samples, 16000)
	clip, err := r.SaveClip(kind, track, label, text, windowID, clipWAV)
	if err != nil {
		return AudioClip{}, false
	}
	return clip, true
}

func (r *SessionRecorder) AppendPhoneOutboundPCMU(pcmu []byte) {
	if r == nil || len(pcmu) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalized || len(r.phoneOutPCM) >= maxContinuousSamples {
		return
	}
	f := r.outUpsampler.Push(pcmu)
	appendFloatAsInt16(&r.phoneOutPCM, f, maxContinuousSamples)
}

func (r *SessionRecorder) AppendPhoneInboundPCMU(pcmu []byte) {
	if r == nil || len(pcmu) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalized || len(r.phoneInPCM) >= maxContinuousSamples {
		return
	}
	f := r.inUpsampler.Push(pcmu)
	appendFloatAsInt16(&r.phoneInPCM, f, maxContinuousSamples)
}

// SavePCMUClip은 8 kHz G.711 μ-law 바이트를 브라우저 <audio>에서 바로 재생할 수 있도록 16 kHz PCM16 WAV로 복원해 저장한다.
func (r *SessionRecorder) SavePCMUClip(kind, track, label, text, segmentID string, pcmu []byte) (AudioClip, error) {
	if r == nil {
		return AudioClip{}, errors.New("recorder is nil")
	}
	if len(pcmu) == 0 {
		return AudioClip{}, errors.New("empty pcmu")
	}
	var up pcm.PCMUUpsampler
	samples := up.Push(pcmu)
	wav := pcm.Encode(samples)
	return r.SaveClip(kind, track, label, text, segmentID, wav)
}

func (r *SessionRecorder) SaveClip(kind, track, label, text, segmentID string, wav []byte) (AudioClip, error) {
	if r == nil {
		return AudioClip{}, errors.New("recorder is nil")
	}
	if len(wav) <= 44 {
		return AudioClip{}, errors.New("invalid wav")
	}
	rate, durationMS := inspectWAVMeta(wav)

	r.mu.Lock()
	if r.finalized {
		r.mu.Unlock()
		return AudioClip{}, errors.New("recorder finalized")
	}
	r.clipSeq++
	safeSeg := sanitizeFilePart(segmentID)
	if safeSeg == "" {
		safeSeg = "clip"
	}
	filename := fmt.Sprintf("%03d_%s_%s.wav", r.clipSeq, sanitizeFilePart(kind), safeSeg)
	fullPath := filepath.Join(r.audio, filename)
	if err := writeFileAtomic(fullPath, wav, 0o644); err != nil {
		r.mu.Unlock()
		return AudioClip{}, err
	}
	clip := AudioClip{
		ID:         fmt.Sprintf("clip-%03d", r.clipSeq),
		Filename:   filename,
		Kind:       kind,
		Track:      track,
		Label:      label,
		Text:       text,
		SegmentID:  segmentID,
		SampleRate: rate,
		DurationMS: durationMS,
		Bytes:      len(wav),
		CreatedAt:  time.Now().Format(time.RFC3339Nano),
	}
	r.meta.AudioFiles = append(r.meta.AudioFiles, clip)
	r.meta.AudioCount = len(r.meta.AudioFiles)
	if segmentID != "" {
		key := track + ":" + segmentID
		r.audioBySeg[key] = appendUnique(r.audioBySeg[key], filename)
		if idx, ok := r.turnIndex[key]; ok {
			r.meta.Turns[idx].AudioFiles = appendUnique(r.meta.Turns[idx].AudioFiles, filename)
		}
	}
	r.writeMetaLocked()
	cb := r.onEvent
	r.mu.Unlock()

	if cb != nil {
		cb(interpreter.Event{"type": "audio.recorded", "clip": clip})
	}
	return clip, nil
}

// RecordTurnEvent는 대화 원어·번역·송출 상태를 세션 메타(turns)에 반영해 히스토리 탭에서도 메인 화면과 같은 대화 목록을 복원할 수 있게 한다.
func (r *SessionRecorder) RecordTurnEvent(ev interpreter.Event) {
	if r == nil {
		return
	}
	kind := asString(ev["type"])
	track := asString(ev["track"])
	if track != "user" && track != "shop" {
		return
	}
	segID := asString(ev["segment_id"])
	if segID == "" {
		segID = asString(ev["window_id"])
	}
	if segID == "" {
		return
	}

	r.mu.Lock()
	if r.finalized {
		r.mu.Unlock()
		return
	}
	key := track + ":" + segID
	idx, ok := r.turnIndex[key]
	if !ok {
		idx = len(r.meta.Turns)
		r.turnIndex[key] = idx
		r.meta.Turns = append(r.meta.Turns, ConversationTurn{
			Key:         key,
			Track:       track,
			SegmentID:   segID,
			Provisional: true,
			AudioFiles:  append([]string(nil), r.audioBySeg[key]...),
		})
	}
	turn := &r.meta.Turns[idx]
	dirty := false
	switch kind {
	case "transcript":
		if txt := asString(ev["text"]); txt != "" {
			turn.Original = txt
			turn.Status = "음성 인식 중 (잠정 원문)"
			dirty = true
		}
	case "source.commit":
		if txt := asString(ev["text"]); txt != "" {
			turn.Original = txt
		}
		turn.Status = "안정된 의미 구간 확정"
		dirty = true
	case "caption.update":
		turn.Translated = asString(ev["text"])
		prov, _ := ev["provisional"].(bool)
		turn.Provisional = prov
		if prov {
			turn.Status = "잠정 한국어 번역"
		} else {
			turn.Status = "확정 한국어 번역"
		}
		dirty = true
	case "caption.invalidate":
		turn.Provisional = true
		turn.Status = "원문 수정 · 재번역 중"
		dirty = true
	case "tts.request":
		if src := asString(ev["source_text"]); src != "" {
			turn.Original = src
		}
		if full := asString(ev["full_text"]); full != "" {
			turn.Translated = full
		} else {
			turn.Translated = asString(ev["text"])
		}
		finalChunk := true
		if fc, ok := ev["final_chunk"].(bool); ok {
			finalChunk = fc
		}
		turn.Provisional = !finalChunk
		if !finalChunk {
			turn.Status = "절 단위 조기 송출 중 (스트리밍)"
		} else {
			turn.Status = "8 kHz PCMU 합성·송출 대기"
		}
		dirty = true
	case "playback.started":
		if full := asString(ev["full_text"]); full != "" {
			turn.Translated = full
		}
		turn.Status = fmt.Sprintf("전화 회선 송출 중 (%dB PCMU)", asInt(ev["pcmu_bytes"]))
		dirty = true
	case "playback.completed":
		if fc, ok := ev["final_chunk"].(bool); ok && !fc {
			turn.Status = "앞 절 송출 완료 · 이어서 송출 중"
		} else {
			turn.Status = "매장 전달 완료 (mark 확인)"
		}
		dirty = true
	case "playback.cancelled":
		turn.Status = "송출 중단됨 (clear)"
		dirty = true
	}
	if warnings := extractEventWarnings(ev["warnings"]); len(warnings) > 0 {
		turn.Warnings = warnings
		dirty = true
	} else if kind == "caption.update" || kind == "tts.request" {
		if len(turn.Warnings) > 0 {
			turn.Warnings = nil
			dirty = true
		}
	}
	if dirty {
		turn.UpdatedAt = time.Now().Format(time.RFC3339Nano)
		r.meta.TurnCount = len(r.meta.Turns)
		r.writeMetaLocked()
	}
	r.mu.Unlock()
}

func extractEventWarnings(v any) []interpreter.Warning {
	if v == nil {
		return nil
	}
	if ws, ok := v.([]interpreter.Warning); ok {
		return append([]interpreter.Warning(nil), ws...)
	}
	return nil
}

// SetReservationSummary는 유휴 시점에 추출된 최신 예약 정보 메모를 세션 메타에 저장한다.
func (r *SessionRecorder) SetReservationSummary(summary ReservationSummary) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finalized {
		return
	}
	copied := summary
	r.meta.ReservationSummary = &copied
	r.writeMetaLocked()
}

func (r *SessionRecorder) Snapshot(stats BridgeStats) (SessionMeta, []CommLogEntry) {
	if r == nil {
		return SessionMeta{}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.meta
	m.Stats = stats
	m.Turns = append([]ConversationTurn(nil), r.meta.Turns...)
	m.AudioFiles = append([]AudioClip(nil), r.meta.AudioFiles...)
	logs := append([]CommLogEntry(nil), r.logs...)
	return m, logs
}

// Finalize는 연속 녹음 트랙(WAV)을 디스크에 저장하고 최종 meta.json을 기록한 뒤 로그 파일을 닫는다.
func (r *SessionRecorder) Finalize(status string, stats BridgeStats) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.finalized {
		r.mu.Unlock()
		return
	}
	r.finalized = true
	now := time.Now().Format(time.RFC3339Nano)
	if status != "" {
		r.meta.Status = status
	}
	r.meta.EndedAt = now
	r.meta.Stats = stats

	saveFull := func(filename, kind, track, label string, pcmSamples []int16) {
		if len(pcmSamples) == 0 {
			return
		}
		wav := encodePCM16WAV(pcmSamples, 16000)
		if err := writeFileAtomic(filepath.Join(r.audio, filename), wav, 0o644); err != nil {
			return
		}
		rate, dur := inspectWAVMeta(wav)
		r.meta.AudioFiles = append(r.meta.AudioFiles, AudioClip{
			ID:         kind,
			Filename:   filename,
			Kind:       kind,
			Track:      track,
			Label:      label,
			SampleRate: rate,
			DurationMS: dur,
			Bytes:      len(wav),
			CreatedAt:  now,
		})
	}
	saveFull("session_user_mic.wav", "session_user_mic", "user", "전체 녹음 · 내 한국어 마이크 (16 kHz)", r.userMicPCM)
	saveFull("session_phone_outbound.wav", "session_phone_outbound", "user", "전체 녹음 · 매장으로 송출한 일본어 (8 kHz PCMU)", r.phoneOutPCM)
	saveFull("session_phone_inbound.wav", "session_phone_inbound", "shop", "전체 녹음 · 매장에서 수신한 일본어 (8 kHz PCMU)", r.phoneInPCM)

	r.meta.AudioCount = len(r.meta.AudioFiles)
	r.meta.TurnCount = len(r.meta.Turns)
	r.writeMetaLocked()

	if r.logFile != nil {
		_ = r.logFile.Close()
		r.logFile = nil
	}
	r.userMicPCM = nil
	r.phoneOutPCM = nil
	r.phoneInPCM = nil
	r.userWindowWAV = nil
	r.userWindowWritten = nil
	r.shopWindowWAV = nil
	r.mu.Unlock()
}

func (r *SessionRecorder) writeMetaLocked() {
	data, err := json.MarshalIndent(r.meta, "", "  ")
	if err != nil {
		return
	}
	_ = writeFileAtomic(filepath.Join(r.dir, "meta.json"), data, 0o644)
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// RecoverStaleSessions는 서버 비정상 종료로 in-progress 상태로 남은 세션 메타를
// interrupted로 정리한다. 이미 완료·중단된 세션은 건드리지 않아 여러 번 호출해도 같은 상태로 수렴한다.
func RecoverStaleSessions(logDir string) error {
	if logDir == "" {
		return nil
	}
	entries, err := os.ReadDir(logDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	now := time.Now().Format(time.RFC3339Nano)
	for _, entry := range entries {
		if !entry.IsDir() || !isSafeSessionID(entry.Name()) {
			continue
		}
		metaPath := filepath.Join(logDir, entry.Name(), "meta.json")
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		var meta SessionMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			continue
		}
		if meta.Status != "in-progress" {
			continue
		}
		meta.Status = "interrupted"
		if meta.EndedAt == "" {
			meta.EndedAt = now
		}
		data, err := json.MarshalIndent(meta, "", "  ")
		if err != nil {
			continue
		}
		_ = writeFileAtomic(metaPath, data, 0o644)
	}
	return nil
}

func ListSessionHistory(logDir string) ([]SessionMeta, error) {
	if logDir == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(logDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []SessionMeta{}, nil
		}
		return nil, err
	}
	list := make([]SessionMeta, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || !isSafeSessionID(entry.Name()) {
			continue
		}
		metaBytes, err := os.ReadFile(filepath.Join(logDir, entry.Name(), "meta.json"))
		if err != nil {
			continue
		}
		var meta SessionMeta
		if err := json.Unmarshal(metaBytes, &meta); err != nil {
			continue
		}
		// 목록 조회는 가볍게 유지하기 위해 본문 배열은 제외하고 건수만 보낸다.
		meta.TurnCount = len(meta.Turns)
		meta.AudioCount = len(meta.AudioFiles)
		meta.Turns = nil
		meta.AudioFiles = nil
		list = append(list, meta)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].StartedAt != list[j].StartedAt {
			return list[i].StartedAt > list[j].StartedAt
		}
		return list[i].ID > list[j].ID
	})
	return list, nil
}

func LoadSessionDetail(logDir, callID string) (SessionDetail, error) {
	if logDir == "" || !isSafeSessionID(callID) {
		return SessionDetail{}, os.ErrNotExist
	}
	dir := filepath.Join(logDir, callID)
	metaBytes, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return SessionDetail{}, err
	}
	var meta SessionMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return SessionDetail{}, err
	}
	meta.TurnCount = len(meta.Turns)
	meta.AudioCount = len(meta.AudioFiles)

	logs := []CommLogEntry{}
	if f, err := os.Open(filepath.Join(dir, "module-comm.jsonl")); err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var entry CommLogEntry
			if json.Unmarshal([]byte(line), &entry) == nil {
				logs = append(logs, entry)
			}
		}
	}
	return SessionDetail{Meta: meta, Logs: logs}, nil
}

// SessionLogPath는 callID의 경로 우회 여부를 검사한 뒤 module-comm.jsonl 경로를 돌려준다.
func SessionLogPath(logDir, callID string) (string, error) {
	if logDir == "" || !isSafeSessionID(callID) {
		return "", os.ErrNotExist
	}
	p := filepath.Join(logDir, callID, "module-comm.jsonl")
	if _, err := os.Stat(p); err != nil {
		return "", err
	}
	return p, nil
}

// SessionAudioPath는 callID와 filename의 경로 우회 여부를 검사한 뒤 WAV 경로를 돌려준다.
func SessionAudioPath(logDir, callID, filename string) (string, error) {
	if logDir == "" || !isSafeSessionID(callID) || !isSafeAudioFilename(filename) {
		return "", os.ErrNotExist
	}
	p := filepath.Join(logDir, callID, "audio", filename)
	if _, err := os.Stat(p); err != nil {
		return "", err
	}
	return p, nil
}

func isSafeSessionID(id string) bool {
	if id == "" || len(id) > 80 {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func isSafeAudioFilename(name string) bool {
	if name == "" || len(name) > 120 || !strings.HasSuffix(name, ".wav") || strings.Contains(name, "..") {
		return false
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func sanitizeFilePart(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), "_")
}

func encodePCM16WAV(samples []int16, sampleRate int) []byte {
	dataBytes := len(samples) * 2
	wav := make([]byte, 44+dataBytes)
	copy(wav, "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(36+dataBytes))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], uint32(sampleRate))
	binary.LittleEndian.PutUint32(wav[28:], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(wav[32:], 2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(dataBytes))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(wav[44+i*2:], uint16(s))
	}
	return wav
}

func inspectWAVMeta(wav []byte) (sampleRate int, durationMS int) {
	sampleRate = 16000
	if len(wav) < 44 || string(wav[:4]) != "RIFF" {
		return sampleRate, 0
	}
	dataSize := len(wav) - 44
	for offset := 12; offset+8 <= len(wav); {
		n := int(binary.LittleEndian.Uint32(wav[offset+4:]))
		start := offset + 8
		if n < 0 || n > len(wav)-start {
			break
		}
		switch string(wav[offset : offset+4]) {
		case "fmt ":
			if n >= 8 {
				if r := int(binary.LittleEndian.Uint32(wav[start+4:])); r > 0 {
					sampleRate = r
				}
			}
		case "data":
			dataSize = n
		}
		offset = start + n + n%2
	}
	if sampleRate > 0 && dataSize > 0 {
		samples := dataSize / 2
		durationMS = int(math.Round(float64(samples) * 1000.0 / float64(sampleRate)))
	}
	return sampleRate, durationMS
}

func appendFloatAsInt16(dst *[]int16, src []float32, limit int) {
	for _, v := range src {
		if len(*dst) >= limit {
			return
		}
		clamped := math.Max(-1, math.Min(1, float64(v)))
		sample := math.Round(clamped * 32768)
		sample = math.Min(32767, math.Max(-32768, sample))
		*dst = append(*dst, int16(sample))
	}
}

func appendUnique(list []string, item string) []string {
	for _, existing := range list {
		if existing == item {
			return list
		}
	}
	return append(list, item)
}

func int64Ptr(v int64) *int64 {
	return &v
}
