//go:build !cgo && goexperiment.simd

package rapidyenc

import (
	"simd/archsimd"
	"testing"
)

// TestVBMI2EncoderSetupSkipsExpandTables checks that the VBMI2 level fills
// only the end-of-line table, as the C++ encoder_avx2_lut does for
// lookupsVBMI2, leaving the 2MB expand-shuffle table and the expand-merge
// table untouched.
func TestVBMI2EncoderSetupSkipsExpandTables(t *testing.T) {
	if !archsimd.X86.AVX2() {
		t.Skip("setup builds AVX2 vectors")
	}
	saved := encoderLUT
	t.Cleanup(func() { encoderLUT = saved })
	encoderLUT = lookupsAVX2{}

	initAVX2Encoder[isaVBMI2]()

	if encoderLUT.eolLastChar == [256]uint32{} {
		t.Error("eolLastChar not filled")
	}
	if encoderLUT.shufExpand != [65536][32]byte{} {
		t.Error("shufExpand filled at the VBMI2 level")
	}
	if encoderLUT.expandMergemix != [33 * 2][32]int8{} {
		t.Error("expandMergemix filled at the VBMI2 level")
	}
}
