//go:build !cgo && goexperiment.simd

package rapidyenc

import (
	"math/bits"
	"simd/archsimd"
)

func decodeVBMI2(dest, src []byte, state State) (int, []byte, State, End, error) {
	return decodeSIMD(64, dest, src, state, decodeSIMDVBMI2)
}

// decodeSIMDVBMI2 uses VPCOMPRESSB to pack each 64-byte block in one
// operation. As in decodeSIMDAVX2, escFirst carries an escape into byte 0
// and nextMask marks a stuffed dot in byte 0 or 1. Leave the block containing
// an end sequence and the short tail for decodeGeneric.
func decodeSIMDVBMI2(dest, src []byte, escFirst uint64, nextMask uint16) (int, int, uint64, uint16) {
	eq := archsimd.BroadcastUint8x64('=')
	cr := archsimd.BroadcastUint8x64('\r')
	lf := archsimd.BroadcastUint8x64('\n')
	dot := archsimd.BroadcastUint8x64('.')
	y := archsimd.BroadcastUint8x64('y')
	offset := archsimd.BroadcastUint8x64(42)
	extra := archsimd.BroadcastUint8x64(64)

	i, p := 0, 0
	// The last lane looks three bytes ahead. Each store fits because
	// p <= i and the caller provides at least len(src) bytes of dest.
	for len(src)-i >= 67 {
		v := archsimd.LoadUint8x64Array((*[64]byte)(src[i:]))
		escapes := v.Equal(eq).ToBits()
		drop := escapes | v.Equal(cr).Or(v.Equal(lf)).ToBits()
		if drop|escFirst|uint64(nextMask) == 0 {
			v.Sub(offset).StoreArray((*[64]byte)(dest[p:]))
			i += 64
			p += 64
			continue
		}
		escaped := escapes<<1 | escFirst
		a := archsimd.LoadUint8x64Array((*[64]byte)(src[i+1:]))
		b := archsimd.LoadUint8x64Array((*[64]byte)(src[i+2:]))
		c := archsimd.LoadUint8x64Array((*[64]byte)(src[i+3:]))

		// Look for CRLF=y and CRLF. followed by CR or '=' before
		// consuming the CR, even if the sequence crosses a block boundary.
		line := v.Equal(cr).And(a.Equal(lf))
		stuffed := line.And(b.Equal(dot))
		control := line.And(b.Equal(eq)).And(c.Equal(y))
		if control.Or(stuffed.And(c.Equal(cr).Or(c.Equal(eq)))).ToBits() != 0 {
			break
		}

		// Let the scalar decoder resolve consecutive escapes and
		// escaped line breaks, including a pending escape from the caller.
		if escaped&drop != 0 {
			break
		}
		dots := stuffed.ToBits()
		drop |= dots<<2 | uint64(nextMask)
		out := v.Sub(offset).Sub(extra.Masked(archsimd.Mask8x64FromBits(escaped)))
		out.Compress(archsimd.Mask8x64FromBits(^drop)).StoreArray((*[64]byte)(dest[p:]))
		p += 64 - bits.OnesCount64(drop)
		i += 64
		escFirst = escapes >> 63
		nextMask = uint16(dots >> 62)
	}
	archsimd.ClearAVXUpperBits()
	return i, p, escFirst, nextMask
}
