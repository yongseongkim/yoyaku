package pcm

import (
	"encoding/binary"
	"math"
	"strconv"
	"testing"
)

func TestNormalizeCanonicalAndResample(t *testing.T) {
	for _, rate := range []int{16000, 22050, 48000} {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			samples := make([]float32, rate)
			for i := range samples {
				samples[i] = float32(math.Sin(float64(i)*2*math.Pi*440/float64(rate))) * .2
			}
			wav := Encode(samples)
			binary.LittleEndian.PutUint32(wav[24:], uint32(rate))
			binary.LittleEndian.PutUint32(wav[28:], uint32(rate*2))
			actual, e := Normalize(wav)
			if e != nil || len(actual) != 32044 {
				t.Fatal(len(actual), e)
			}
			if binary.LittleEndian.Uint32(actual[24:]) != 16000 {
				t.Fatal("Wrong normalized rate")
			}
		})
	}
}
func TestMalformedWAVDoesNotReachSampleConversion(t *testing.T) {
	for _, data := range [][]byte{nil, []byte("RIFF"), make([]byte, 44), Encode(make([]float32, 100))} {
		if _, e := Normalize(data); e == nil {
			t.Fatal("Malformed or undersized WAV accepted")
		}
	}
}

func TestMuLawRoundTripSilenceAndSignal(t *testing.T) {
	if code := EncodeMuLaw(0); code != 0xFF {
		t.Fatalf("silence code = 0x%02x, want 0xFF", code)
	}
	if s := DecodeMuLaw(0xFF); s != 0 {
		t.Fatalf("decoded silence = %d, want 0", s)
	}
	for _, want := range []int16{-32768, -16000, -2500, 2500, 16000, 32000} {
		got := DecodeMuLaw(EncodeMuLaw(want))
		diff := math.Abs(float64(got) - float64(want))
		if diff > math.Max(160, math.Abs(float64(want))*0.05) {
			t.Fatalf("mu-law drift for %d: got %d", want, got)
		}
	}
}

func sineSamples(freq float64, seconds float64) []float32 {
	n := int(16000 * seconds)
	s := make([]float32, n)
	for i := range s {
		s[i] = float32(math.Sin(2*math.Pi*freq*float64(i)/16000)) * 0.4
	}
	return s
}

func rms(samples []float32) float64 {
	var e float64
	for _, v := range samples {
		e += float64(v) * float64(v)
	}
	return math.Sqrt(e / float64(len(samples)))
}

func TestTelephonyBandpassAttenuatesOutOfBandAndPreservesVoiceBand(t *testing.T) {
	low := DegradeTelephonySamples(sineSamples(80, 1.0), TelephonyOptions{})
	mid := DegradeTelephonySamples(sineSamples(1000, 1.0), TelephonyOptions{})
	high := DegradeTelephonySamples(sineSamples(6000, 1.0), TelephonyOptions{})
	// 앞부분 과도 응답을 제외한 정상 구간에서 대역 감쇠를 비교한다.
	rLow, rMid, rHigh := rms(low[3200:]), rms(mid[3200:]), rms(high[3200:])
	if rMid < 0.2 {
		t.Fatalf("voice band (1 kHz) attenuated too much: %.4f", rMid)
	}
	if rLow > rMid*0.15 {
		t.Fatalf("80 Hz hum not attenuated enough: low=%.4f mid=%.4f", rLow, rMid)
	}
	if rHigh > rMid*0.15 {
		t.Fatalf("6 kHz tone not attenuated enough: high=%.4f mid=%.4f", rHigh, rMid)
	}
}

func TestTelephonyNoiseIsDeterministicAndCanonicalWAV(t *testing.T) {
	src := Encode(sineSamples(1000, 1.0))
	a, err := DegradeTelephony(src, TelephonyOptions{NoiseSNRDB: 12, Seed: 42})
	if err != nil {
		t.Fatal(err)
	}
	b, err := DegradeTelephony(src, TelephonyOptions{NoiseSNRDB: 12, Seed: 42})
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != len(src) || string(a) != string(b) {
		t.Fatal("degraded WAV not canonical or non-deterministic")
	}
	clean, err := DegradeTelephony(src, TelephonyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if string(clean) == string(a) {
		t.Fatal("noise option did not alter audio")
	}
}

func TestWAVToPCMU8kAndStreamingUpsampler(t *testing.T) {
	// 짧은 합성 응답(0.15초, 22,050 Hz)도 8 kHz PCMU로 변환되고 20 ms(160바이트) 배수로 정렬되어야 한다.
	rate := 22050
	n := rate * 15 / 100
	src := make([]float32, n)
	for i := range src {
		src[i] = float32(math.Sin(2*math.Pi*900*float64(i)/float64(rate))) * 0.35
	}
	wav := Encode(src)
	binary.LittleEndian.PutUint32(wav[24:], uint32(rate))
	binary.LittleEndian.PutUint32(wav[28:], uint32(rate*2))
	pcmu, err := WAVToPCMU8k(wav)
	if err != nil {
		t.Fatal(err)
	}
	if len(pcmu) == 0 || len(pcmu)%160 != 0 {
		t.Fatalf("unexpected PCMU length: %d", len(pcmu))
	}
	var up PCMUUpsampler
	var restored []float32
	for off := 0; off < len(pcmu); off += 160 {
		restored = append(restored, up.Push(pcmu[off:off+160])...)
	}
	if len(restored) != len(pcmu)*2 {
		t.Fatalf("upsampled length = %d, want %d", len(restored), len(pcmu)*2)
	}
	if r := rms(restored[400 : len(restored)-400]); r < 0.1 {
		t.Fatalf("restored 900 Hz signal too quiet: %.4f", r)
	}
}
