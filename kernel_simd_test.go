//go:build !cgo && goexperiment.simd && (amd64 || arm64)

package rapidyenc

import "testing"

// availableKernels is the kernels of kernels this CPU can run, prepared.
func availableKernels[F blockDecoder | blockEncoder](kernels []*kernel[F]) []*kernel[F] {
	var out []*kernel[F]
	for _, k := range kernels {
		if k.available() {
			out = append(out, k.prepare())
		}
	}
	return out
}

// eachKernel runs fn as a subtest for each of kernels this CPU can run,
// including the generic fallback.
func eachKernel[F blockDecoder | blockEncoder](t *testing.T, kernels []*kernel[F], fn func(t *testing.T, k *kernel[F])) {
	t.Helper()
	for _, k := range availableKernels(kernels) {
		t.Run(k.name, func(t *testing.T) { fn(t, k) })
	}
}

// eachSIMDKernel runs fn as a subtest for each SIMD kernel of kernels this CPU
// can run, and skips when there are none.
func eachSIMDKernel[F blockDecoder | blockEncoder](t *testing.T, kernels []*kernel[F], fn func(t *testing.T, k *kernel[F])) {
	t.Helper()
	ran := false
	for _, k := range availableKernels(kernels) {
		if k.blocks == nil {
			continue
		}
		ran = true
		t.Run(k.name, func(t *testing.T) { fn(t, k) })
	}
	if !ran {
		t.Skip("no SIMD kernel on this CPU")
	}
}
