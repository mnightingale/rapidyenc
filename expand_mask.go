package rapidyenc

import "math/bits"

// expandMasks does the PDEP/PEXT step of the C++ VBMI2 encoder
// (encoder_avx_base.h), which Go has no instruction for:
//
//	expandMask := pdep(mask, ^ALT_BITS) | ALT_BITS
//	eq = pext(ALT_BITS, expandMask)
//	lo = uint32(eq)
//	hi = pext(ALT_BITS, expandMask>>32)
//
// mask has one bit per input byte that needs escaping. eq has one bit per
// output byte, in order: an escaped byte gives "0 then 1" (the '=' then the
// byte) and any other byte gives "1". lo and hi are the VPEXPANDB masks for the
// first and second 16 input bytes, and eq also finds the input position when
// output runs past the line length.
//
// It loops once per set bit of mask. The kernel only calls it when either
// 32-byte half has more than one escape, and escapes are rare in typical
// input, so the loop is usually short.
func expandMasks(mask uint32) (lo, hi uint32, eq uint64) {
	// Every output byte is 1 except each '=': the k-th escaped byte, at input
	// index i, puts its '=' at output index i+k.
	n := 32 + bits.OnesCount32(mask)
	eq = ^uint64(0) >> (64 - n)
	for k, m := 0, mask; m != 0; k, m = k+1, m&(m-1) {
		eq &^= 1 << (bits.TrailingZeros32(m) + k)
	}
	// The second 16 input bytes start after the first 16 and their escapes.
	hi = uint32(eq >> (16 + bits.OnesCount32(mask&0xffff)))
	return uint32(eq), hi, eq
}
