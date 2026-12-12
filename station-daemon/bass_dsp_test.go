package main

import (
	"encoding/binary"
	"math"
	"testing"
)

func genStereoSine(freqHz, amp float64, frames int) []byte {
	buf := make([]byte, frames*4)
	for i := 0; i < frames; i++ {
		v := math.Sin(2.0 * math.Pi * freqHz * float64(i) / bassSampleRate)
		s := int16(math.Round(v * amp * 32767.0))
		binary.LittleEndian.PutUint16(buf[i*4:i*4+2], uint16(s))
		binary.LittleEndian.PutUint16(buf[i*4+2:i*4+4], uint16(s))
	}
	return buf
}

// dftMagnitude returns the normalized single-frequency amplitude of the left channel.
func dftMagnitude(pcm []byte, freqHz float64, skipFrames int) float64 {
	total := len(pcm) / 4
	n := total - skipFrames
	if n <= 0 {
		return 0
	}
	var re, im float64
	w := 2.0 * math.Pi * freqHz / bassSampleRate
	for i := 0; i < n; i++ {
		idx := (skipFrames + i) * 4
		x := float64(int16(binary.LittleEndian.Uint16(pcm[idx:idx+2]))) / 32768.0
		re += x * math.Cos(w*float64(i))
		im -= x * math.Sin(w*float64(i))
	}
	return 2.0 * math.Hypot(re, im) / float64(n)
}

func TestParseBassBoostStrength(t *testing.T) {
	cases := []struct {
		in   string
		want float64
		ok   bool
	}{
		{"off", 0.0, true},
		{"0", 0.0, true},
		{"low", 0.55, true},
		{"medium", 1.0, true},
		{"1", 1.0, true},
		{"high", 1.35, true},
		{"2.5", maxBassBoostStrength, true},
		{"0.8", 0.8, true},
		{"bogus", 0.0, false},
	}
	for _, tc := range cases {
		got, ok := parseBassBoostStrength(tc.in)
		if ok != tc.ok || math.Abs(got-tc.want) > 1e-6 {
			t.Fatalf("parseBassBoostStrength(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestBassEnhancerBypassIsBitExact(t *testing.T) {
	src := genStereoSine(75.0, 0.5, 480)
	be := NewBassEnhancer()
	be.Reset(0.0)
	out := be.ProcessPCM(src, nil, 0.0)
	if string(out) != string(src) {
		t.Fatal("expected bit-exact passthrough when strength=0")
	}
}

func TestBassEnhancerSynthesizesHarmonicsWithoutDC(t *testing.T) {
	// 1 second of 70 Hz stereo sine at 0.35 amplitude (~ -9 dBFS)
	src := genStereoSine(70.0, 0.35, 48000)
	be := NewBassEnhancer()
	be.Reset(1.0)
	out := be.ProcessPCM(src, nil, 1.0)

	// Skip first 12000 frames (250 ms) for filter steady state
	const skip = 12000
	h1 := dftMagnitude(out, 70.0, skip)
	h2 := dftMagnitude(out, 140.0, skip)
	h3 := dftMagnitude(out, 210.0, skip)

	// Measure DC offset on steady-state region
	var sum float64
	n := len(out)/4 - skip
	for i := 0; i < n; i++ {
		idx := (skip + i) * 4
		sum += float64(int16(binary.LittleEndian.Uint16(out[idx:idx+2]))) / 32768.0
	}
	dc := math.Abs(sum / float64(n))

	if h1 < 0.25 {
		t.Fatalf("70 Hz fundamental too attenuated: %.4f", h1)
	}
	if h2 < 0.03 {
		t.Fatalf("expected clear 2nd harmonic (140 Hz) synthesis, got %.4f", h2)
	}
	if h3 < 0.004 {
		t.Fatalf("expected 3rd harmonic (210 Hz) synthesis, got %.4f", h3)
	}
	if dc > 0.002 {
		t.Fatalf("DC offset too high after harmonic bandpass: %.5f", dc)
	}
}

func TestBassEnhancerPreservesMidrangeVocals(t *testing.T) {
	// 0.5 s of 1000 Hz vocal-band sine at 0.35 amplitude
	src := genStereoSine(1000.0, 0.35, 24000)
	be := NewBassEnhancer()
	be.Reset(1.0)
	out := be.ProcessPCM(src, nil, 1.0)

	const skip = 4800
	in1k := dftMagnitude(src, 1000.0, skip)
	out1k := dftMagnitude(out, 1000.0, skip)
	h2k := dftMagnitude(out, 2000.0, skip)
	h3k := dftMagnitude(out, 3000.0, skip)

	gainDB := 20.0 * math.Log10(out1k/in1k)
	if math.Abs(gainDB) > 0.35 {
		t.Fatalf("1 kHz midrange level shifted too much: %+.2f dB", gainDB)
	}
	if h2k/out1k > 0.002 || h3k/out1k > 0.002 {
		t.Fatalf("unexpected midrange distortion: h2=%.5f h3=%.5f", h2k/out1k, h3k/out1k)
	}
}

func TestBassEnhancerSoftLimiterPreventsClipping(t *testing.T) {
	// Hot full-scale 80 Hz sine at max boost (1.5)
	src := genStereoSine(80.0, 1.0, 9600)
	be := NewBassEnhancer()
	be.Reset(1.5)
	out := be.ProcessPCM(src, nil, 1.5)

	var maxAbs int
	var prev int
	var maxJump int
	for i := 0; i < len(out)/4; i++ {
		s := int(int16(binary.LittleEndian.Uint16(out[i*4 : i*4+2])))
		a := s
		if a < 0 {
			a = -a
		}
		if a > maxAbs {
			maxAbs = a
		}
		if i > 0 {
			j := s - prev
			if j < 0 {
				j = -j
			}
			if j > maxJump {
				maxJump = j
			}
		}
		prev = s
	}
	// Soft limiter ceiling is 0.985 * 32767 ≈ 32275 -> never hits hard ±32767 rail
	if maxAbs >= 32767 {
		t.Fatalf("expected soft limiter below hard rail, got peak=%d", maxAbs)
	}
	// Smooth 80 Hz waveform must not wrap around int16
	if maxJump > 5000 {
		t.Fatalf("detected discontinuity/wrap in limited bass signal: maxJump=%d", maxJump)
	}
}

func TestBassEnhancerHighVolumeProtectionPreventsOverdrive(t *testing.T) {
	// 1. At 50 Hz (deep sub-bass that rattles a 42 mm driver at 100% volume),
	//    100% volume must roll off bass boost and attenuate by >10 dB vs input.
	src50 := genStereoSine(50.0, 0.9, 48000)
	be := NewBassEnhancer()
	be.Reset(0.0)
	out100 := be.ProcessPCMForVolume(src50, nil, 1.0, 100)

	const skip = 12000
	in50 := dftMagnitude(src50, 50.0, skip)
	got50 := dftMagnitude(out100, 50.0, skip)
	attenDB := 20.0 * math.Log10(got50/in50)
	if attenDB > -10.0 {
		t.Fatalf("expected >10 dB sub-bass protection at 100%% volume, got %+.2f dB", attenDB)
	}
	// Harmonics must be rolled off at 100% volume
	h2 := dftMagnitude(out100, 100.0, skip)
	if h2 > 0.005 {
		t.Fatalf("expected bass harmonics rolled off at 100%% volume, got 100 Hz=%.5f", h2)
	}

	// 2. Full-scale 1 kHz midrange at 100% volume must stay cleanly below -2.4 dBFS (~0.76)
	//    without clipping or harmonic distortion.
	src1k := genStereoSine(1000.0, 1.0, 24000)
	be2 := NewBassEnhancer()
	be2.Reset(0.0)
	out1k := be2.ProcessPCMForVolume(src1k, nil, 1.0, 100)
	var peak int
	for i := 4800; i < len(out1k)/4; i++ {
		s := int(int16(binary.LittleEndian.Uint16(out1k[i*4 : i*4+2])))
		if s < 0 {
			s = -s
		}
		if s > peak {
			peak = s
		}
	}
	if peak > int(math.Ceil(0.76*32767.0)) {
		t.Fatalf("expected -2.5 dB headroom ceiling at 100%% volume, got peak=%d", peak)
	}
	out1kMag := dftMagnitude(out1k, 1000.0, 4800)
	h2k := dftMagnitude(out1k, 2000.0, 4800)
	if h2k/out1kMag > 0.002 {
		t.Fatalf("unexpected 1 kHz distortion at 100%% volume: %.5f", h2k/out1kMag)
	}
}

func BenchmarkBassEnhancer5msPacket(b *testing.B) {
	src := genStereoSine(75.0, 0.4, 240) // 5 ms @ 48 kHz stereo
	dst := make([]byte, len(src))
	be := NewBassEnhancer()
	be.Reset(1.0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst = be.ProcessPCM(src, dst, 1.0)
	}
}
