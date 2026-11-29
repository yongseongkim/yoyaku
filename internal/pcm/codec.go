package pcm

import (
	"encoding/binary"
	"errors"
	"math"
)

// PCMUUpsampler는 8 kHz G.711 μ-law(PCMU) 프레임 스트림을 16 kHz float32 오디오로 연속 복원한다.
// 20 ms(160바이트) 프레임 경계에서 마지막 샘플을 유지해 이음새 잡음을 줄인다.
type PCMUUpsampler struct {
	last    float32
	hasLast bool
}

// Reset은 업샘플러의 이전 프레임 상태를 초기화한다.
func (u *PCMUUpsampler) Reset() {
	u.last = 0
	u.hasLast = false
}

// Push는 8 kHz PCMU 바이트 조각을 16 kHz float32 샘플 슬라이스(입력 길이의 2배)로 변환한다.
func (u *PCMUUpsampler) Push(pcmu []byte) []float32 {
	if len(pcmu) == 0 {
		return nil
	}
	out := make([]float32, len(pcmu)*2)
	for i, code := range pcmu {
		curr := float32(DecodeMuLaw(code)) / 32768.0
		if !u.hasLast {
			out[i*2] = curr
			out[i*2+1] = curr
			u.hasLast = true
		} else {
			out[i*2] = (u.last + curr) * 0.5
			out[i*2+1] = curr
		}
		u.last = curr
	}
	return out
}

// Float16kToPCMU8k는 16 kHz float32 음성을 전화 대역(300~3,400 Hz)으로 제한한 뒤 8 kHz PCMU로 인코딩한다.
// 마지막 프레임은 20 ms(160바이트) 경계에 맞춰 μ-law 무음(0xFF)으로 패딩한다.
func Float16kToPCMU8k(samples16k []float32) []byte {
	if len(samples16k) == 0 {
		return nil
	}
	work := make([]float64, len(samples16k))
	for i, s := range samples16k {
		work[i] = float64(s)
	}
	hp := applyFilter(work, func() biquad { return butterworthHighPass(16000, 300) })
	bp := applyFilter(hp, func() biquad { return butterworthLowPass(16000, 3400) })
	n8 := (len(bp) + 1) / 2
	padded := ((n8 + 159) / 160) * 160
	out := make([]byte, padded)
	for i := 0; i < n8; i++ {
		clamped := math.Max(-1, math.Min(1, bp[i*2]))
		sample := int16(math.Max(-32768, math.Min(32767, math.Round(clamped*32768))))
		out[i] = EncodeMuLaw(sample)
	}
	for i := n8; i < padded; i++ {
		out[i] = 0xFF
	}
	return out
}

// WAVToPCMU8k는 PCM16 모노 WAV(짧은 합성 응답 포함, 최대 60초)를 8 kHz G.711 μ-law 바이트로 변환한다.
func WAVToPCMU8k(wav []byte) ([]byte, error) {
	samples16k, err := decodeFlexible16k(wav, 60)
	if err != nil {
		return nil, err
	}
	return Float16kToPCMU8k(samples16k), nil
}

// decodeFlexible16k는 짧은 TTS 응답(0.3초 미만)도 허용하는 PCM16 모노 WAV 16 kHz 디코더다.
func decodeFlexible16k(wav []byte, maxSeconds int) ([]float32, error) {
	bad := errors.New("Use a valid PCM16 mono WAV")
	if maxSeconds < 1 || maxSeconds > 120 {
		maxSeconds = 60
	}
	maxBytes := 44 + 96000*2*maxSeconds + 65536
	if len(wav) < 44 || len(wav) > maxBytes || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, bad
	}
	var samples []byte
	rate := 0
	for offset := 12; offset+8 <= len(wav); {
		n := int(binary.LittleEndian.Uint32(wav[offset+4:]))
		start := offset + 8
		if n < 0 || n > len(wav)-start {
			return nil, bad
		}
		switch string(wav[offset : offset+4]) {
		case "fmt ":
			if n < 16 || binary.LittleEndian.Uint16(wav[start:]) != 1 || binary.LittleEndian.Uint16(wav[start+2:]) != 1 || binary.LittleEndian.Uint16(wav[start+14:]) != 16 {
				return nil, bad
			}
			rate = int(binary.LittleEndian.Uint32(wav[start+4:]))
		case "data":
			samples = wav[start : start+n]
		}
		offset = start + n + n%2
	}
	if rate < 8000 || rate > 96000 || len(samples) < 2 || len(samples)%2 != 0 || len(samples)/2 > rate*maxSeconds {
		return nil, bad
	}
	count := len(samples) / 2 * 16000 / rate
	if count == 0 {
		count = 1
	}
	out := make([]float32, count)
	for i := range out {
		position := float64(i) * float64(rate) / 16000
		index := int(position)
		if index >= len(samples)/2 {
			index = len(samples)/2 - 1
		}
		fraction := position - float64(index)
		a := int16(binary.LittleEndian.Uint16(samples[index*2:]))
		next := index + 1
		if next >= len(samples)/2 {
			next = index
		}
		b := int16(binary.LittleEndian.Uint16(samples[next*2:]))
		out[i] = float32(float64(a)*(1-fraction)+float64(b)*fraction) / 32768
	}
	return out, nil
}
