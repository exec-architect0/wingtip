// Acoustic echo cancellation for wingtip: a partitioned-block
// frequency-domain NLMS (MDF) that cancels speaker echo from the mic
// stream using the TTS engine's own output as the reference — in
// process, no virtual PipeWire/PulseAudio devices, no system audio
// changes.
//
// The design targets real desktop conditions:
//
//   - Large and variable latency: Linux players buffer 100–300 ms and
//     mic pipelines add more, so the echo of a reference sample can
//     arrive hundreds of milliseconds late — far past what a short
//     time-domain NLMS could span. FFT cross-correlation estimates the
//     reference→mic lag over 0..600 ms of combined playback buffering
//     and acoustic latency, continuously; the adaptive filter then
//     spans Order taps (512 ms by default) of echo path after the
//     aligned point, covering the room reverb tail. Re-alignment is
//     automatic when the delay drifts (mic moved, playback device or
//     DSP latency changed).
//   - Speakers vs. headphones: a normalized-correlation detector
//     watches how much of the reference the mic actually hears. With
//     no measurable coupling (headphones) the canceller passes the
//     mic through untouched instead of subtracting a phantom echo.
//   - Linux DSP stacks (EQ, exciters, virtual surround): EQ and
//     surround are linear and modeled directly by the adaptive filter;
//     exciter harmonics are not, so a per-bin coherence postfilter
//     mops up the correlated residue a linear filter cannot subtract.
//   - Double talk: when near-end speech mixes with the echo, the
//     normalized correlation drops and adaptation freezes — the
//     near-end voice is never learned as echo, and the postfilter is
//     bypassed so it cannot touch the near-end spectrum either.
//   - Moving mic, changing gain, changing room: NLMS keeps tracking
//     for as long as the far end is alone, and the learned path gain
//     feeds the headphone detector.
package voice

import (
	"math"
	"sync"
)

// Block geometry: 32 ms adaptation blocks, an overlap-save FFT of two
// blocks, and the delay search window. The window covers player
// buffering + acoustic latency: the player's stdin pipe is CAPPED at
// 16 KiB (~370 ms, see Speak) precisely so a fast machine's synthesis
// cannot run 1.5 s ahead of the speaker — an uncapped 64 KiB pipe once
// pushed the true echo lag past this window and cancellation silently
// never engaged (the mic heard wingtip's own TTS and barge-in
// interrupted the agent).
const (
	aecBlock  = 512
	aecFFTLen = 2 * aecBlock
	aecMaxLag = 9600 // 600 ms @ 16 kHz: player buffer (capped) + acoustic
	aecMicWin = 2048
	aecHist   = 21120 // aecMaxLag + aecMicWin + filter (8192) + slack

	aecEstBlocks = 10 // delay re-estimation cadence (≈320 ms)
	aecRealign   = 96 // re-align (and reset the filter) only beyond ±6 ms

	aecDTD    = 0.3  // normalized correlation below this = double talk
	aecUncoup = 0.05 // …below this with a quiet mic = no coupling at all
	aecPost   = 0.6  // …above this the far end clearly owns the mic: postfilter on
)

// AEC removes the TTS signal from the mic. The reference ring is fed by
// AddRef (TTS output, resampled onto the 16 kHz mic clock) or the
// immediate ref argument of Cancel (aligned streams). Cancel buffers
// mic frames internally and returns exactly as many cleaned samples as
// it was given; the block buffering only skews consecutive frames by
// less than one block (<2 ms).
type AEC struct {
	// Order is the adaptive filter length in taps after the aligned
	// reference point (10 ms per 160; 8192 = 512 ms by default).
	Order int
	// Mu is the NLMS step size (0 < Mu ≤ 2; 0.5 is a safe default).
	Mu float64

	mu sync.Mutex
	rs Resampler

	// reference ring: ref[i] is absolute ref-clock sample refStart+i
	ref      []float64
	refStart int

	// mic stream state
	preRoll int
	inQ     []float64
	outQ    []float64
	micPos  int // absolute index one past the newest processed mic sample

	lag    int  // estimated reference→mic lag in samples (≥ 0)
	lagOK  bool // a confident correlation peak has been seen
	blockN int

	// partitioned frequency-domain filter
	k     int            // partitions = ceil(Order / block)
	w     [][]complex128 // w[k] = spectrum of partition k
	xhist [][]complex128 // newest first: ref window spectra ending k·B before the aligned point
	power []float64      // smoothed per-bin reference power, summed over partitions

	// per-block scratch (reused)
	sx    []float64    // FFT input window
	X0    []complex128 // newest ref window spectrum
	Y     []complex128 // echo estimate spectrum
	E     []complex128 // error spectrum [0(B), e(B)]
	xa    []float64    // aligned ref block (detector)
	eb    []float64    // error block
	ePrev []float64    // previous block's error (for the MDF error spectrum)
	tmp   []complex128 // constraint + synthesis scratch

	// double-talk / bypass state
	cohEst  float64 // smoothed normalized correlation mic↔ref
	cohErr  float64 // smoothed error↔reference coherence (adaptation gate)
	gSq     float64 // learned path gain² (mic power / ref power)
	bypassN int
	bypass  bool

	// coherence postfilter state (per-bin smoothed spectra)
	cEX []complex128
	cEE []float64
	cXX []float64

	// delay-estimation scratch
	micRing []float64
	fftA    []complex128
	fftB    []complex128
}

// NewAEC builds the canceller: 8192 taps = 512 ms of echo path past
// the delay-estimated alignment point, which itself covers another
// 600 ms of combined playback and acoustic latency.
func NewAEC() *AEC {
	a := &AEC{Order: 8192, Mu: 0.5}
	a.init()
	return a
}

func (a *AEC) init() {
	if a.Order < aecBlock {
		a.Order = aecBlock
	}
	if a.Mu <= 0 {
		a.Mu = 0.5
	}
	if a.Mu > 2 {
		a.Mu = 2
	}
	a.k = (a.Order + aecBlock - 1) / aecBlock
	a.gSq = 1
	a.w = make([][]complex128, a.k)
	for i := range a.w {
		a.w[i] = make([]complex128, aecFFTLen)
	}
	a.power = make([]float64, aecFFTLen)
	a.sx = make([]float64, aecFFTLen)
	a.X0 = make([]complex128, aecFFTLen)
	a.Y = make([]complex128, aecFFTLen)
	a.E = make([]complex128, aecFFTLen)
	a.xa = make([]float64, aecBlock)
	a.eb = make([]float64, aecBlock)
	a.ePrev = make([]float64, aecBlock)
	a.tmp = make([]complex128, aecFFTLen)
	a.cEX = make([]complex128, aecFFTLen)
	a.cEE = make([]float64, aecFFTLen)
	a.cXX = make([]float64, aecFFTLen)

	// pre-roll: the mic stream arrives in FrameLen frames but the
	// filter runs on aecBlock blocks, and 512 does not divide 480.
	// Starting the pipeline with one block of silence (plus the
	// alignment remainder) keeps the output queue from ever running
	// short, so the cleaned stream is exactly the input stream delayed
	// by a constant ~34 ms — never duplicated, never gapped. The same
	// silence is pre-rolled into the reference so both clocks stay on
	// the same timeline and the delay estimator's history guard can
	// fire from the first seconds.
	a.preRoll = aecBlock + (aecBlock-FrameLen%aecBlock)%aecBlock
	a.inQ = make([]float64, a.preRoll)
	a.pushRef(make([]float64, a.preRoll))
}

// AddRef feeds TTS output at rate Hz into the reference ring. Safe for
// concurrent use with Cancel (the mic loop and the TTS tap run on
// different goroutines).
func (a *AEC) AddRef(pcm []int16, rate int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rs.From != rate || a.rs.To != SampleRate {
		a.rs = Resampler{From: rate, To: SampleRate}
	}
	x := i2f(a.rs.Process(pcm))
	// Rebase onto the MIC clock: the ref ring once ran on its own
	// clock whose index 0 was the first synthesized sample — seconds
	// after mic index 0 — so the true echo lag grew past the 600 ms
	// search window and cancellation silently never engaged (the mic
	// heard wingtip's own TTS and barge-in interrupted the agent).
	// TTS synthesized "now" is heard by the mic after the player buffer
	// + the acoustic path, both well inside the window, so aligning the
	// ring's logical end to the current mic position is correct; a long
	// pause (gap > the history) just rebases the base.
	end := a.refStart + len(a.ref)
	switch gap := a.micPos - end; {
	case gap > aecHist:
		a.ref = a.ref[:0]
		a.refStart = a.micPos
	case gap > 0:
		a.pushRef(make([]float64, gap))
	}
	a.pushRef(x)
}

// pushRef appends 16 kHz reference samples to the ring and trims it to
// the history the delay estimator and the filter need.
func (a *AEC) pushRef(x []float64) {
	a.ref = append(a.ref, x...)
	if n := len(a.ref); n > aecHist {
		cut := n - aecHist
		copy(a.ref, a.ref[cut:])
		a.ref = a.ref[:aecHist]
		a.refStart += cut
	}
}

// refAt returns the reference sample at absolute ref-clock index i, or
// 0 outside the retained history.
func (a *AEC) refAt(i int) float64 {
	if i < a.refStart || i >= a.refStart+len(a.ref) || i < 0 {
		return 0
	}
	return a.ref[i-a.refStart]
}

// Cancel removes the reference (TTS) signal from the mic frame and
// adapts the filter. A non-nil ref appends it to the ring first
// (aligned streams); nil uses what AddRef has fed so far. Returns the
// cleaned frame, the same length as the input.
func (a *AEC) Cancel(ref, mic []int16) []int16 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Order <= 0 {
		return mic
	}
	if ref != nil {
		a.pushRef(i2f(ref))
	}
	a.inQ = append(a.inQ, i2f(mic)...)
	for len(a.inQ) >= aecBlock {
		a.outQ = append(a.outQ, a.processBlock()...)
	}
	n := len(mic)
	if len(a.outQ) < n {
		n = len(a.outQ)
	}
	out := make([]int16, len(mic))
	for i := 0; i < n; i++ {
		out[i] = int16(clamp16(a.outQ[i]))
	}
	for i := n; i < len(mic); i++ {
		out[i] = mic[i] // startup: the first partial block passes through
	}
	rest := make([]float64, len(a.outQ)-n)
	copy(rest, a.outQ[n:])
	a.outQ = rest
	return out
}

// processBlock runs one 32 ms block of the MDF pipeline and returns B
// cleaned samples. Caller holds the lock and guarantees len(inQ) ≥ B.
func (a *AEC) processBlock() []float64 {
	B := aecBlock
	N := aecFFTLen
	d := a.inQ[:B]
	a.inQ = a.inQ[B:]

	// mic history for the delay estimator
	a.micRing = append(a.micRing, d...)
	if len(a.micRing) > aecMicWin {
		cut := len(a.micRing) - aecMicWin
		copy(a.micRing, a.micRing[cut:])
		a.micRing = a.micRing[:aecMicWin]
	}
	a.micPos += B
	a.blockN++

	// newest aligned reference window spectrum
	ae := a.micPos - 1 - a.lag // aligned ref index of the newest mic sample
	for i := 0; i < N; i++ {
		a.sx[i] = a.refAt(ae - N + 1 + i)
	}
	copy(a.X0, fftReal(a.sx))
	xnew := make([]complex128, aecFFTLen)
	copy(xnew, a.X0)
	a.xhist = append([][]complex128{xnew}, a.xhist...)
	if len(a.xhist) > a.k {
		a.xhist = a.xhist[:a.k]
	}

	// aligned reference block and detector energies
	var refSq, micSq, dot float64
	for i := 0; i < B; i++ {
		a.xa[i] = a.refAt(ae - B + 1 + i)
		refSq += a.xa[i] * a.xa[i]
		micSq += d[i] * d[i]
		dot += d[i] * a.xa[i]
	}
	refPow := refSq / float64(B)
	micPow := micSq / float64(B)
	ncf := 0.0
	if denom := math.Sqrt(refSq * micSq); denom > 1e-6 {
		ncf = dot / denom
	}

	// smoothed normalized correlation: fast attack (a single noise
	// correlation spike must not open the adaptation gate — a real
	// far-end-only block repeats, so one blended step is enough),
	// slow release (a brief near-end burst must not chatter the state)
	if ncf > a.cohEst {
		a.cohEst = 0.5*ncf + 0.5*a.cohEst
	} else {
		a.cohEst = 0.85*a.cohEst + 0.15*ncf
	}

	// passthrough when no echo can exist (silent reference) or none is
	// audible (headphones: no coupling, mic quiet vs. the learned echo)
	refSilent := refPow < 1e-4 // RMS < 0.01
	if !refSilent {
		if a.cohEst < aecUncoup && micPow < 0.25*a.gSq*refPow {
			a.bypassN++
		} else {
			a.bypassN = 0
		}
		if a.bypassN >= 8 {
			a.bypass = true
		}
		if a.bypass && a.cohEst > 0.15 {
			a.bypass = false // the speakers came back
			a.bypassN = 0
		}
	}

	out := d
	if !refSilent && !a.bypass {
		out = a.cancelBlock(d, refPow, micPow)
	}

	if a.blockN%aecEstBlocks == 0 {
		a.estimateDelay()
	}
	return out
}

// cancelBlock runs the overlap-save filter for one block: echo
// estimate, error, and — when there is echo left to learn — the
// adaptive update plus the coherence postfilter. The adaptation gate is
// the coherence between the error and the reference: while the filter
// explains the mic, the error decouples from the reference and the
// adaptation freezes — a near-end voice at any volume can no longer
// unlearn the path. When the echo path changes, the residual error
// re-correlates and learning resumes. Returns the cleaned block.
func (a *AEC) cancelBlock(d []float64, refPow, micPow float64) []float64 {
	B := aecBlock
	N := aecFFTLen

	// y = last B of IFFT(Σ_k X_k ⊙ W_k)
	clearC(a.Y)
	for k := 0; k < a.k && k < len(a.xhist); k++ {
		xk := a.xhist[k]
		for b := 0; b < N; b++ {
			a.Y[b] += xk[b] * a.w[k][b]
		}
	}
	ifft(a.Y)

	var yPow float64
	for i := 0; i < B; i++ {
		y := real(a.Y[N-B+i])
		yPow += y * y
		a.eb[i] = d[i] - y
	}
	yPow /= float64(B)

	// error spectrum [ePrev(B), e(B)] — the standard MDF form: the
	// first half carries the previous block's error so the gradient
	// aliases correctly under the constraint. FFT in place: the
	// update, the power normalization, the gate and the postfilter
	// all work in the frequency domain
	for i := 0; i < B; i++ {
		a.E[i] = complex(a.ePrev[i], 0)
		a.E[B+i] = complex(a.eb[i], 0)
	}
	fft(a.E)
	copy(a.ePrev, a.eb)

	// track the per-bin coherence between the error and the newest
	// reference window, unconditionally (frozen blocks included): it
	// is the adaptation gate and the postfilter's input
	const lam = 0.9
	for b := 0; b < N; b++ {
		a.cEX[b] = complex(lam*real(a.cEX[b]), lam*imag(a.cEX[b])) + (1-lam)*a.E[b]*conjc(a.xhist[0][b])
		a.cEE[b] = lam*a.cEE[b] + (1-lam)*abs2c(a.E[b])
		a.cXX[b] = lam*a.cXX[b] + (1-lam)*abs2c(a.xhist[0][b])
	}

	// aggregate error↔reference coherence (≤ 1 by Cauchy–Schwarz per
	// bin): high while uncancelled echo dominates the error, low once
	// the filter explains the mic or the near end covers it
	var num, den float64
	for b := 0; b < N; b++ {
		num += abs2c(a.cEX[b])
		den += a.cEE[b] * a.cXX[b]
	}
	agg := 0.0
	if den > 1e-12 {
		agg = num / den
	}
	if agg > a.cohErr {
		a.cohErr = 0.5*agg + 0.5*a.cohErr
	} else {
		a.cohErr = 0.9*a.cohErr + 0.1*agg
	}

	farEndAlone := a.cohEst >= aecDTD
	if !farEndAlone {
		return a.eb // double talk: frozen filter, raw error, no postfilter
	}

	// track the path gain from whichever of mic/estimate still carries
	// the echo level (the mic before convergence, the estimate after)
	if p := math.Max(yPow, micPow) / math.Max(refPow, 1e-9); p < 16 {
		a.gSq = 0.9*a.gSq + 0.1*p
	}

	// variable step, the product of two throttles:
	//   - mic↔reference correlation (cohEst): how far-end-alone the mic
	//     is — a near-end voice mixing in slows the learning;
	//   - error↔reference coherence (cohErr): whether there is echo
	//     left to learn at all — once the filter explains the mic the
	//     adaptation freezes (and cannot chase near-end noise).
	vssEst := (a.cohEst - aecDTD) / (0.9 - aecDTD)
	if vssEst < 0 {
		vssEst = 0
	}
	if vssEst > 1 {
		vssEst = 1
	}
	vssErr := (a.cohErr - 0.05) / (0.2 - 0.05)
	if vssErr < 0 {
		vssErr = 0
	}
	if vssErr > 1 {
		vssErr = 1
	}
	mu := a.Mu * vssEst * vssErr
	if mu > 1e-6 {
		// smoothed per-bin input power, summed over partitions, with a
		// leakage mask: a bin the reference barely excites
		// (rectangular-window leakage from a strong neighbour) must not
		// be adapted — the error there is near-end speech, and the huge
		// per-bin gain would amplify the leakage until it cancels the
		// near end
		var ptotal float64
		for b := 0; b < N; b++ {
			p := 0.0
			for k := 0; k < a.k && k < len(a.xhist); k++ {
				xk := a.xhist[k][b]
				p += real(xk)*real(xk) + imag(xk)*imag(xk)
			}
			ptotal += p
			a.power[b] = 0.7*a.power[b] + 0.3*p
		}
		reg := 1e-6 * ptotal / float64(N)
		for k := 0; k < a.k && k < len(a.xhist); k++ {
			xk := a.xhist[k]
			for b := 0; b < N; b++ {
				// tiny leak: bounds the filter's random walk
				a.w[k][b] *= 0.9999
				if a.power[b] < reg {
					continue // leakage bin: nothing to learn
				}
				a.w[k][b] += complex(mu/(a.power[b]+reg), 0) * a.E[b] * conjc(xk[b])
			}
			// gradient constraint: with the reference window ending at
			// the newest sample, the partition's taps live in the FIRST
			// B time-domain samples; the last B must stay zero
			copy(a.tmp, a.w[k])
			ifft(a.tmp)
			clearC(a.tmp[B:])
			fft(a.tmp)
			copy(a.w[k], a.tmp)
		}
	}

	if a.cohEst < aecPost {
		return a.eb
	}
	// coherence postfilter: suppress the residue that still correlates
	// with the reference (late reverb, exciter harmonics the linear
	// filter cannot model). Only when the far end clearly dominates the
	// mic (aecPost) — with headphones or a near-end voice at a similar
	// level it stays off so it can never touch the near-end spectrum.
	for b := 0; b < N; b++ {
		coh := abs2c(a.cEX[b]) / (a.cEE[b]*a.cXX[b] + 1e-12)
		gain := 1 - 1.5*coh
		if gain < 0.25 {
			gain = 0.25
		}
		if gain > 1 {
			gain = 1
		}
		a.E[b] *= complex(gain, 0)
	}
	copy(a.tmp, a.E)
	ifft(a.tmp)
	for i := 0; i < B; i++ {
		a.eb[i] = real(a.tmp[N-B+i])
	}
	return a.eb
}

// estimateDelay cross-correlates the recent mic window against the
// reference history over lags 0..aecMaxLag and re-aligns the filter
// when the peak moved decisively. Caller holds the lock.
func (a *AEC) estimateDelay() {
	const nc = 16384 // ≥ micWin + (maxLag + micWin) − 1: linear, no wrap
	W := aecMicWin
	hi := a.micPos
	lo := hi - aecMaxLag - W // oldest ref index needed
	if len(a.micRing) < W || lo < a.refStart || a.refStart+len(a.ref) < hi {
		return // not enough history on either side yet
	}

	A := a.fftA[:0]
	for i := 0; i < W; i++ {
		A = append(A, complex(a.micRing[i], 0))
	}
	for len(A) < nc {
		A = append(A, 0)
	}
	R := a.fftB[:0]
	for i := 0; i < aecMaxLag+W; i++ {
		R = append(R, complex(a.refAt(lo+i), 0))
	}
	for len(R) < nc {
		R = append(R, 0)
	}
	a.fftA, a.fftB = A, R
	fft(A)
	fft(R)
	for i := range A {
		A[i] = conjc(A[i]) * R[i]
	}
	ifft(A)

	var micSq float64
	for _, v := range a.micRing {
		micSq += v * v
	}
	// C[s] = Σ micW[n]·refW[n+s] with s = maxLag − lag; scan the
	// smallest lag first so periodic references tie-break toward the
	// head of the filter
	bestS, bestV := 0, 0.0
	for s := aecMaxLag; s >= 0; s-- {
		if v := real(A[s]); v > bestV {
			bestV, bestS = v, s
		}
	}
	lag := aecMaxLag - bestS
	var refSq float64
	for i := 0; i < W; i++ {
		v := a.refAt(hi - W + i - lag)
		refSq += v * v
	}
	if denom := math.Sqrt(micSq * refSq); denom > 1e-6 {
		if bestV/denom >= 0.2 {
			switch {
			case !a.lagOK:
				// First confident lock: whatever the filter learned so far
				// was learned against the lag-0 alignment, so its taps sit
				// at the wrong offsets for the locked lag. Clear only the
				// weights — keeping the adaptation state (power, cEX/cEE/cXX)
				// lets NLMS re-converge immediately instead of restarting
				// from a cold normalization.
				a.lag, a.lagOK = lag, true
				a.clearWeights()
			case lag-a.lag > aecRealign || a.lag-lag > aecRealign:
				a.lag = lag
				a.resetFilter() // the learned path belongs to the old alignment
			}
		}
	}
}

// resetFilter clears the adaptive path (used after a decisive delay
// re-alignment).
func (a *AEC) resetFilter() {
	a.clearWeights()
	clearF(a.power)
	clearC(a.cEX)
	clearF(a.cEE)
	clearF(a.cXX)
	a.xhist = nil
}

// clearWeights zeroes only the adaptive taps, keeping the adaptation
// state (power estimate, cross-correlation accumulators): re-convergence
// after a first-lag lock stays warm.
func (a *AEC) clearWeights() {
	for _, w := range a.w {
		clearC(w)
	}
}

func conjc(c complex128) complex128 { return complex(real(c), -imag(c)) }

func abs2c(c complex128) float64 { return real(c)*real(c) + imag(c)*imag(c) }

func clearC(v []complex128) {
	for i := range v {
		v[i] = 0
	}
}

func clearF(v []float64) {
	for i := range v {
		v[i] = 0
	}
}
