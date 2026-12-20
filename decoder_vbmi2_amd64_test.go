//go:build !cgo && goexperiment.simd

package rapidyenc

import (
	"bytes"
	"simd/archsimd"
	"testing"
)

func TestVBMI2Dispatch(t *testing.T) {
	wantDecode, wantEncode := "generic", "generic"
	if archsimd.X86.AVX2() {
		wantDecode, wantEncode = "AVX2", "AVX2"
		if archsimd.X86.AVX512() && archsimd.X86.AVX512VBMI2() {
			wantDecode = "VBMI2"
		}
	}
	if got := DecodeKernel(); got != wantDecode {
		t.Fatalf("DecodeKernel() = %s, want %s", got, wantDecode)
	}
	if got := EncodeKernel(); got != wantEncode {
		t.Fatalf("EncodeKernel() = %s, want %s", got, wantEncode)
	}
}

// Exercise the handoff to generic decoding when an escape or stuffed dot
// crosses a block boundary and the next block contains a stop sequence.
func TestVBMI2Handoff(t *testing.T) {
	if DecodeKernel() != "VBMI2" {
		t.Skip("requires AVX-512 VBMI2")
	}
	for _, seq := range []string{"=A", "==", "=\r", "=\n", "\r\n..", "\r\n.=x"} {
		for _, stop := range []string{"\r\n=y", "\r\n.\r\n", "\r\n.=y"} {
			for pos := 124; pos < 132; pos++ {
				src := bytes.Repeat([]byte("A"), 320)
				copy(src[pos:], seq)
				copy(src[160:], stop)
				for off := range 64 {
					if !checkDecode(t, src, off, StateNone) {
						t.Fatalf("seq=%q stop=%q pos=%d", seq, stop, pos)
					}
				}
			}
		}
	}
}
