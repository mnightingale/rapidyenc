package rapidyenc

import (
	"math/rand/v2"
	"testing"
)

// pdepRef deposits the low bits of src into the set bits of mask, lowest
// first, one bit at a time, as BMI2 PDEP does.
func pdepRef(src, mask uint64) uint64 {
	var out uint64
	k := 0
	for i := 0; i < 64; i++ {
		if mask&(1<<i) != 0 {
			if src&(1<<k) != 0 {
				out |= 1 << i
			}
			k++
		}
	}
	return out
}

// pextRef gathers the bits of src at the set bits of mask into the low bits
// of the result, lowest first, one bit at a time, as BMI2 PEXT does.
func pextRef(src, mask uint64) uint64 {
	var out uint64
	k := 0
	for i := 0; i < 64; i++ {
		if mask&(1<<i) != 0 {
			if src&(1<<i) != 0 {
				out |= 1 << k
			}
			k++
		}
	}
	return out
}

// expandMasksRef is the amd64 branch of the C++ VBMI2 encoder, written with
// pdepRef and pextRef.
func expandMasksRef(mask uint32) (lo, hi uint32, eq uint64) {
	const altBits = 0xaaaaaaaaaaaaaaaa
	expandMask := pdepRef(uint64(mask), ^uint64(altBits)) | altBits
	eq = pextRef(altBits, expandMask)
	return uint32(eq), uint32(pextRef(altBits, expandMask>>32)), eq
}

func checkExpandMasks(t *testing.T, mask uint32) {
	t.Helper()
	lo, hi, eq := expandMasks(mask)
	wantLo, wantHi, wantEq := expandMasksRef(mask)
	if lo != wantLo || hi != wantHi || eq != wantEq {
		t.Fatalf("expandMasks(%#08x) = %#08x, %#08x, %#016x; want %#08x, %#08x, %#016x",
			mask, lo, hi, eq, wantLo, wantHi, wantEq)
	}
}

// TestExpandMasksRefWorkedExamples checks the reference itself against
// values worked by hand, so it can be trusted as the oracle for expandMasks.
func TestExpandMasksRefWorkedExamples(t *testing.T) {
	// Worked examples, independent of the reference: escaped bytes become
	// "0 then 1" ('=' then the byte), other bytes "1".
	cases := []struct {
		mask   uint32
		lo, hi uint32
		eq     uint64
	}{
		{0, 0xffffffff, 0xffff, 0xffffffff},
		{1, 0xfffffffe, 0xffff, 0x1fffffffe},
		{1 << 16, 0xfffeffff, 0x1fffe, 0x1fffeffff},
		{0xffffffff, 0xaaaaaaaa, 0xaaaaaaaa, 0xaaaaaaaaaaaaaaaa},
	}
	for _, c := range cases {
		lo, hi, eq := expandMasksRef(c.mask)
		if lo != c.lo || hi != c.hi || eq != c.eq {
			t.Errorf("expandMasksRef(%#x) = %#x, %#x, %#x; want %#x, %#x, %#x", c.mask, lo, hi, eq, c.lo, c.hi, c.eq)
		}
	}
}

func TestExpandMasksEvery16Bit(t *testing.T) {
	for m := uint32(0); m < 1<<16; m++ {
		checkExpandMasks(t, m)
		checkExpandMasks(t, m<<16)
	}
}

func TestExpandMasksRandom(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 1 << 16 {
		checkExpandMasks(t, r.Uint32())
	}
}

func FuzzExpandMasks(f *testing.F) {
	for _, m := range []uint32{0, 1, 0x80000000, 0x00018000, 0xffffffff, 0xaaaaaaaa} {
		f.Add(m)
	}
	f.Fuzz(checkExpandMasks)
}

func BenchmarkExpandMasks(b *testing.B) {
	for _, bc := range []struct {
		name string
		mask uint32
	}{
		{"escapes=0", 0},
		{"escapes=2", 0x00100010},
		{"escapes=8", 0x11111111},
		{"escapes=32", 0xffffffff},
	} {
		b.Run(bc.name, func(b *testing.B) {
			mask := bc.mask
			for b.Loop() {
				expandMasks(mask)
			}
		})
	}
}
