package main

import (
	"encoding/binary"
	"math"
	"os"
	"strconv"
	"strings"
)

const (
	bassSampleRate = 48000.0

	// Default balanced preset for Yandex Station Mini 2 (~42 mm full-range driver).
	defaultBassBoostStrength = 1.0
	maxBassBoostStrength     = 1.5
)

// parseBassBoostStrength parses /data/audiosync/bass_boost content into a 0.0..1.5 strength factor.
// Supported values: "0"/"off"/"false", "low", "1"/"on"/"true"/"medium", "high", or a float 0.0..1.5.
func parseBassBoostStrength(raw string) (float64, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "default", "on", "true", "medium", "med":
		return defaultBassBoostStrength, true
	case "off", "false", "none":
		return 0.0, true
	case "low", "soft":
		return 0.55, true
	case "high", "strong":
		return 1.35, true
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	if v <= 0 {
		return 0.0, true
	}
	if v > maxBassBoostStrength {
		v = maxBassBoostStrength
	}
	return v, true
}

func readBassBoostStrength() float64 {
	data, err := os.ReadFile("/data/audiosync/bass_boost")
	if err != nil {
		return defaultBassBoostStrength // Default ON (balanced)
	}
	if v, ok := parseBassBoostStrength(string(data)); ok {
		return v
	}
	return defaultBassBoostStrength
}

// biquad is a Direct Form II Transposed 2nd-order IIR filter (minimum phase, zero added latency).
type biquad struct {
	b0, b1, b2 float64
	a1, a2     float64
	z1, z2     float64
}

func (f *biquad) reset() {
	f.z1 = 0
	f.z2 = 0
}

func (f *biquad) process(x float64) float64 {
	y := f.b0*x + f.z1
	f.z1 = f.b1*x - f.a1*y + f.z2
	f.z2 = f.b2*x - f.a2*y
	return y
}

func designButterworthHPF(fs, fc float64) biquad {
	w0 := 2.0 * math.Pi * fc / fs
	cosW0 := math.Cos(w0)
	alpha := math.Sin(w0) / math.Sqrt2
	a0 := 1.0 + alpha
	return biquad{
		b0: ((1.0 + cosW0) * 0.5) / a0,
		b1: -(1.0 + cosW0) / a0,
		b2: ((1.0 + cosW0) * 0.5) / a0,
		a1: (-2.0 * cosW0) / a0,
		a2: (1.0 - alpha) / a0,
	}
}

func designButterworthLPF(fs, fc float64) biquad {
	w0 := 2.0 * math.Pi * fc / fs
	cosW0 := math.Cos(w0)
	alpha := math.Sin(w0) / math.Sqrt2
	a0 := 1.0 + alpha
	return biquad{
		b0: ((1.0 - cosW0) * 0.5) / a0,
		b1: (1.0 - cosW0) / a0,
		b2: ((1.0 - cosW0) * 0.5) / a0,
		a1: (-2.0 * cosW0) / a0,
		a2: (1.0 - alpha) / a0,
	}
}

func designLowShelf(fs, fc, gainDB, q float64) biquad {
	if math.Abs(gainDB) < 1e-4 {
		return biquad{b0: 1.0}
	}
	A := math.Pow(10.0, gainDB/40.0)
	w0 := 2.0 * math.Pi * fc / fs
	cosW0 := math.Cos(w0)
	sinW0 := math.Sin(w0)
	alpha := sinW0 / (2.0 * q)
	twoSqrtAAlpha := 2.0 * math.Sqrt(A) * alpha

	a0 := (A + 1.0) + (A-1.0)*cosW0 + twoSqrtAAlpha
	return biquad{
		b0: (A * ((A + 1.0) - (A-1.0)*cosW0 + twoSqrtAAlpha)) / a0,
		b1: (2.0 * A * ((A - 1.0) - (A+1.0)*cosW0)) / a0,
		b2: (A * ((A + 1.0) - (A-1.0)*cosW0 - twoSqrtAAlpha)) / a0,
		a1: (-2.0 * ((A - 1.0) + (A+1.0)*cosW0)) / a0,
		a2: ((A + 1.0) + (A-1.0)*cosW0 - twoSqrtAAlpha) / a0,
	}
}

// softLimit applies a transparent soft-knee limiter above threshold (0.84 ≈ -1.5 dBFS),
// asymptotically approaching ceiling (0.985) so output never hard-clips int16.
func softLimit(x float64) float64 {
	const threshold = 0.84
	const headroom = 0.145 // 0.84 + 0.145 = 0.985 ceiling
	ax := math.Abs(x)
	if ax <= threshold {
		return x
	}
	over := (ax - threshold) / headroom
	limited := threshold + headroom*(over/(1.0+over))
	if x < 0 {
		return -limited
	}
	return limited
}

// BassEnhancer implements a lightweight, zero-added-latency psychoacoustic bass enhancer
// inspired by Bankstown / MaxxBass for small full-range speakers (Yandex Station Mini 2):
//  1. 48 Hz sub-sonic HPF protects the small driver from inaudible excursion/rattle.
//  2. Gentle 105 Hz low-shelf (+2.5 dB at strength=1.0) adds upper-bass warmth.
//  3. Mono 50–120 Hz bass extraction -> smooth 2nd & 3rd harmonic synthesis ->
//     95–260 Hz post-bandpass (strips DC offset & harsh upper overtones) -> blended back.
//  4. Transparent soft-knee limiter above -1.5 dBFS prevents digital clipping.
type BassEnhancer struct {
	// Main stereo path: sub-sonic protection + warm upper-bass shelf
	subHPF   [2]biquad
	lowShelf [2]biquad

	// Sidechain mono path: extract 50–120 Hz fundamental
	extHPF biquad
	extLPF biquad

	// Post-harmonic bandpass: 95–260 Hz (removes DC from even harmonics & highs >260 Hz)
	harmHPF biquad
	harmLPF biquad

	currentStrength float64
	initialized     bool
}

func NewBassEnhancer() *BassEnhancer {
	be := &BassEnhancer{}
	be.initFilters()
	return be
}

func (be *BassEnhancer) initFilters() {
	hpfSub := designButterworthHPF(bassSampleRate, 48.0)
	shelf := designLowShelf(bassSampleRate, 105.0, 2.5, 0.707)
	for ch := 0; ch < 2; ch++ {
		be.subHPF[ch] = hpfSub
		be.lowShelf[ch] = shelf
	}
	be.extHPF = designButterworthHPF(bassSampleRate, 50.0)
	be.extLPF = designButterworthLPF(bassSampleRate, 120.0)
	be.harmHPF = designButterworthHPF(bassSampleRate, 95.0)
	be.harmLPF = designButterworthLPF(bassSampleRate, 260.0)
}

// Reset clears filter delay lines (call on stream JOIN / restart).
func (be *BassEnhancer) Reset(strength float64) {
	if !be.initialized {
		be.initFilters()
	}
	for ch := 0; ch < 2; ch++ {
		be.subHPF[ch].reset()
		be.lowShelf[ch].reset()
	}
	be.extHPF.reset()
	be.extLPF.reset()
	be.harmHPF.reset()
	be.harmLPF.reset()
	be.currentStrength = clampBassStrength(strength)
	be.initialized = true
}

func clampBassStrength(s float64) float64 {
	if s <= 0 {
		return 0
	}
	if s > maxBassBoostStrength {
		return maxBassBoostStrength
	}
	return s
}

// ProcessPCM enhances stereo S16_LE 48 kHz PCM from src into dst with smooth click-free
// wet/dry ramping toward targetStrength (0.0 = bit-exact bypass, 1.0 = balanced default).
func (be *BassEnhancer) ProcessPCM(src, dst []byte, targetStrength float64) []byte {
	target := clampBassStrength(targetStrength)
	if !be.initialized {
		be.Reset(target)
	}
	if len(src) == 0 {
		return src
	}
	// Bit-exact bypass when completely off and already ramped down.
	if target == 0 && be.currentStrength == 0 {
		return src
	}
	if cap(dst) < len(src) {
		dst = make([]byte, len(src))
	}
	dst = dst[:len(src)]

	frames := len(src) / 4
	// ~20 ms smooth ramp for click-free live toggling between presets
	const maxStepPerFrame = 1.0 / (bassSampleRate * 0.020)
	// Harmonic blend gain at strength=1.0 (tuned for warm, non-boomy Mini 2 bass)
	const harmonicMix = 0.48
	const invScale = 1.0 / 32768.0

	s := be.currentStrength
	for i := 0; i < frames; i++ {
		diff := target - s
		if diff > maxStepPerFrame {
			s += maxStepPerFrame
		} else if diff < -maxStepPerFrame {
			s -= maxStepPerFrame
		} else {
			s = target
		}

		offL := i * 4
		offR := offL + 2
		inL := float64(int16(binary.LittleEndian.Uint16(src[offL:offL+2]))) * invScale
		inR := float64(int16(binary.LittleEndian.Uint16(src[offR:offR+2]))) * invScale

		// 1. Main path: sub-sonic HPF + warm 105 Hz low-shelf
		wetL := be.lowShelf[0].process(be.subHPF[0].process(inL))
		wetR := be.lowShelf[1].process(be.subHPF[1].process(inR))

		// 2. Sidechain mono fundamental (50–120 Hz)
		mono := 0.5 * (inL + inR)
		bass := be.extLPF.process(be.extHPF.process(mono))

		// 3. Smooth psychoacoustic harmonic synthesis (no cusp clicks at zero):
		//    - even (2nd harmonic, 100–240 Hz): x * tanh(3.5 * x)
		//    - odd  (3rd harmonic, 150–360 Hz): (3.5 * x) - tanh(3.5 * x) -> cancels fundamental
		u := 3.5 * bass
		th := math.Tanh(u)
		even := bass * th
		odd := u - th
		harmRaw := 0.72*even + 0.28*odd

		// 4. Band-pass harmonics (95–260 Hz) to strip DC offset and harsh upper harmonics
		harm := be.harmLPF.process(be.harmHPF.process(harmRaw)) * harmonicMix

		// 5. Blend dry + wet by strength s (supports 0.0..1.5 smoothly) and soft-limit
		outL := softLimit(inL + s*((wetL-inL)+harm))
		outR := softLimit(inR + s*((wetR-inR)+harm))

		qL := math.Round(outL * 32767.0)
		if qL > 32767.0 {
			qL = 32767.0
		} else if qL < -32768.0 {
			qL = -32768.0
		}
		qR := math.Round(outR * 32767.0)
		if qR > 32767.0 {
			qR = 32767.0
		} else if qR < -32768.0 {
			qR = -32768.0
		}

		binary.LittleEndian.PutUint16(dst[offL:offL+2], uint16(int16(qL)))
		binary.LittleEndian.PutUint16(dst[offR:offR+2], uint16(int16(qR)))
	}
	be.currentStrength = s
	return dst
}
