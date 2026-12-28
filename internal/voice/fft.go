// FFT helpers for the voice package: an iterative radix-2 transform and
// the real-input / inverse wrappers the echo canceller and the delay
// estimator use. Lengths must be powers of two.
package voice

import "math"

// fft computes the discrete Fourier transform of a power-of-two-length
// complex slice, in place (bit-reversal + butterflies).
func fft(v []complex128) {
	n := len(v)
	if n&(n-1) != 0 {
		panic("fft: length must be a power of two")
	}
	// bit-reversal permutation
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j |= bit
		if i < j {
			v[i], v[j] = v[j], v[i]
		}
	}
	// butterflies
	for length := 2; length <= n; length <<= 1 {
		ang := -2 * math.Pi / float64(length)
		step := complex(math.Cos(ang), math.Sin(ang))
		for start := 0; start < n; start += length {
			w := complex(1, 0)
			for k := 0; k < length/2; k++ {
				a := v[start+k]
				b := v[start+k+length/2] * w
				v[start+k] = a + b
				v[start+k+length/2] = a - b
				w *= step
			}
		}
	}
}

// ifft computes the inverse transform in place.
func ifft(v []complex128) {
	n := float64(len(v))
	for i := range v {
		v[i] = complex(real(v[i]), -imag(v[i]))
	}
	fft(v)
	inv := complex(1/n, 0)
	for i := range v {
		v[i] *= inv
		v[i] = complex(real(v[i]), -imag(v[i]))
	}
}

// fftReal returns the DFT of the real samples in x (length unchanged, so
// callers zero-pad to the transform size themselves).
func fftReal(x []float64) []complex128 {
	v := make([]complex128, len(x))
	for i, s := range x {
		v[i] = complex(s, 0)
	}
	fft(v)
	return v
}
