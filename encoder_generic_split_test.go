//go:build !cgo

package rapidyenc

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

type incrementalEncoder func(lineSize int, col *int, src, dest []byte, doEnd bool) []byte

// checkSplitEncode encodes src whole and split at every position and reports
// where the split output or final column differs.
func checkSplitEncode(t *testing.T, encode incrementalEncoder) {
	t.Helper()
	r := rand.New(rand.NewPCG(1, 2))
	specials := []byte{214, 214 + '\r', 214 + '\n', '=' - 42, 214 + '\t', 214 + ' ', '.' - 42}
	for _, lineSize := range []int{64, 128} {
		for iter := range 8 {
			src := make([]byte, 600)
			for i := range src {
				if iter > 0 && r.IntN(8) == 0 {
					src[i] = specials[r.IntN(len(specials))]
				} else {
					src[i] = byte(r.IntN(200) + 20)
				}
			}
			dest := make([]byte, maxLength(len(src), lineSize))
			wantCol := 0
			want := bytes.Clone(encode(lineSize, &wantCol, src, dest, true))

			for split := 1; split < len(src); split++ {
				col := 0
				got := bytes.Clone(encode(lineSize, &col, src[:split], dest, false))
				got = append(got, encode(lineSize, &col, src[split:], dest, true)...)
				if !bytes.Equal(want, got) || col != wantCol {
					t.Fatalf("lineSize=%d iter=%d split=%d: col=%d want %d, output equal=%v",
						lineSize, iter, split, col, wantCol, bytes.Equal(want, got))
				}
			}
		}
	}
}

func TestEncodeGenericSplitMatchesWhole(t *testing.T) {
	checkSplitEncode(t, encodeGeneric)
}
