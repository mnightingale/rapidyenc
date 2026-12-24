//go:build !cgo && goexperiment.simd

package rapidyenc

import (
	"math/bits"
	"simd/archsimd"
	"unsafe"
)

// archEncodeKernels are the amd64 encode kernels. As in the C++ dispatch,
// AVX-512 CPUs without VBMI2 use the AVX2 level: there is no separate AVX3
// encoder.
func archEncodeKernels() []*kernel[blockEncoder] {
	return []*kernel[blockEncoder]{
		{
			name:      "VBMI2",
			supported: func() bool { return archsimd.X86.AVX512() && archsimd.X86.AVX512VBMI2() },
			setup:     initAVX2Encoder[isaVBMI2],
			blocks:    encodeSIMDAVX2[isaVBMI2],
		},
		{
			name:      "AVX2",
			supported: archsimd.X86.AVX2,
			setup:     initAVX2Encoder[isaAVX2],
			blocks:    encodeSIMDAVX2[isaAVX2],
		},
	}
}

var (
	encoderLUT                lookupsAVX2
	encoderSpecialLUT         archsimd.Int8x32
	broadcast42, broadcast106 archsimd.Int8x32
	broadcast64               archsimd.Int8x32
	firstCharAdj              archsimd.Int8x32
)

// lookupsAVX2 holds the C++ lookupsAVX2 tables. The C++ lookupsVBMI2 has only
// eolLastChar, so the VBMI2 level shares that field and leaves the other two
// unfilled: as a package variable they are zero pages the VBMI2 level never
// touches.
type lookupsAVX2 struct {
	eolLastChar    [256]uint32
	shufExpand     [65536][32]byte  // huge 2MB table, AVX2 level only
	expandMergemix [33 * 2][32]int8 // AVX2 level only (not used in AVX3)
}

// initAVX2Encoder is the port of the C++ encoder_avx2_lut: it builds the
// tables and vector constants encodeSIMDAVX2 uses at level L. Only call it
// when AVX2 is available: constructing the vectors below emits VEX-encoded
// instructions that fault on pre-AVX CPUs.
func initAVX2Encoder[L isa]() {
	fillEOLLastChar(&encoderLUT.eolLastChar)
	if useISA[L]() < isaLevelVBMI2 { // use_isa < ISA_LEVEL_VBMI2
		fillExpandLUTs(&encoderLUT)
	}

	encoderSpecialLUT = archsimd.LoadInt8x32([]int8{
		'\n' - 42, -42, ' ' - 42, '=' - 42, -42, '\r' - 42, -42, -42, '\n' - 42, '\t' - 42, '\x00' - 42, '=' - 42, '.' - 42, '\r' - 42, -42, '\x00' - 42,
		'\n' - 42, -42, ' ' - 42, '=' - 42, -42, '\r' - 42, -42, -42, '\n' - 42, '\t' - 42, '\x00' - 42, '=' - 42, '.' - 42, '\r' - 42, -42, '\x00' - 42,
	})
	broadcast42 = archsimd.BroadcastInt8x32(42)
	broadcast106 = archsimd.BroadcastInt8x32(42 + 64)
	broadcast64 = archsimd.BroadcastInt8x32(64)
	// shared with the decoder, whose setup sets it too; set here so the encoder
	// doesn't depend on the decoder's setup having run
	broadcastEQ = archsimd.BroadcastInt8x32('=')

	// first byte of a line gets saturated offset to also catch tab/space/dot
	firstCharAdj = archsimd.LoadInt8x32([]int8{88, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
}

// fillEOLLastChar is the C++ fill_eolLastChar.
func fillEOLLastChar(table *[256]uint32) {
	for n := 0; n < 256; n++ {
		if n == 214+'\t' || n == 214+' ' || n == 214+'\x00' || n == 214+'\n' || n == 214+'\r' || n == '='-42 {
			// escaped: =, char+64, \r, \n (4 bytes); the 0x0a in byte 3 naturally sets bit 27
			table[n] = uint32((((n + 42 + 64) & 0xff) << 8) + 0x0a0d003d)
		} else {
			// not escaped: char, \r, \n (3 bytes)
			table[n] = uint32(((n + 42) & 0xff) + 0x0a0d00)
		}
	}
}

// fillExpandLUTs fills the shufExpand and expandMergemix tables, which only
// the AVX2 level uses.
func fillExpandLUTs(lut *lookupsAVX2) {

	// fill shufExpand table
	for i := 0; i < 65536; i++ {
		k := i
		var res [32]byte
		p := 0
		for j := 0; j < 16; j++ {
			if (k & 1) != 0 {
				res[j+p] = 0xff
				p++
			}
			res[j+p] = byte(j)
			k >>= 1
		}
		for ; p < 16; p++ {
			res[16+p] = 0x40 // arbitrary value (top bit cannot be set)
		}
		lut.shufExpand[i] = res
	}

	// fill expandMergemix table
	for i := 0; i < 33; i++ {
		n := 32 - 1 - i
		if i == 32 {
			n = 32
		}
		for j := 0; j < 32; j++ {
			if n >= j {
				lut.expandMergemix[i*2][j] = -1 // 0xff as int8
			} else {
				lut.expandMergemix[i*2][j] = 0
			}
			// C++ formula: '='*(n==j) + 64*(n==j-1) + 42*(n!=j)
			// The terms are additive: when n==j-1, n!=j is also true, giving 64+42=106
			var val int8
			if n == j {
				val = '='
			} else if n == j-1 {
				val = 42 + 64
			} else {
				val = 42
			}
			lut.expandMergemix[i*2+1][j] = val
		}
	}
}

// encInputOffset is the C++ INPUT_OFFSET (YMM_SIZE*4 + 1 - 1, the -1 turning
// its <= into <): the SIMD loop runs, and an end-of-line reloads, only while
// more than this many bytes of src remain. That leaves room for a chunk and an
// end-of-line reload, and means a line the kernel ends always has input after
// it, so its line break is never the last thing written.
const encInputOffset = 32 * 4

// encodeSIMDAVX2 is the port of the C++ do_encode_avx2. The ISA level L is
// fixed when the code compiles; see isa.
// It returns how many source bytes were consumed, how many destination bytes
// were written, and the column the next byte starts at.
//
// At the VBMI2 level the C++ branches on use_isa >= ISA_LEVEL_AVX3 and
// use_isa >= ISA_LEVEL_VBMI2 are taken, each marked below with its C++
// condition. Where the C++ VBMI2 code uses PDEP/PEXT, the port calls
// expandMasks, and where the C++ has GCC inline asm for amd64, the port
// follows its plain-C branch.
func encodeSIMDAVX2[L isa](lineSize, column int, src, dest []byte) (consumed, written, col int) {
	avx3 := useISA[L]() >= isaLevelAVX3   // use_isa >= ISA_LEVEL_AVX3
	vbmi2 := useISA[L]() >= isaLevelVBMI2 // use_isa >= ISA_LEVEL_VBMI2

	// The compiler only fuses archsimd's emulated Merge form into AVX-512
	// masked instructions in code it knows runs on AVX-512. A check of the CPU
	// feature tells it so for everything after; at the AVX2 level vbmi2 is a
	// constant false and the check is compiled out.
	if vbmi2 && !archsimd.X86.AVX512VBMI2() {
		panic("rapidyenc: VBMI2 encode kernel called on a CPU without AVX-512 VBMI2")
	}

	const vecSize = 32
	const chunk = vecSize * 2 // 64 bytes per iteration
	length := len(src)

	// The SIMD loop only runs while more than encInputOffset bytes remain.
	if length <= encInputOffset || lineSize < 16 {
		return 0, 0, column
	}
	if len(dest) < maxLength(length, lineSize) {
		panic("rapidyenc: encode destination too small")
	}

	srcP := unsafe.Pointer(&src[0])
	destP := unsafe.Pointer(&dest[0])
	pos := 0 // read position in src
	wp := 0  // write position in dest
	lineSizeOffset := -lineSize + 1
	col = column + lineSizeOffset

	// Pre-loop: always process at least one byte to ensure the fast-path
	// shifted load at pos-1 is valid on the first iteration.
	if col < 0 && col != lineSizeOffset {
		// not the first/last character of a line
		c := src[pos]
		pos++
		if c == 214 || c == '\n'+214 || c == '\r'+214 || c == '='-42 {
			dest[wp] = '='
			dest[wp+1] = c + 42 + 64
			wp += 2
			col += 2
		} else {
			dest[wp] = c + 42
			wp++
			col++
		}
	}

	// Handle EOL at the very start (colOffset was near line end)
	if col >= 0 {
		c := src[pos]
		pos++
		if col == 0 {
			// last char of line
			eolChar := encoderLUT.eolLastChar[c]
			_ = dest[wp+3]
			dest[wp] = byte(eolChar)
			dest[wp+1] = byte(eolChar >> 8)
			dest[wp+2] = byte(eolChar >> 16)
			dest[wp+3] = byte(eolChar >> 24)
			wp += 3 + int(eolChar>>27)
			col = lineSizeOffset
		} else {
			// line overflowed, insert a newline
			if escaped := escapedLUT[c]; escaped != 0 {
				_ = dest[wp+3]
				dest[wp] = '\r'
				dest[wp+1] = '\n'
				dest[wp+2] = byte(escaped)
				dest[wp+3] = byte(escaped >> 8)
				wp += 4
				col = 2 - lineSize + 1
			} else {
				_ = dest[wp+2]
				dest[wp] = '\r'
				dest[wp+1] = '\n'
				dest[wp+2] = c + 42
				wp += 3
				col = 2 - lineSize
			}
		}
	}

	// Handle first char of line (needs special escaping for tab, space, dot)
	if col == lineSizeOffset {
		c := src[pos]
		pos++
		if escaped := escapedLUT[c]; escaped != 0 {
			dest[wp] = byte(escaped)
			dest[wp+1] = byte(escaped >> 8)
			wp += 2
			col += 2
		} else {
			dest[wp] = c + 42
			wp++
			col++
		}
	}

	// Main SIMD loop, while more than encInputOffset bytes remain
	endPos := length - encInputOffset

	var cmpA, cmpB archsimd.Mask8x32
	var dataA, dataB archsimd.Int8x32
	var maskA, maskB uint32
	var maskBitsA, maskBitsB int
	var bitIndexA, bitIndexB int
	var outputBytesA int
	var readPos int
	var zeroI8 archsimd.Int8x32 // zero vector for sign-bit comparisons

	for pos < endPos {
		readPos = pos
		dataA = encLoad(srcP, readPos)
		dataB = encLoad(srcP, readPos+vecSize)
		pos += chunk

		// search for special chars
		cmpA = dataA.Equal(encoderSpecialLUT.PermuteOrZeroGrouped(dataA.Abs()))
		cmpB = dataB.Equal(encoderSpecialLUT.PermuteOrZeroGrouped(dataB.Abs()))

		if avx3 { // use_isa >= ISA_LEVEL_AVX3
			dataA, dataB = encodeOffsetAVX3(dataA, dataB, cmpA, cmpB)
		}

	processMasks:
		readPos = pos - chunk // recompute for current batch (needed after EOL reload)
		maskA = cmpA.ToBits()
		maskB = cmpB.ToBits()
		maskBitsA = bits.OnesCount32(maskA)
		maskBitsB = bits.OnesCount32(maskB)
		outputBytesA = maskBitsA + vecSize

		if maskBitsA|maskBitsB > 1 {
			// slow path: multiple escape characters
			m1 := maskA & 0xffff
			m3 := maskB & 0xffff
			var data1A, data2A, data1B, data2B archsimd.Uint8x32
			var signMask1A, signMask2A, signMask1B, signMask2B archsimd.Mask8x32 // not set in VBMI2 path
			var eqMaskA, eqMaskB uint64                                          // only set in VBMI2 path

			if vbmi2 { // use_isa >= ISA_LEVEL_VBMI2
				var xm1, xm2, xm3, xm4 uint32
				xm1, xm2, eqMaskA = expandMasks(maskA)
				xm3, xm4, eqMaskB = expandMasks(maskB)

				// _mm256_mask_expand_epi8 with '=' where the mask is clear. The
				// C++ moves the top half down with an extract; a lane permute
				// does the same, as the AVX2 path below does.
				data1A = expandEQ(dataA, xm1)
				data2A = expandEQ(dataA.ConcatPermute128Scalars(1, 1, dataA), xm2)
				data1B = expandEQ(dataB, xm3)
				data2B = expandEQ(dataB.ConcatPermute128Scalars(1, 1, dataB), xm4)
			} else {
				if !avx3 { // use_isa < ISA_LEVEL_AVX3
					// add +42 (or +106 for escaped chars)
					dataA = dataA.Add(broadcast106.Merge(broadcast42, cmpA))
					dataB = dataB.Add(broadcast106.Merge(broadcast42, cmpB))
				}

				m2 := (maskA >> 11) & 0x1fffe0
				m4 := (maskB >> 11) & 0x1fffe0

				// duplicate halves: data1 = both lanes contain low half, data2 = both contain high half
				data1A = dataA.ConcatPermute128Scalars(0, 0, dataA).AsUint8x32()
				data1B = dataB.ConcatPermute128Scalars(0, 0, dataB).AsUint8x32()
				data2A = dataA.ConcatPermute128Scalars(1, 1, dataA).AsUint8x32()
				data2B = dataB.ConcatPermute128Scalars(1, 1, dataB).AsUint8x32()

				shuf1A := archsimd.LoadUint8x32Array(&encoderLUT.shufExpand[m1]).AsInt8x32()
				shuf2A := archsimd.LoadUint8x32Array(&encoderLUT.shufExpand[m2>>5]).AsInt8x32()
				shuf1B := archsimd.LoadUint8x32Array(&encoderLUT.shufExpand[m3]).AsInt8x32()
				shuf2B := archsimd.LoadUint8x32Array(&encoderLUT.shufExpand[m4>>5]).AsInt8x32()

				// sign-bit masks: Less(zero) gives TRUE where byte < 0 (high bit set)
				signMask1A = shuf1A.Less(zeroI8)
				signMask2A = shuf2A.Less(zeroI8)
				signMask1B = shuf1B.Less(zeroI8)
				signMask2B = shuf2B.Less(zeroI8)

				// expand
				data1A = data1A.PermuteOrZeroGrouped(shuf1A)
				data2A = data2A.PermuteOrZeroGrouped(shuf2A)
				data1B = data1B.PermuteOrZeroGrouped(shuf1B)
				data2B = data2B.PermuteOrZeroGrouped(shuf2B)

				// add in '=' where shuf has high bit set (escape marker positions)
				data1A = broadcastEQ.AsUint8x32().Merge(data1A, signMask1A)
				data2A = broadcastEQ.AsUint8x32().Merge(data2A, signMask2A)
				data1B = broadcastEQ.AsUint8x32().Merge(data1B, signMask1B)
				data2B = broadcastEQ.AsUint8x32().Merge(data2B, signMask2B)
			}

			shuf1Len := bits.OnesCount32(m1) + 16
			shuf3Len := bits.OnesCount32(m3) + 16
			encStore(data1A, destP, wp)
			encStore(data2A, destP, wp+shuf1Len)
			encStore(data1B, destP, wp+outputBytesA)
			encStore(data2B, destP, wp+outputBytesA+shuf3Len)
			outputBytes := vecSize + outputBytesA + maskBitsB
			wp += outputBytes
			col += outputBytes

			if col >= 0 {
				// we overflowed - find correct position to revert back to
				var eqMask uint64
				shiftAmt := maskBitsB + vecSize - 1 - col
				if shiftAmt < 0 {
					if vbmi2 { // use_isa >= ISA_LEVEL_VBMI2
						eqMask = eqMaskA
					} else {
						eqMask = uint64(signMask1A.ToBits()) | (uint64(signMask2A.ToBits()) << shuf1Len)
					}
					if !vbmi2 { // use_isa < ISA_LEVEL_VBMI2
						pos += maskBitsB
					} else {
						pos -= vecSize
					}
					shiftAmt += outputBytesA
				} else {
					if vbmi2 { // use_isa >= ISA_LEVEL_VBMI2
						eqMask = eqMaskB
					} else {
						eqMask = uint64(signMask1B.ToBits()) | (uint64(signMask2B.ToBits()) << shuf3Len)
					}
				}

				// The VBMI2 eqMask has a bit set for each data byte, where the
				// AVX2 one has it set for each '=', so the two revert the
				// opposite way.
				eqMask >>= shiftAmt
				bitCount := bits.OnesCount64(eqMask)
				if vbmi2 { // use_isa >= ISA_LEVEL_VBMI2
					pos -= bitCount
					wp -= col
					if eqMask&1 != 1 {
						wp--
					} else {
						pos++
					}
				} else {
					pos += bitCount
					revert := col + int(eqMask&1)
					wp -= revert
					pos -= revert
				}

				// EOL handling + reload
				var loaded bool
				pos, col, wp, dataA, dataB, cmpA, cmpB, loaded = encodeEOLHandle[L](srcP, pos, endPos, wp, destP, lineSizeOffset)
				if !loaded {
					break
				}
				goto processMasks
			}
			continue
		}

		// fast path: at most 1 escape character per vector
		maskBitsB += vecSize

		if avx3 { // use_isa >= ISA_LEVEL_AVX3
			// Only the use_isa >= ISA_LEVEL_VBMI2 form is ported; see isa.
			// Expand with ~mask leaves a gap at the escaped byte, filled with
			// '='; the byte pushed out of the vector is stored after it.
			dataTop := dataA.GetHi()
			encStore(expandEQ(dataA, ^maskA), destP, wp)
			*(*byte)(unsafe.Add(destP, wp+vecSize)) = byte(dataTop.GetElem(15))
			wp += outputBytesA

			dataTop = dataB.GetHi()
			encStore(expandEQ(dataB, ^maskB), destP, wp)
			*(*byte)(unsafe.Add(destP, wp+vecSize)) = byte(dataTop.GetElem(15))
			wp += maskBitsB
		} else {
			bitIndexA = bits.LeadingZeros32(maskA)
			bitIndexB = bits.LeadingZeros32(maskB)

			mergeMaskA := archsimd.LoadInt8x32Array(&encoderLUT.expandMergemix[bitIndexA*2])
			mergeMaskB := archsimd.LoadInt8x32Array(&encoderLUT.expandMergemix[bitIndexB*2])

			// load shifted data (data at position -1, for insertion of '=' before the escaped byte)
			dataAShifted := encLoad(srcP, readPos-1)
			dataBShifted := encLoad(srcP, readPos+vecSize-1)

			// clear space for '=' char: dataA = dataA & ~cmpA
			dataA = dataA.AndNot(cmpA.ToInt8x32())
			// blend shifted and original data based on merge mask
			dataA = dataA.Merge(dataAShifted, mergeMaskA.Less(zeroI8))
			// add offset (42, or '=' + 64 at escape position)
			addA := archsimd.LoadInt8x32Array(&encoderLUT.expandMergemix[bitIndexA*2+1])
			dataA = dataA.Add(addA)
			encStore(dataA.AsUint8x32(), destP, wp)

			// handle the extra byte that spills past the 32-byte store
			*(*byte)(unsafe.Add(destP, wp+vecSize)) = *(*byte)(unsafe.Add(srcP, pos-1-vecSize)) + 42 + byte(64)&byte(maskA>>(vecSize-1-6))
			wp += outputBytesA

			// same for dataB
			dataB = dataB.AndNot(cmpB.ToInt8x32())
			dataB = dataB.Merge(dataBShifted, mergeMaskB.Less(zeroI8))
			dataB = dataB.Add(archsimd.LoadInt8x32Array(&encoderLUT.expandMergemix[bitIndexB*2+1]))
			encStore(dataB.AsUint8x32(), destP, wp)

			*(*byte)(unsafe.Add(destP, wp+vecSize)) = *(*byte)(unsafe.Add(srcP, pos-1)) + 42 + byte(64)&byte(maskB>>(vecSize-1-6))
			wp += maskBitsB
		}

		col += outputBytesA + maskBitsB

		if col >= 0 {
			// EOL handling for fast path
			if col > maskBitsB {
				if avx3 { // use_isa >= ISA_LEVEL_AVX3
					bitIndexA = bits.LeadingZeros32(maskA)
				}
				bitIndexA += 1 + maskBitsB
				pos += maskBitsB - vecSize
				if col == bitIndexA {
					// this is an escape character, so line will need to overflow
					wp--
				} else if col > bitIndexA {
					pos++
				}
			} else {
				if avx3 { // use_isa >= ISA_LEVEL_AVX3
					bitIndexB = bits.LeadingZeros32(maskB)
				}
				bitIndexB++
				if col == bitIndexB {
					wp--
				} else if col > bitIndexB {
					pos++
				}
			}
			pos -= col
			wp -= col

			var loaded bool
			pos, col, wp, dataA, dataB, cmpA, cmpB, loaded = encodeEOLHandle[L](srcP, pos, endPos, wp, destP, lineSizeOffset)
			if !loaded {
				break
			}
			goto processMasks
		}
	}

	return pos, wp, col + lineSize - 1
}

func encLoad(base unsafe.Pointer, off int) archsimd.Int8x32 {
	return archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(base, off))).AsInt8x32()
}

func encStore(v archsimd.Uint8x32, base unsafe.Pointer, off int) {
	v.StoreArray((*[32]uint8)(unsafe.Add(base, off)))
}

// encodeEOLHandle handles end-of-line processing and prepares next iteration.
// It writes the EOL character and reloads the next two vectors. L is the ISA
// level of the calling encodeSIMDAVX2.
func encodeEOLHandle[L isa](
	srcP unsafe.Pointer, pos, endPos, wp int, destP unsafe.Pointer, lineSizeOffset int,
) (int, int, int, archsimd.Int8x32, archsimd.Int8x32, archsimd.Mask8x32, archsimd.Mask8x32, bool) {
	const vecSize = 32
	const chunk = vecSize * 2

	// write EOL character
	eolChar := encoderLUT.eolLastChar[*(*byte)(unsafe.Add(srcP, pos))]
	*(*uint32)(unsafe.Add(destP, wp)) = eolChar
	wp += 3 + int(eolChar>>27)
	col := lineSizeOffset

	// Reload only while more than encInputOffset bytes remain, as the main
	// loop runs. Each read then ends at least a chunk before the end of src, so
	// src[pos], the last character of the line just ended, always has at least
	// a chunk of input after it.
	if pos >= endPos {
		pos++
		var zeroVec archsimd.Int8x32
		var zeroMask archsimd.Mask8x32
		return pos, col, wp, zeroVec, zeroVec, zeroMask, zeroMask, false
	}

	// load next vectors for the new line (data starts at pos+1, after the EOL char)
	dataA := encLoad(srcP, pos+1)
	dataB := encLoad(srcP, pos+1+vecSize)
	pos += chunk + 1

	// search for special chars (with first-char adjustment)
	// The first byte of a line also needs to catch tab, space, and dot,
	// so we add 88 to the first 8 bytes to saturate those indices in the LUT
	cmpA := dataA.Equal(encoderSpecialLUT.PermuteOrZeroGrouped(dataA.Abs().AddSaturated(firstCharAdj)))
	cmpB := dataB.Equal(encoderSpecialLUT.PermuteOrZeroGrouped(dataB.Abs()))

	if useISA[L]() >= isaLevelAVX3 { // use_isa >= ISA_LEVEL_AVX3
		dataA, dataB = encodeOffsetAVX3(dataA, dataB, cmpA, cmpB)
	}

	return pos, col, wp, dataA, dataB, cmpA, cmpB, true
}

// encodeOffsetAVX3 is the C++ AVX3 escape step: add 42 to the data early and
// set bit 6 (add 64) where a byte needs escaping. The C++ does the second part
// with one ternary logic instruction, data | (cmp & 64), which archsimd has no
// method for.
func encodeOffsetAVX3(dataA, dataB archsimd.Int8x32, cmpA, cmpB archsimd.Mask8x32) (archsimd.Int8x32, archsimd.Int8x32) {
	dataA = dataA.Add(broadcast42).Or(cmpA.ToInt8x32().And(broadcast64))
	dataB = dataB.Add(broadcast42).Or(cmpB.ToInt8x32().And(broadcast64))
	return dataA, dataB
}

// expandEQ is the C++ _mm256_mask_expand_epi8(_mm256_set1_epi8('='), mask,
// data): the low bytes of data spread out to the set bits of mask, with '='
// in the clear ones. Go 1.27 has no rule to fuse Merge into a merge-masked
// VPEXPANDB, so this compiles to a zeroing VPEXPANDB and a blend.
func expandEQ(data archsimd.Int8x32, mask uint32) archsimd.Uint8x32 {
	k := archsimd.Mask8x32FromBits(mask)
	return data.Expand(k).Merge(broadcastEQ, k).AsUint8x32()
}
