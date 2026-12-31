//go:build !cgo && goexperiment.simd && ((amd64 && !amd64.v2) || arm64)

package rapidyenc

// dropCounts returns how many bits of mask are set in its low 16, 32, 48 and
// 64 bits.
func dropCounts(mask uint64) (n16, n32, n48, n64 int) {
	x := mask - (mask>>1)&0x5555555555555555
	x = x&0x3333333333333333 + (x>>2)&0x3333333333333333
	x = (x + x>>4) & 0x0f0f0f0f0f0f0f0f
	x = (x + x>>8) & 0x00ff00ff00ff00ff
	x *= 0x0001000100010001
	return int(x & 0xff), int(x >> 16 & 0xff), int(x >> 32 & 0xff), int(x >> 48)
}
