//go:build !cgo && goexperiment.simd

package rapidyenc

import "unsafe"

// isaLevel orders the instruction sets the AVX2 kernels can target, as the C++
// ISA_LEVEL_* values do for the use_isa parameter of do_decode_avx2 and
// do_encode_avx2.
type isaLevel uintptr

const (
	isaLevelAVX2 isaLevel = iota + 1
	isaLevelAVX3
	isaLevelVBMI2
)

// isaAVX2 selects the AVX2 level of a kernel.
type isaAVX2 [isaLevelAVX2]byte

// isaVBMI2 selects the VBMI2 level of a kernel: AVX-512 F/CD/BW/DQ/VL and
// VBMI2, still on 256-bit vectors. It turns on the C++ branches for both
// use_isa >= ISA_LEVEL_AVX3 and use_isa >= ISA_LEVEL_VBMI2.
type isaVBMI2 [isaLevelVBMI2]byte

// isa lists the levels decodeSIMDAVX2 and encodeSIMDAVX2 can be compiled for.
// Each member is a byte array whose length is its level, so no two members
// share an underlying type. Go compiles one copy of a generic function per
// underlying type (GC shape), so every level gets its own kernel and useISA
// folds to a constant inside it: the branches for other levels are compiled
// out, as the C++ template does. Levels start at 1, so no member is a
// zero-size array.
//
// Keep each level's array length equal to its level. Two members with the same
// underlying type, such as struct{}, would share one kernel, and so would a
// level read through a method on the type parameter: both go through a runtime
// dictionary instead of folding.
//
// There is no member for isaLevelAVX3, as the C++ dispatch has no AVX3 decoder
// or encoder. The kernels' AVX3 branches therefore only run at the VBMI2 level,
// and where the C++ has a separate AVX3-without-VBMI2 form, only the VBMI2
// form is ported.
type isa interface {
	isaAVX2 | isaVBMI2
}

// useISA reports the level L stands for. The compiler folds it to a constant
// in each copy of a kernel.
func useISA[L isa]() isaLevel {
	var l L
	return isaLevel(unsafe.Sizeof(l))
}
