//go:build !cgo && goexperiment.simd && (amd64 || arm64)

package rapidyenc

import (
	"bytes"
	"math/rand"
	"testing"
)

// The differential and fuzz tests only check that SIMD output matches the
// generic decoder, so a kernel that gave every block to the scalar tail would
// still pass them. These tests call the active kernel directly on valid yEnc
// with no end sequences and check that it consumes the input itself. Called
// directly, a kernel has no alignment head (decodeSIMD hands that to
// decodeGeneric), so the tests sweep source offsets to cover unaligned loads.

// kernelMaxTail is the most input a kernel may leave unconsumed when it finds
// no end sequence: a partial block plus the bytes it reads past each block.
// The read-ahead is 16 for NEON and 4 for AVX2; this allows for the larger.
// A kernel that gives up even one block early leaves at least 64+4 bytes more
// than it should, so it still fails.
const kernelMaxTail = 64 + 16

// escapedChars are the escaped forms of NUL, LF, CR, '=', '.', TAB and space.
const escapedChars = "@JM}nI`"

// checkKernelProgress runs the active kernel over src at each source alignment
// and fails if it stops more than kernelMaxTail bytes short of the end, or if
// what it decoded differs from decodeGeneric over the same bytes.
func checkKernelProgress(t *testing.T, src []byte) bool {
	t.Helper()
	for offset := 0; offset < 64; offset += 5 {
		in := place(src, offset)
		dest := make([]byte, len(in))
		consumed, produced, _, _ := decodeKernelActive.blocks(dest, in, 0, 0)
		if consumed < len(in)-kernelMaxTail {
			t.Errorf("%s kernel consumed %d of %d bytes (offset=%d), want at least %d\n src=%q",
				DecodeKernel(), consumed, len(in), offset, len(in)-kernelMaxTail, src)
			return false
		}
		_, want, _, end, _ := decodeGeneric(make([]byte, consumed), in[:consumed], StateNone)
		if end != EndNone {
			t.Fatalf("test input has an end sequence in its first %d bytes: %q", consumed, src)
		}
		if !bytes.Equal(dest[:produced], want) {
			t.Errorf("%s kernel output differs from generic over the %d bytes it consumed (offset=%d)\n src=%q",
				DecodeKernel(), consumed, offset, src)
			return false
		}
	}
	return true
}

func skipWithoutKernel(t *testing.T) {
	t.Helper()
	if decodeKernelActive.blocks == nil {
		t.Skipf("no SIMD decode kernel on this CPU (%s)", DecodeKernel())
	}
}

// yencFeatures are the sequences a yEnc encoder writes that the kernel must
// handle in SIMD: escapes of each critical character, line breaks, and
// dot-stuffed line starts.
var yencFeatures = []string{
	"=@", "=J", "=M", "=}", "=n", "=I", "=`", // each of escapedChars
	"\r\n", "\r\n..", "\r\n=}", "=@=J=M", "\r\n\r\n",
}

// TestDecodeSIMDProgressBoundaries places each feature at every position in
// a block, repeated through the input so it also straddles block boundaries.
func TestDecodeSIMDProgressBoundaries(t *testing.T) {
	skipWithoutKernel(t)
	for _, feature := range yencFeatures {
		for pos := 0; pos < 64; pos++ {
			src := bytes.Repeat([]byte("a"), 600)
			for p := pos; p+len(feature) <= len(src); p += 67 {
				copy(src[p:], feature)
			}
			if !checkKernelProgress(t, src) {
				t.Fatalf("stopping: feature=%q pos=%d", feature, pos)
			}
		}
	}
}

// randYencLines builds valid yEnc: lines of escaped and literal bytes ending
// in CRLF, with dot-stuffed line starts, and no end sequence. It starts
// mid-line, matching the kernel's starting state of StateNone.
func randYencLines(rnd *rand.Rand, n int) []byte {
	out := make([]byte, 0, n+8)
	lineStart := false
	for len(out) < n {
		switch {
		case lineStart && rnd.Intn(4) == 0:
			out = append(out, ".."...)
		case rnd.Intn(16) == 0:
			out = append(out, "\r\n"...)
			lineStart = true
			continue
		case rnd.Intn(6) == 0:
			out = append(out, '=', escapedChars[rnd.Intn(len(escapedChars))])
		default:
			c := byte(rnd.Intn(256))
			if c == 0 || c == '\r' || c == '\n' || c == '=' || c == '.' && lineStart {
				c = 'x'
			}
			out = append(out, c)
		}
		lineStart = false
	}
	return out
}

func TestDecodeSIMDProgressRandom(t *testing.T) {
	skipWithoutKernel(t)
	rnd := rand.New(rand.NewSource(1))
	for _, size := range []int{200, 333, 1000, 4096} {
		for iter := 0; iter < 200; iter++ {
			if !checkKernelProgress(t, randYencLines(rnd, size)) {
				t.Fatalf("stopping: size=%d iter=%d", size, iter)
			}
		}
	}
}
