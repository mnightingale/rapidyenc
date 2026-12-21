//go:build !cgo && goexperiment.simd && (amd64 || arm64)

package rapidyenc

import "sync"

// kernel is one implementation of decoding or encoding: a SIMD kernel that
// handles whole vectors, or the generic fallback when blocks is nil.
type kernel[F blockDecoder | blockEncoder] struct {
	name      string
	supported func() bool // nil when every CPU of the architecture can run it
	setup     func()      // builds the tables blocks reads, nil when there are none
	blocks    F
	once      sync.Once
}

func (k *kernel[F]) available() bool {
	return k.supported == nil || k.supported()
}

// prepare runs the kernel's setup the first time it is needed.
func (k *kernel[F]) prepare() *kernel[F] {
	if k.setup != nil {
		k.once.Do(k.setup)
	}
	return k
}

// chooseKernel returns the first of kernels this CPU can run, prepared. The
// last kernel is the generic fallback, which every CPU can run.
func chooseKernel[F blockDecoder | blockEncoder](kernels []*kernel[F]) *kernel[F] {
	for _, k := range kernels {
		if k.available() {
			return k.prepare()
		}
	}
	panic("rapidyenc: no kernel available")
}
