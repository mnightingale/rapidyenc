//go:build !cgo && goexperiment.simd && (amd64 || arm64)

package rapidyenc

import (
	"bytes"
	"sync"
	"unsafe"
)

// The SIMD decode kernels undo NNTP dot-stuffing and stop at the end of a
// yEnc body or an article, as decodeGeneric does.
const (
	isRaw     = true
	searchEnd = true
)

var (
	// decodeKernels lists the decode kernels for this architecture, best first.
	decodeKernels      = append(archDecodeKernels(), &kernel[blockDecoder]{name: "generic"})
	decodeKernelActive = chooseKernel(decodeKernels)
)

// DecodeKernel returns the name of the implementation being used for decode operations
func DecodeKernel() string {
	return decodeKernelActive.name
}

func decodeIncremental(dest, src []byte, state decodeState) (nSrc int, decoded []byte, pState decodeState, end decodeEnd, err error) {
	return decodeWith(decodeKernelActive, dest, src, state)
}

// decodeWith decodes as decodeIncremental does, with kernel k.
func decodeWith(k *kernel[blockDecoder], dest, src []byte, state decodeState) (nSrc int, decoded []byte, pState decodeState, end decodeEnd, err error) {
	if k.blocks == nil {
		return decodeGeneric(dest, src, state)
	}
	return decodeSIMD(64, dest, src, state, k.blocks)
}

var compactLUT [32768][16]byte

// buildCompactLUT builds the shuffle table that packs the bytes a 16-bit mask
// keeps to the front of a vector.
var buildCompactLUT = sync.OnceFunc(func() {
	const tableSize = 16
	for i := range compactLUT {
		k := i
		p := 0
		for j := range tableSize {
			if (k & 1) == 0 {
				compactLUT[i][p] = byte(j)
				p++
			}
			k >>= 1
		}
		for ; p < tableSize; p++ {
			compactLUT[i][p] = 0x80
		}
	}
})

// blockDecoder is a SIMD decode kernel. It decodes whole 64-byte blocks of src
// into dest, carrying the escape and dot-stuffing state in escFirst and
// nextMask, and stops at an end sequence or before the bytes it can't read
// ahead into. It returns how many bytes it consumed and produced, then the
// escFirst and nextMask to carry into the next call.
type blockDecoder func(dest, src []byte, escFirst uint64, nextMask uint16) (int, int, uint64, uint16)

func decodeSIMD(
	width int,
	dest []byte,
	src []byte,
	state decodeState,
	kernel blockDecoder,
) (nSrc int, decoded []byte, pState decodeState, end decodeEnd, err error) {
	length := len(src)

	if length <= width*2 {
		return decodeGeneric(dest, src, state)
	}

	consumed := 0
	produced := 0

	if alignment := width - int(uintptr(unsafe.Pointer(&src[0]))&uintptr(width-1)); alignment != width {
		length -= alignment
		nSrc, decoded, state, end, err = decodeGeneric(dest, src[:alignment], state)
		if end != endNone {
			return nSrc, decoded, state, end, err
		}
		consumed += nSrc
		produced += len(decoded)
		src = src[nSrc:]
	}

	lenBuffer := width - 1
	if searchEnd {
		lenBuffer += 3
		if isRaw {
			lenBuffer += 1
		}
	} else if isRaw {
		lenBuffer += 3
	}

	if length > lenBuffer {
		// Core SIMD logic
		var nextMask uint16

		switch state {
		case stateCRLF:
			if isRaw && src[0] == '.' {
				nextMask = 1
				if searchEnd && bytes.HasPrefix(src[1:], []byte("\r\n")) {
					state = stateCRLF
					return consumed + 3, dest[:produced], state, endArticle, nil
				}
				if searchEnd && bytes.HasPrefix(src[1:], []byte("=y")) {
					state = stateNone
					return consumed + 3, dest[:produced], state, endControl, nil
				}
			} else if searchEnd && bytes.HasPrefix(src, []byte("=y")) {
				state = stateNone
				return consumed + 2, dest[:produced], state, endControl, nil
			}
		case stateCR:
			if isRaw && len(src) >= 2 && src[0] == '\n' && src[1] == '.' {
				nextMask = 2
				if searchEnd && bytes.HasPrefix(src[2:], []byte("\r\n")) {
					state = stateCRLF
					return consumed + 4, dest[:produced], state, endArticle, nil
				}
				if searchEnd && bytes.HasPrefix(src[2:], []byte("=y")) {
					state = stateNone
					return consumed + 4, dest[:produced], state, endControl, nil
				}
			} else if searchEnd && bytes.HasPrefix(src, []byte("\n=y")) {
				state = stateNone
				return consumed + 3, dest[:produced], state, endControl, nil
			}
		case stateCRLFDT:
			if searchEnd && bytes.HasPrefix(src, []byte("\r\n")) {
				state = stateCRLF
				return consumed + 2, dest[:produced], state, endArticle, nil
			}
			if searchEnd && bytes.HasPrefix(src, []byte("=y")) {
				state = stateNone
				return consumed + 2, dest[:produced], state, endControl, nil
			}
		case stateCRLFDTCR:
			if searchEnd && bytes.HasPrefix(src, []byte("\n")) {
				state = stateCRLF
				return consumed + 1, dest[:produced], state, endArticle, nil
			}
		case stateCRLFEQ:
			if searchEnd && bytes.HasPrefix(src, []byte("y")) {
				state = stateNone
				return consumed + 1, dest[:produced], state, endControl, nil
			}
		}

		var escFirst uint64
		if state == stateEQ || state == stateCRLFEQ {
			escFirst = 1
		}

		c, p, escFirst, nextMask := kernel(dest[produced:], src, escFirst, nextMask)
		consumed += c
		produced += p
		src = src[c:]
		length -= c

		switch {
		case escFirst > 0:
			state = stateEQ
		case nextMask == 1:
			state = stateCRLF
		case nextMask == 2:
			state = stateCR
		default:
			state = stateNone
		}
	}

	if length > 0 {
		nSrc, decoded, state, end, err = decodeGeneric(dest[produced:], src, state)
		consumed += nSrc
		produced += len(decoded)
		return consumed, dest[:produced], state, end, err
	}

	return consumed, dest[:produced], state, endNone, nil
}
