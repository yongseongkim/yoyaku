package pcm

import (
	"math"
	"math/rand/v2"
)

const (
	mulawBias = 0x84
	mulawClip = 32635
)

// TelephonyOptions는 테스트용 전화망 음질 열화 조건을 정의한다.
type TelephonyOptions struct {
	// NoiseSNRDB가 0보다 크면 유성 구간 평균 에너지 대비 해당 dB의 식당 배경 소음을 섞는다.
	NoiseSNRDB float64
	// Seed는 배경 소음 생성 시드다. 같은 입력과 시드는 같은 파형을 만든다.
	Seed int64
}

// EncodeMuLaw는 16비트 선형 PCM 샘플을 ITU-T G.711 μ-law(PCMU) 8비트 코드로 변환한다.
func EncodeMuLaw(sample int16) byte {
	sign := 0
	pcm := int(sample)
	if pcm < 0 {
		sign = 0x80
		pcm = -pcm
	}
	if pcm > mulawClip {
		pcm = mulawClip
	}
	pcm += mulawBias
	exponent := 7
	for expMask := 0x4000; (pcm&expMask) == 0 && exponent > 0; exponent-- {
		expMask >>= 1
	}
	mantissa := (pcm >> (exponent + 3)) & 0x0F
	return ^byte(sign | (exponent << 4) | mantissa)
}

// DecodeMuLaw는 ITU-T G.711 μ-law(PCMU) 8비트 코드를 16비트 선형 PCM 샘플로 복원한다.
func DecodeMuLaw(code byte) int16 {
	u := ^code
	sign := u & 0x80
	exponent := (u >> 4) & 0x07
	mantissa := u & 0x0F
	t := ((int(mantissa) << 3) + mulawBias) << exponent
	t -= mulawBias
	if sign != 0 {
		return int16(-t)
	}
	return int16(t)
}

type biquad struct {
	b0, b1, b2, a1, a2 float64
	x1, x2, y1, y2     float64
}

func butterworthLowPass(sampleRate, cutoff float64) biquad {
	w0 := 2 * math.Pi * cutoff / sampleRate
	cosW0, sinW0 := math.Cos(w0), math.Sin(w0)
	alpha := sinW0 / math.Sqrt2
	a0 := 1 + alpha
	return biquad{
		b0: ((1 - cosW0) / 2) / a0,
		b1: (1 - cosW0) / a0,
		b2: ((1 - cosW0) / 2) / a0,
		a1: (-2 * cosW0) / a0,
		a2: (1 - alpha) / a0,
	}
}

func butterworthHighPass(sampleRate, cutoff float64) biquad {
	w0 := 2 * math.Pi * cutoff / sampleRate
	cosW0, sinW0 := math.Cos(w0), math.Sin(w0)
	alpha := sinW0 / math.Sqrt2
	a0 := 1 + alpha
	return biquad{
		b0: ((1 + cosW0) / 2) / a0,
		b1: (-(1 + cosW0)) / a0,
		b2: ((1 + cosW0) / 2) / a0,
		a1: (-2 * cosW0) / a0,
		a2: (1 - alpha) / a0,
	}
}

func (f *biquad) process(x float64) float64 {
	y := f.b0*x + f.b1*f.x1 + f.b2*f.x2 - f.a1*f.y1 - f.a2*f.y2
	f.x2, f.x1 = f.x1, x
	f.y2, f.y1 = f.y1, y
	return y
}

func applyFilter(samples []float64, makeFilter func() biquad) []float64 {
	out := make([]float64, len(samples))
	f1 := makeFilter()
	f2 := makeFilter()
	for i, x := range samples {
		out[i] = f2.process(f1.process(x))
	}
	return out
}

// activeSpeechRMS는 무음 구간에 끌려 내려가지 않도록 유성 프레임의 평균 RMS를 계산한다.
func activeSpeechRMS(samples []float64, frameSize int) float64 {
	if len(samples) == 0 {
		return 0
	}
	var activeSum, totalSum float64
	activeFrames := 0
	for start := 0; start < len(samples); start += frameSize {
		end := start + frameSize
		if end > len(samples) {
			end = len(samples)
		}
		var e float64
		for _, v := range samples[start:end] {
			e += v * v
		}
		mean := e / float64(end-start)
		totalSum += e
		if math.Sqrt(mean) >= 0.015 {
			activeSum += mean
			activeFrames++
		}
	}
	if activeFrames > 0 {
		return math.Sqrt(activeSum / float64(activeFrames))
	}
	return math.Sqrt(totalSum / float64(len(samples)))
}

// restaurantNoise는 식당 실내 웅성거림과 주방 잡음에 가까운 중저역 대역 배경 소음을 결정적으로 생성한다.
func restaurantNoise(n int, sampleRate float64, seed int64) []float64 {
	if seed == 0 {
		seed = 1
	}
	rng := rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15))
	raw := make([]float64, n)
	var b0, b1, b2 float64
	for i := range raw {
		w := rng.NormFloat64()
		// 핑크 노이즈 근사로 고역 치찰음을 줄이고 실내 잔향 느낌을 만든다.
		b0 = 0.997*b0 + w*0.029
		b1 = 0.985*b1 + w*0.032
		b2 = 0.950*b2 + w*0.048
		// 느린 진폭 변조로 주변 대화 웅성거림의 기복을 흉내 낸다.
		t := float64(i) / sampleRate
		envelope := 0.75 + 0.15*math.Sin(2*math.Pi*0.65*t) + 0.10*math.Sin(2*math.Pi*1.7*t+1.1)
		raw[i] = (b0 + b1 + b2 + w*0.015) * envelope
	}
	hp := applyFilter(raw, func() biquad { return butterworthHighPass(sampleRate, 300) })
	bp := applyFilter(hp, func() biquad { return butterworthLowPass(sampleRate, 2600) })
	return bp
}

// DegradeTelephonySamples는 16 kHz 오디오에 PSTN 전화망 열화를 적용한다.
// 300~3,400 Hz 대역통과 → 8 kHz 다운샘플링 → 식당 배경 소음 혼합 → G.711 μ-law 왕복 → 16 kHz 복원 순으로 처리한다.
func DegradeTelephonySamples(samples16k []float32, opts TelephonyOptions) []float32 {
	if len(samples16k) == 0 {
		return nil
	}
	work := make([]float64, len(samples16k))
	for i, s := range samples16k {
		work[i] = float64(s)
	}
	// 1) 전화 대역(300~3,400 Hz) 대역통과 필터
	hp := applyFilter(work, func() biquad { return butterworthHighPass(16000, 300) })
	bp := applyFilter(hp, func() biquad { return butterworthLowPass(16000, 3400) })

	// 2) 16 kHz -> 8 kHz 다운샘플링
	n8 := (len(bp) + 1) / 2
	down := make([]float64, n8)
	for i := range down {
		down[i] = bp[i*2]
	}

	// 3) 선택적 식당 배경 소음 혼합 (수화기 마이크 단계에서 섞여 코덱을 통과하는 조건을 재현)
	if opts.NoiseSNRDB > 0 && !math.IsNaN(opts.NoiseSNRDB) && !math.IsInf(opts.NoiseSNRDB, 0) {
		speechRMS := activeSpeechRMS(down, 160) // 20 ms @ 8 kHz
		if speechRMS > 0 {
			noise := restaurantNoise(len(down), 8000, opts.Seed)
			var noiseEnergy float64
			for _, v := range noise {
				noiseEnergy += v * v
			}
			noiseRMS := math.Sqrt(noiseEnergy / float64(len(noise)))
			if noiseRMS > 0 {
				targetNoiseRMS := speechRMS / math.Pow(10, opts.NoiseSNRDB/20)
				scale := targetNoiseRMS / noiseRMS
				for i := range down {
					down[i] += noise[i] * scale
				}
			}
		}
	}

	// 4) G.711 μ-law (PCMU) 인코딩·디코딩 왕복
	decoded8 := make([]float64, len(down))
	for i, v := range down {
		clamped := math.Max(-1, math.Min(1, v))
		pcm16 := int16(math.Max(-32768, math.Min(32767, math.Round(clamped*32768))))
		restored := DecodeMuLaw(EncodeMuLaw(pcm16))
		decoded8[i] = float64(restored) / 32768
	}

	// 5) 8 kHz -> 16 kHz 업샘플링 및 재구성 저역통과 필터
	up := make([]float64, len(samples16k))
	for i := range up {
		pos := float64(i) * 0.5
		idx := int(pos)
		frac := pos - float64(idx)
		a := decoded8[idx]
		b := a
		if idx+1 < len(decoded8) {
			b = decoded8[idx+1]
		}
		up[i] = a*(1-frac) + b*frac
	}
	reconstructed := applyFilter(up, func() biquad { return butterworthLowPass(16000, 3400) })

	out := make([]float32, len(reconstructed))
	for i, v := range reconstructed {
		if v > 1 {
			v = 1
		} else if v < -1 {
			v = -1
		}
		out[i] = float32(v)
	}
	return out
}

// DegradeTelephony는 PCM16 모노 WAV에 전화망 음질 열화를 적용해 16 kHz 모노 PCM16 WAV로 돌려준다.
func DegradeTelephony(wav []byte, opts TelephonyOptions) ([]byte, error) {
	samples, err := Decode16k(wav, 120)
	if err != nil {
		return nil, err
	}
	return Encode(DegradeTelephonySamples(samples, opts)), nil
}
