//go:build !cgo && goexperiment.simd && (amd64 || arm64)

package rapidyenc

import (
	"bytes"
	"testing"
)

func FuzzDecodeSIMDMatchesGeneric(f *testing.F) {
	f.Add(bytes.Repeat([]byte("ab=\r\n.y\r\n.\r\n=y"), 20), uint8(0), uint8(0))
	f.Add(bytes.Repeat([]byte("\r\n..\r\n===="), 30), uint8(5), uint8(4))

	f.Fuzz(func(t *testing.T, src []byte, offset, state uint8) {
		for _, k := range availableKernels(decodeKernels) {
			checkDecode(t, k, src, int(offset%64), decodeStates[int(state)%len(decodeStates)])
		}
	})
}

func FuzzEncodeSIMDMatchesGeneric(f *testing.F) {
	f.Add(bytes.Repeat([]byte{214, 214 + '\r', 214 + '\n', '=' - 42, 214 + '\t', 214 + ' ', '.' - 42, 'A'}, 40), uint8(127), uint8(0), false)
	f.Add(bytes.Repeat([]byte("hello world"), 30), uint8(63), uint8(62), true)
	f.Add([]byte{}, uint8(127), uint8(0), false)

	f.Fuzz(func(t *testing.T, src []byte, lineSize, startCol uint8, doEnd bool) {
		ls := int(lineSize) + 1
		for _, k := range availableKernels(encodeKernels) {
			checkEncode(t, k, ls, int(startCol)%ls, src, doEnd)
		}
	})
}
