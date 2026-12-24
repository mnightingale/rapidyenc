package rapidyenc

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDecodeKernel(t *testing.T) {
	assert.NotEqual(t, DecodeKernel(), "unknown")
}

// TestDecodeKernelIsExpected logs the selected decode kernel and, when
// RAPIDYENC_WANT_DECODE_KERNEL is set, fails unless it matches. CI sets it in
// the emulated-CPU job so the tests can't pass quietly on a fallback kernel.
func TestDecodeKernelIsExpected(t *testing.T) {
	got := DecodeKernel()
	t.Logf("decode kernel: %s, encode kernel: %s", got, EncodeKernel())
	want := os.Getenv("RAPIDYENC_WANT_DECODE_KERNEL")
	if want == "" {
		t.Skip("RAPIDYENC_WANT_DECODE_KERNEL not set")
	}
	assert.Equal(t, want, got)
}

func TestEncodeKernel(t *testing.T) {
	assert.NotEqual(t, EncodeKernel(), "unknown")
}

// TestEncodeKernelIsExpected fails, when RAPIDYENC_WANT_ENCODE_KERNEL is set,
// unless the selected encode kernel matches it. CI sets it in the emulated-CPU
// job so the encoder tests can't pass quietly on a fallback kernel.
func TestEncodeKernelIsExpected(t *testing.T) {
	got := EncodeKernel()
	want := os.Getenv("RAPIDYENC_WANT_ENCODE_KERNEL")
	if want == "" {
		t.Skip("RAPIDYENC_WANT_ENCODE_KERNEL not set")
	}
	assert.Equal(t, want, got)
}
