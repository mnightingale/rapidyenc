package rapidyenc

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeGeneric(t *testing.T) {

	cases := []struct {
		name     string
		raw      string
		state    decodeState
		expected string
	}{
		{"special", "\x2e\x2e\x2e\x2e\x2e\x2e\x0d\x0a\x3d\x6e\x2e\x2e\x2e", stateNone, "\u0004\u0004\u0004\u0004\u0004\u0004\u0004\u0004\u0004\u0004"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dest := make([]byte, len(tc.raw))
			n, d, _, _, err := decodeGeneric(dest, []byte(tc.raw), tc.state)
			require.NoError(t, err)
			require.Equal(t, n, len(tc.raw))
			require.Equal(t, []byte(tc.expected), d)
		})
	}
}

// TestDecodeTrailingCRLF: input that ends in "\r\n" is consumed whole, as
// rapidyenc's C decoder does, and leaves the state at stateCRLF.
func TestDecodeTrailingCRLF(t *testing.T) {
	decoders := []struct {
		name   string
		decode func(dst, src []byte, state decodeState) (int, []byte, decodeState, decodeEnd, error)
	}{
		{"decodeIncremental", decodeIncremental},
		{"decodeGeneric", decodeGeneric},
	}
	for _, n := range []int{0, 1, 62, 127, 200, 1000} {
		src := append(bytes.Repeat([]byte("a"), n), '\r', '\n')
		for _, d := range decoders {
			dst := make([]byte, len(src))
			nSrc, out, state, end, err := d.decode(dst, src, stateNone)
			require.NoError(t, err)
			require.Equal(t, len(src), nSrc, "%s, %d bytes", d.name, len(src))
			require.Equal(t, stateCRLF, state, "%s, %d bytes", d.name, len(src))
			require.Equal(t, endNone, end, "%s, %d bytes", d.name, len(src))
			require.Equal(t, bytes.Repeat([]byte{'a' - 42}, n), out, "%s, %d bytes", d.name, len(src))
		}
	}
}
