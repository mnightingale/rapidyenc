//go:build !cgo && goexperiment.simd && amd64.v2

package rapidyenc

import "math/bits"

// dropCounts returns how many bits of mask are set in its low 16, 32, 48 and
// 64 bits.
func dropCounts(mask uint64) (n16, n32, n48, n64 int) {
	return bits.OnesCount64(mask & 0xffff),
		bits.OnesCount64(mask & 0xffffffff),
		bits.OnesCount64(mask << 16),
		bits.OnesCount64(mask)
}
