package voice

import (
	"math"
	"math/rand"
	"testing"
)

// aecPath models an acoustic path: each tap (delay samples, gain)
// contributes to the echo the mic hears.
type aecPath []struct {
	delay int
	gain  float64
}

var aecRoomPath = aecPath{{0, 0.9}, {250, -0.35}, {700, 0.2}} // direct + reverb

// aecFeed drives one second-ish chunk of the AEC: generates reference
// noise (speech-like band noise), builds the mic signal as the path echo
// plus an optional near-end signal, and returns the cleaned output with
// the absolute sample index it ends at.
func aecFeed(a *AEC, rng *rand.Rand, from, n int, path aecPath, absDelay int, near func(i int) float64, ref []float64, out *[]float64) {
	const chunk = FrameLen
	for off := 0; off < n; off += chunk {
		t0 := from + off
		t1 := t0 + chunk
		if t1 > from+n {
			t1 = from + n
		}
		r := make([]int16, t1-t0)
		for i := t0; i < t1; i++ {
			v := ref[i]
			r[i-t0] = int16(clamp16(v))
		}
		m := make([]int16, t1-t0)
		for i := t0; i < t1; i++ {
			var v float64
			for _, tap := range path {
				src := i - absDelay - tap.delay
				if src >= 0 {
					v += tap.gain * ref[src]
				}
			}
			if near != nil {
				v += near(i)
			}
			m[i-t0] = int16(clamp16(v))
		}
		got := a.Cancel(r, m)
		*out = append(*out, i2f(got)...)
	}
}

// aecBandNoise makes deterministic speech-like band noise (200–3400 Hz).
func aecBandNoise(rng *rand.Rand, n int) []float64 {
	raw := make([]float64, n)
	for i := range raw {
		raw[i] = rng.NormFloat64()
	}
	// crude band pass: difference of adjacent smoothed samples twice
	band := make([]float64, n)
	for i := 8; i < n; i++ {
		band[i] = 0
		for k, g := range []float64{1, -2.7, 3.1, -1.8, 0.6} {
			band[i] += g * raw[i-k]
		}
	}
	for i := range band {
		band[i] *= 2200
	}
	return band
}

func rms(v []float64) float64 {
	var s float64
	for _, x := range v {
		s += x * x
	}
	return math.Sqrt(s / float64(len(v)))
}

// The reported-world bug: at 187 ms real mic latency a 100 ms filter
// cannot cancel anything. The canceller must handle speaker echo past
// 187 ms: 200 ms of combined playback + acoustic latency here.
func TestAECResolvesSpeakerLatencyPast187ms(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	a := NewAEC()
	const n = 4 * SampleRate
	ref := aecBandNoise(rng, n+2048)
	var out []float64
	aecFeed(a, rng, 0, n, aecRoomPath, 3200 /*200 ms*/, nil, ref, &out)
	// echo-only ERLE over the final 0.5 s
	win := out[n-8000:]
	echoWin := make([]float64, 8000)
	for i := range echoWin {
		j := n - 8000 + i
		for _, tap := range aecRoomPath {
			if j-3200-tap.delay >= 0 {
				echoWin[i] += tap.gain * ref[j-3200-tap.delay]
			}
		}
	}
	erle := 20 * math.Log10(rms(echoWin)/rms(win))
	t.Logf("ERLE after 4 s at 200 ms delay: %.1f dB", erle)
	if erle < 20 {
		t.Fatalf("echo past 187 ms not cancelled: ERLE %.1f dB < 20", erle)
	}
}

// An echo that lands beyond the 512 ms filter tail can only be
// cancelled because the delay estimator re-aligns the filter: 562 ms of
// latency (a heavy player buffer plus a long acoustic path).
func TestAECFarEchoNeedsDelayEstimation(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	a := NewAEC()
	const n = 5 * SampleRate
	const lag = 9000 // 562.5 ms
	ref := aecBandNoise(rng, n+lag+2048)
	var out []float64
	aecFeed(a, rng, 0, n, aecRoomPath, lag, nil, ref, &out)
	win := out[n-8000:]
	echoWin := make([]float64, 8000)
	for i := range echoWin {
		j := n - 8000 + i
		for _, tap := range aecRoomPath {
			if j-lag-tap.delay >= 0 {
				echoWin[i] += tap.gain * ref[j-lag-tap.delay]
			}
		}
	}
	erle := 20 * math.Log10(rms(echoWin)/rms(win))
	t.Logf("ERLE after 5 s at 562 ms delay: %.1f dB", erle)
	if erle < 15 {
		t.Fatalf("far echo (needs delay estimation) not cancelled: ERLE %.1f dB < 15", erle)
	}
}

// Double talk: once the path is learned, the user speaks while the
// agent talks. The near-end speech must survive and the echo must stay
// cancelled — the freeze keeps the near-end out of the filter, and the
// postfilter is off during double talk.
func TestAECPreservesDoubleTalkSpeech(t *testing.T) {
	rng := rand.New(rand.NewSource(9))
	a := NewAEC()
	const n = 4 * SampleRate
	ref := aecBandNoise(rng, n+2048)
	near := aecBandNoise(rand.New(rand.NewSource(10)), n)
	// scale the near-end to a natural loudness relative to the echo
	for i := range near {
		near[i] *= 0.8
	}
	nearFn := func(i int) float64 { return near[i] }
	var out []float64
	aecFeed(a, rng, 0, 3*SampleRate, aecRoomPath, 3000, nil, ref, &out)
	aecFeed(a, rng, 3*SampleRate, SampleRate, aecRoomPath, 3000, nearFn, ref, &out)
	// analysis window: the final 0.7 s of the double-talk phase
	w := out[n-11200:]
	echo := make([]float64, SampleRate)
	for i := range echo {
		j := n - SampleRate + i
		for _, tap := range aecRoomPath {
			if j-3000-tap.delay >= 0 {
				echo[i] += tap.gain * ref[j-3000-tap.delay]
			}
		}
	}
	ne := make([]float64, 11200)
	copy(ne, near[n-11200:])
	// the AEC's block buffering skews the output by up to one block
	// boundary (≤ 64 samples): align the near-end to the output first
	shift := bestShift(w, ne, 1024)
	lo := shift
	if lo < 0 {
		lo = 0
	}
	neAl := shifted(ne, shift, len(w))
	// 1. the echo is still suppressed: the residue beyond the aligned
	// near-end must be well below the echo level (overlap region only)
	leak := rms(sub(w[lo:], neAl[lo:]))
	if leak > 0.3*rms(echo) {
		t.Fatalf("echo leaked through during double talk: leak RMS %.0f vs echo %.0f (shift %d)", leak, rms(echo), shift)
	}
	// 2. the near-end speech survives: the output must track it
	corr := corrCoef(w[lo:], neAl[lo:])
	if corr < 0.8 {
		t.Fatalf("near-end speech damaged during double talk: corr=%.3f outRMS=%.0f nearRMS=%.0f", corr, rms(w), rms(neAl))
	}
}

// Headphones: the mic hears no trace of the reference. The canceller
// must pass the mic through untouched instead of subtracting a phantom.
func TestAECHeadphonePassthrough(t *testing.T) {
	rng := rand.New(rand.NewSource(13))
	a := NewAEC()
	const n = 2 * SampleRate
	ref := aecBandNoise(rng, n+2048)
	near := aecBandNoise(rand.New(rand.NewSource(14)), n)
	nearFn := func(i int) float64 { return near[i] * 0.5 }
	var out []float64
	aecFeed(a, rng, 0, n, nil, 0, nearFn, ref, &out)
	// after the first second the canceller must pass the mic through
	// untouched (no phantom subtraction, no postfilter damage): the
	// output tracks the near-end at the block-buffering skew, with the
	// same energy
	w := out[SampleRate:]
	ne := near[SampleRate:]
	shift := bestShift(w, scaled(ne, 0.5), 1024)
	// the AEC's block buffering delays the stream by the pre-roll +
	// up to one block: compare the overlapping region only
	lo := shift
	if lo < 0 {
		lo = 0
	}
	worst, cnt := 0.0, 0
	for i := lo; i < len(w); i++ {
		j := i - shift
		if j >= len(ne) {
			break
		}
		if d := math.Abs(w[i] - ne[j]*0.5); d > worst {
			worst = d
		}
		cnt++
	}
	t.Logf("passthrough: max deviation %.1f over %d samples after %d-sample skew, near RMS %.0f, out RMS %.0f",
		worst, n, shift, rms(ne)*0.5, rms(w))
	if worst > 4 {
		t.Fatalf("headphone passthrough altered the mic signal (max dev %.1f)", worst)
	}
}

// The delay changes mid-run (user moved the mic, player re-buffered).
// The estimator must re-align and the filter re-converge.
func TestAECDelayChangeReconverges(t *testing.T) {
	rng := rand.New(rand.NewSource(21))
	a := NewAEC()
	const n = 7 * SampleRate
	ref := aecBandNoise(rng, n+8192)
	var out []float64
	aecFeed(a, rng, 0, 2*SampleRate, aecRoomPath, 1600, nil, ref, &out)
	aecFeed(a, rng, 2*SampleRate, 5*SampleRate, aecRoomPath, 4000, nil, ref, &out)
	// measure over the final 0.5 s
	win := out[n-8000:]
	echoWin := make([]float64, 8000)
	for i := range echoWin {
		j := n - 8000 + i
		for _, tap := range aecRoomPath {
			if j-4000-tap.delay >= 0 {
				echoWin[i] += tap.gain * ref[j-4000-tap.delay]
			}
		}
	}
	erle := 20 * math.Log10(rms(echoWin)/rms(win))
	t.Logf("ERLE after delay change 100 ms → 250 ms: %.1f dB", erle)
	if erle < 15 {
		t.Fatalf("did not re-converge after a delay change: ERLE %.1f dB < 15", erle)
	}
}

func sub(a, b []float64) []float64 {
	out := make([]float64, len(a))
	for i := range a {
		out[i] = a[i] - b[i]
	}
	return out
}

func corrCoef(a, b []float64) float64 {
	var sab, saa, sbb float64
	for i := range a {
		sab += a[i] * b[i]
		saa += a[i] * a[i]
		sbb += b[i] * b[i]
	}
	return sab / math.Sqrt(saa*sbb)
}

// bestShift finds the lag in [−max, max] that maximizes the correlation
// of a against b (the AEC's block buffering can skew its output by up
// to one block boundary relative to the input frame).
func bestShift(a, b []float64, max int) int {
	best, bestC := 0, math.Inf(-1)
	for s := -max; s <= max; s++ {
		var sab float64
		for i := range a {
			j := i - s
			if j >= 0 && j < len(b) {
				sab += a[i] * b[j]
			}
		}
		if sab > bestC {
			bestC, best = sab, s
		}
	}
	return best
}

// shifted returns b shifted by s (positive s = later), padded with
// zeros, sized to n.
func shifted(b []float64, s, n int) []float64 {
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		j := i - s
		if j >= 0 && j < len(b) && i < n {
			out[i] = b[j]
		}
	}
	return out
}

func scaled(v []float64, k float64) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = x * k
	}
	return out
}
