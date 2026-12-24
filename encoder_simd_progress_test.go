//go:build !cgo && goexperiment.simd && (amd64 || arm64)

package rapidyenc

import (
	"bytes"
	"math/rand"
	"testing"
)

// The differential and fuzz tests only check that SIMD output matches the
// generic encoder, and encodeSIMD hands whatever a kernel leaves to
// encodeGeneric, so a kernel that encoded nothing would still pass them. This
// test calls each kernel directly and checks that it encodes the input itself.

// encodeKernelMaxTail is the most input a kernel may leave unconsumed. AVX2
// stops once fewer than 129 bytes remain, keeping room for an end-of-line
// reload, and NEON once fewer than 64 do; the limit leaves a vector of margin
// above that. A kernel that stops encoding after its first few vectors leaves
// far more than this on the larger inputs, so it still fails.
const encodeKernelMaxTail = 3 * 64

// checkEncodeKernelProgress runs kernel k over src and fails if it stops more
// than encodeKernelMaxTail bytes short of the end, or if finishing from where
// it stopped with encodeGeneric does not give what encodeGeneric gives for all
// of src. A kernel may stop with its output ending in a line break that
// encodeGeneric would only write once the next byte arrives, so its output
// alone can differ from encodeGeneric's over the same bytes; it always leaves
// that next byte unconsumed, so the finished output matches.
func checkEncodeKernelProgress(t *testing.T, k *kernel[blockEncoder], lineSize, startCol int, src []byte) bool {
	t.Helper()
	dest := make([]byte, maxLength(len(src), lineSize))
	consumed, written, col := k.blocks(lineSize, startCol, src, dest)
	if consumed < len(src)-encodeKernelMaxTail {
		t.Errorf("%s kernel consumed %d of %d bytes (lineSize=%d startCol=%d), want at least %d",
			k.name, consumed, len(src), lineSize, startCol, len(src)-encodeKernelMaxTail)
		return false
	}

	rest := encodeGeneric(lineSize, &col, src[consumed:], make([]byte, maxLength(len(src)-consumed, lineSize)), false)
	got := append(dest[:written:written], rest...)

	wantCol := startCol
	want := encodeGeneric(lineSize, &wantCol, src, make([]byte, maxLength(len(src), lineSize)), false)
	if !bytes.Equal(got, want) || col != wantCol {
		t.Errorf("%s kernel output, finished by generic after the %d bytes it consumed, differs from generic (lineSize=%d startCol=%d)\n col=%d want %d",
			k.name, consumed, lineSize, startCol, col, wantCol)
		return false
	}
	return true
}

func TestEncodeSIMDProgress(t *testing.T) {
	eachSIMDKernel(t, encodeKernels, func(t *testing.T, k *kernel[blockEncoder]) {
		rnd := rand.New(rand.NewSource(1))
		// bytes that need escaping once offset by 42, plus the line-start specials
		specials := []byte{214, 214 + '\r', 214 + '\n', '=' - 42, 214 + '\t', 214 + ' ', '.' - 42}

		for _, lineSize := range []int{64, 128, 200} {
			for _, size := range []int{200, 333, 1000, 4096} {
				for iter := 0; iter < 100; iter++ {
					src := make([]byte, size)
					for i := range src {
						if rnd.Intn(4) == 0 {
							src[i] = specials[rnd.Intn(len(specials))]
						} else {
							src[i] = byte(rnd.Intn(256))
						}
					}
					if !checkEncodeKernelProgress(t, k, lineSize, rnd.Intn(lineSize), src) {
						t.Fatalf("stopping: lineSize=%d size=%d iter=%d", lineSize, size, iter)
					}
				}
			}
		}
	})
}
