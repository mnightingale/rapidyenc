//go:build !cgo && goexperiment.simd && (amd64 || arm64)

package rapidyenc

import (
	"math/bits"
	"math/rand"
	"testing"
)

func TestDropCounts(t *testing.T) {
	check := func(mask uint64) {
		t.Helper()
		n16, n32, n48, n64 := dropCounts(mask)
		got := [4]int{n16, n32, n48, n64}
		want := [4]int{
			bits.OnesCount64(mask & 0xffff),
			bits.OnesCount64(mask & 0xffffffff),
			bits.OnesCount64(mask & 0xffffffffffff),
			bits.OnesCount64(mask),
		}
		if got != want {
			t.Fatalf("dropCounts(%#x) = %v, want %v", mask, got, want)
		}
	}

	check(0)
	check(^uint64(0))
	for i := range 64 {
		check(1 << i)
		check(^uint64(0) << i)
	}
	rnd := rand.New(rand.NewSource(1))
	for range 10000 {
		check(rnd.Uint64())
		check(rnd.Uint64() & rnd.Uint64() & rnd.Uint64())
	}
}
