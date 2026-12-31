//go:build !cgo && goexperiment.simd

package rapidyenc

import (
	"math/bits"
	"simd/archsimd"
	"unsafe"
)

// archDecodeKernels are the amd64 decode kernels. As in the C++ dispatch,
// AVX-512 CPUs without VBMI2 use the AVX2 level: there is no separate AVX3
// decoder.
func archDecodeKernels() []*kernel[blockDecoder] {
	return []*kernel[blockDecoder]{
		{
			name:      "VBMI2",
			supported: func() bool { return archsimd.X86.AVX512() && archsimd.X86.AVX512VBMI2() },
			setup:     initAVX2,
			blocks:    decodeSIMDAVX2[isaVBMI2],
		},
		{
			name:      "AVX2",
			supported: archsimd.X86.AVX2,
			setup: func() {
				buildCompactLUT()
				initAVX2()
			},
			blocks: withCommonLoop(decodeAVX2Common, decodeSIMDAVX2[isaAVX2], 4),
		},
	}
}

var (
	specialLut                                                      archsimd.Int8x32
	broadcastEscapeFirst, broadcastNeg42, broadcastNeg106           archsimd.Int8x32
	broadcastDOT, broadcastEQ, broadcastCR, broadcastLF, broadcastY archsimd.Int8x32
	broadcastEQY                                                    archsimd.Int16x16
	minMask1, minMask2                                              archsimd.Int8x32
	permuteA, permuteB                                              archsimd.Int8x32
	permuteBitMask                                                  archsimd.Uint8x32
	broadcastFF                                                     archsimd.Uint8x32
	broadcastNeg64                                                  archsimd.Int8x32
)

// initAVX2 builds the vector constants used by the AVX2 kernel at every ISA
// level. Only call it when AVX2 is available: constructing the vectors below
// emits VEX-encoded instructions that fault on pre-AVX CPUs.
func initAVX2() {

	broadcastEscapeFirst = archsimd.LoadInt8x32([]int8{
		-42 - 64, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42,
		-42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42, -42,
	})

	// search for special chars
	specialLut = archsimd.LoadInt8x32([]int8{
		// lower 128‑bit lane (elements 0..15)
		'.', -1, -1, -1, -1, -1, -1, -1, -1, -1, '\n', -1, -1, '\r', '=', -1,
		// upper 128‑bit lane (elements 16..31), same pattern
		'.', -1, -1, -1, -1, -1, -1, -1, -1, -1, '\n', -1, -1, '\r', '=', -1,
	})

	minMask1 = archsimd.LoadInt8x32([]int8{
		0, '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.',
		'.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.',
	})
	minMask2 = archsimd.LoadInt8x32([]int8{
		'.', 0, '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.',
		'.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.', '.',
	})
	// with permuteBitMask, the reverse of pmovmskb: lane j takes bit j%8 of
	// mask byte j/8
	permuteA = archsimd.LoadInt8x32([]int8{
		0, 0, 0, 0, 0, 0, 0, 0,
		1, 1, 1, 1, 1, 1, 1, 1,
		2, 2, 2, 2, 2, 2, 2, 2,
		3, 3, 3, 3, 3, 3, 3, 3,
	})
	permuteB = archsimd.LoadInt8x32([]int8{
		4, 4, 4, 4, 4, 4, 4, 4,
		5, 5, 5, 5, 5, 5, 5, 5,
		6, 6, 6, 6, 6, 6, 6, 6,
		7, 7, 7, 7, 7, 7, 7, 7,
	})
	permuteBitMask = archsimd.BroadcastUint64x4(0x8040201008040201).AsUint8x32()
	broadcastDOT = archsimd.BroadcastInt8x32('.')
	broadcastEQ = archsimd.BroadcastInt8x32('=')
	broadcastNeg42 = archsimd.BroadcastInt8x32(-42)
	broadcastCR = archsimd.BroadcastInt8x32('\r')
	broadcastLF = archsimd.BroadcastInt8x32('\n')
	broadcastEQY = archsimd.BroadcastInt16x16(0x793d)
	broadcastY = archsimd.BroadcastInt8x32('y')
	broadcastNeg106 = archsimd.BroadcastInt8x32(-42 - 64)
	broadcastFF = archsimd.BroadcastUint8x32(0xff)
	broadcastNeg64 = archsimd.BroadcastInt8x32(-64)
}

// decodeSIMDAVX2 is the port of the C++ do_decode_avx2. The ISA level L is
// fixed when the code compiles; see isa.
//
// At the VBMI2 level the C++ branches on use_isa >= ISA_LEVEL_AVX3 and
// use_isa >= ISA_LEVEL_VBMI2 are taken, each marked below with its C++
// condition. The C++ AVX3 branches also switch the end-detection compares to
// mask registers (useAVX3MaskCmp). archsimd's Mask8x32 stands for both a
// compare vector and a mask register, so where the C++ only differs in which
// of the two it compares into, one Go expression serves both levels.
func decodeSIMDAVX2[L isa](dest, src []byte, escFirst uint64, nextMask uint16) (int, int, uint64, uint16) {
	if len(dest) < len(src) {
		panic("slice y is shorter than slice x")
	}

	avx3 := useISA[L]() >= isaLevelAVX3   // use_isa >= ISA_LEVEL_AVX3
	vbmi2 := useISA[L]() >= isaLevelVBMI2 // use_isa >= ISA_LEVEL_VBMI2

	// The compiler only fuses archsimd's emulated Merge and Masked forms into
	// AVX-512 masked instructions in code it knows runs on AVX-512. A check of
	// the CPU feature tells it so for everything after; at the AVX2 level vbmi2
	// is a constant false and the check is compiled out.
	if vbmi2 && !archsimd.X86.AVX512VBMI2() {
		panic("rapidyenc: VBMI2 decode kernel called on a CPU without AVX-512 VBMI2")
	}

	consumed := 0
	produced := 0

	dest = dest[:len(src)]

	var yencOffset archsimd.Int8x32
	if escFirst > 0 {
		yencOffset = broadcastEscapeFirst
	} else {
		yencOffset = broadcastNeg42
	}
	var minMask archsimd.Int8x32
	if isRaw && nextMask > 0 {
		if nextMask == 1 {
			minMask = minMask1
		} else if nextMask == 2 {
			minMask = minMask2
		} else {
			minMask = broadcastDOT
		}
	} else {
		minMask = broadcastDOT
	}

	n := len(src)

	// a \r\n. straddling the end of the consumed region is only visible from
	// out here; the loop overwrites nextMask again if it bails out early
	blocks := 0
	if n >= 68 {
		blocks = (n - 4) / 64
	}
	if !isRaw {
		nextMask = 0
	} else if blocks > 0 {
		e := 64 * blocks
		switch {
		case src[e-2] == '\r' && src[e-1] == '\n' && src[e] == '.':
			nextMask = 1
		case src[e-1] == '\r' && src[e] == '\n' && src[e+1] == '.':
			nextMask = 2
		default:
			nextMask = 0
		}
	}

	srcP := unsafe.Pointer(&src[0])
	destP := unsafe.Pointer(&dest[0])
	for ; consumed+68 <= n; consumed += 64 {
		s := unsafe.Add(srcP, consumed)
		d := unsafe.Add(destP, produced)
		oDataA := archsimd.LoadUint8x32Array((*[32]uint8)(s)).AsInt8x32()
		oDataB := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 32))).AsInt8x32()

		cmpA := oDataA.Equal(specialLut.PermuteOrZeroGrouped(oDataA.AsUint8x32().Min(minMask.AsUint8x32()).AsInt8x32()))
		cmpB := oDataB.Equal(specialLut.PermuteOrZeroGrouped(oDataB.AsUint8x32().Min(broadcastDOT.AsUint8x32()).AsInt8x32()))
		mask := uint64(cmpB.ToBits())<<32 | uint64(cmpA.ToBits())

		var dataA, dataB archsimd.Int8x32
		if avx3 { // use_isa >= ISA_LEVEL_AVX3
			dataA = oDataA.Add(yencOffset)
		}

		if mask == 0 {
			if !avx3 { // use_isa < ISA_LEVEL_AVX3
				dataA = oDataA.Add(yencOffset)
			}
			dataB = oDataB.Add(broadcastNeg42)
			dataA.AsUint8x32().StoreArray((*[32]uint8)(d))
			dataB.AsUint8x32().StoreArray((*[32]uint8)(unsafe.Add(d, 32)))
			produced += 64
			escFirst = 0
			yencOffset = broadcastNeg42
		} else {
			cmpEqA := oDataA.Equal(broadcastEQ)
			cmpEqB := oDataB.Equal(broadcastEQ)
			maskEq := uint64(cmpEqB.ToBits())<<32 | uint64(cmpEqA.ToBits())

			var match2EqA archsimd.Mask8x32
			var match2EqB archsimd.Mask8x32
			var match0CrA archsimd.Mask8x32
			var match0CrB archsimd.Mask8x32
			var match2CrXDtA archsimd.Mask8x32
			var match2CrXDtB archsimd.Mask8x32
			var partialKillDotFound uint32

			// handle \r\n. sequences
			// RFC3977 requires the first dot on a line to be stripped, due to dot-stuffing
			if (isRaw || searchEnd) && mask != maskEq {
				tmpData2A := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 2))).AsInt8x32()
				tmpData2B := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 34))).AsInt8x32()

				if searchEnd {
					match2EqA = broadcastEQ.Equal(tmpData2A)
					match2EqB = broadcastEQ.Equal(tmpData2B)
				}
				if isRaw {
					// find patterns of \r_.
					// The C++ keeps match0Cr only with mask registers; the AVX2
					// form recomputes it below to avoid register spills.
					if avx3 { // useAVX3MaskCmp: keep match0Cr for match1Nl
						match0CrA = oDataA.Equal(broadcastCR)
						match0CrB = oDataB.Equal(broadcastCR)
						match2CrXDtA = match0CrA.And(tmpData2A.Equal(broadcastDOT))
						match2CrXDtB = match0CrB.And(tmpData2B.Equal(broadcastDOT))
					} else {
						match2CrXDtA = oDataA.Equal(broadcastCR).And(tmpData2A.Equal(broadcastDOT))
						match2CrXDtB = oDataB.Equal(broadcastCR).And(tmpData2B.Equal(broadcastDOT))
					}
					partialKillDotFound = match2CrXDtA.Or(match2CrXDtB).ToBits()
				}

				var match1NlA archsimd.Mask8x32
				var match1NlB archsimd.Mask8x32

				if isRaw && partialKillDotFound > 0 {
					// merge matches for \r\n.
					if avx3 { // useAVX3MaskCmp
						match1NlA = match0CrA.And(broadcastLF.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 1))).AsInt8x32()))
						match1NlB = match0CrB.And(broadcastLF.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 33))).AsInt8x32()))
					} else {
						match1LfA := broadcastLF.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 1))).AsInt8x32())
						match1LfB := broadcastLF.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 33))).AsInt8x32())
						// force re-computing these to avoid register spills elsewhere
						match1NlA = match1LfA.And(broadcastCR.Equal(oDataA))
						match1NlB = match1LfB.And(broadcastCR.Equal(oDataB))
					}
					match2NlDotA := match2CrXDtA.And(match1NlA)
					match2NlDotB := match2CrXDtB.And(match1NlB)

					if searchEnd {
						// The C++ AVX3 branch builds tmpData4A from the
						// registers with _mm256_alignr_epi32(oDataB, oDataA, 1).
						// archsimd has no VALIGND, and its nearest, VPERMI2D,
						// needs an index vector, so both levels load it.
						tmpData4A := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 4))).AsInt8x32()
						tmpData4B := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 36))).AsInt8x32()
						// match instances of \r\n.\r\n and \r\n.=y
						match3A := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 3))).AsInt8x32()
						match3B := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 35))).AsInt8x32()
						match3CrA := broadcastCR.Equal(match3A)
						match3CrB := broadcastCR.Equal(match3B)
						match4LfA := tmpData4A.Equal(broadcastLF)
						match4LfB := tmpData4B.Equal(broadcastLF)
						match4EqYAw := tmpData4A.AsInt16x16().Equal(broadcastEQY) // =y
						match4EqYBw := tmpData4B.AsInt16x16().Equal(broadcastEQY) // =y

						var matchEnd uint32
						match3EqYA := match2EqA.And(broadcastY.Equal(match3A))
						match3EqYB := match2EqB.And(broadcastY.Equal(match3B))
						if avx3 { // useAVX3MaskCmp
							// use_isa >= ISA_LEVEL_VBMI2: merge the =y matches
							// with VPSHRDW, (match4EqY << 8) | (match3EqY >> 8).
							// The C++ AVX3-only blend isn't ported; see isa.
							match34EqYA := match3EqYA.ToInt8x32().AsInt16x16().ShiftAllRightConcatMod16(match4EqYAw.ToInt16x16(), 8).AsInt8x32()
							match34EqYB := match3EqYB.ToInt8x32().AsInt16x16().ShiftAllRightConcatMod16(match4EqYBw.ToInt16x16(), 8).AsInt8x32()
							// merge \r\n and =y matches for tmpData4:
							// _mm256_ternarylogic_epi32(match34EqY, match3Cr,
							// match4Lf, 0xF8) is (match3Cr & match4Lf) | match34EqY
							match4EndA := match34EqYA.Or(match3CrA.ToInt8x32().And(match4LfA.ToInt8x32()))
							match4EndB := match34EqYB.Or(match3CrB.ToInt8x32().And(match4LfB.ToInt8x32()))
							// merge with \r\n. and combine
							matchEnd = match2NlDotA.And(match4EndA.ToMask()).Or(match3EqYA.And(match1NlA)).
								Or(match2NlDotB.And(match4EndB.ToMask()).Or(match3EqYB.And(match1NlB))).ToBits()
						} else {
							match4EqYA := match4EqYAw.ToInt16x16().ShiftAllLeft(8).AsInt8x32().ToMask()
							match4EqYB := match4EqYBw.ToInt16x16().ShiftAllLeft(8).AsInt8x32().ToMask()
							// merge \r\n and =y matches for tmpData4
							match4EndA := match3CrA.And(match4LfA).Or(match4EqYA.Or(match3EqYA.ToInt8x32().AsInt16x16().AsUint16x16().ShiftAllRight(8).AsInt16x16().AsInt8x32().ToMask()))
							match4EndB := match3CrB.And(match4LfB).Or(match4EqYB.Or(match3EqYB.ToInt8x32().AsInt16x16().AsUint16x16().ShiftAllRight(8).AsInt16x16().AsInt8x32().ToMask()))
							// merge with \r\n.
							match4EndA = match4EndA.And(match2NlDotA)
							match4EndB = match4EndB.And(match2NlDotB)
							// match \r\n=y
							match3EndA := match3EqYA.And(match1NlA)
							match3EndB := match3EqYB.And(match1NlB)
							// combine match sequences
							matchEnd = match4EndA.Or(match3EndA).Or(match4EndB.Or(match3EndB)).ToBits()
						}

						if matchEnd > 0 {
							// terminator found
							// there's probably faster ways to do this, but reverting to scalar code should be good enough
							if isRaw {
								if *(*uint8)(s) == '.' {
									nextMask = uint16(mask) & 1
								} else if *(*uint8)(unsafe.Add(s, 1)) == '.' {
									nextMask = uint16(mask) & 2
								} else {
									nextMask = 0
								}
							} else {
								nextMask = 0
							}
							break
						}
					}
					mask |= uint64(match2NlDotA.ToBits()) << 2
					mask |= uint64(match2NlDotB.ToBits()) << 34
					if avx3 { // useAVX3MaskCmp
						minMask = broadcastDOT.Masked(archsimd.Mask8x32FromBits(^(match2NlDotB.ToBits() >> 30)))
					} else {
						switch match2NlDotB.ToBits() >> 30 {
						case 1:
							minMask = minMask1
						case 2:
							minMask = minMask2
						default:
							minMask = broadcastDOT
						}
					}
				} else if searchEnd {
					partialEndFound := false
					var match3EqYA, match3EqYB archsimd.Mask8x32
					{
						match3YA := broadcastY.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 3))).AsInt8x32())
						match3YB := broadcastY.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 35))).AsInt8x32())
						match3EqYA = match2EqA.And(match3YA)
						match3EqYB = match2EqB.And(match3YB)
						partialEndFound = match3EqYA.Or(match3EqYB).ToBits() > 0
					}
					if partialEndFound {
						endFound := false
						{
							match1LfA := broadcastLF.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 1))).AsInt8x32())
							match1LfB := broadcastLF.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 33))).AsInt8x32())
							a := match3EqYA.And(match1LfA.And(oDataA.Equal(broadcastCR)))
							b := match3EqYB.And(match1LfB.And(oDataB.Equal(broadcastCR)))
							endFound = a.Or(b).ToBits() > 0
						}
						if endFound {
							if isRaw {
								if *(*uint8)(s) == '.' {
									nextMask = uint16(mask) & 1
								} else if *(*uint8)(unsafe.Add(s, 1)) == '.' {
									nextMask = uint16(mask) & 2
								} else {
									nextMask = 0
								}
							} else {
								nextMask = 0
							}
							break
						}
					}
					if isRaw {
						minMask = broadcastDOT
					}
				} else if isRaw {
					minMask = broadcastDOT
				}
			}

			if avx3 { // use_isa >= ISA_LEVEL_AVX3
				dataB = oDataB.Add(broadcastNeg42)
			}

			maskEqShift1 := (maskEq << 1) + escFirst
			if mask&maskEqShift1 != 0 {
				maskEq = fixEqMask(maskEq, maskEqShift1)
				mask &^= escFirst
				escFirst = maskEq >> 63
				// next, eliminate anything following a `=` from the special char mask; this eliminates cases of `=\r` so that they aren't removed
				maskEq <<= 1
				mask &^= maskEq

				// unescape chars following `=`
				if avx3 { // use_isa >= ISA_LEVEL_AVX3: masked add of -64
					dataA = dataA.Add(broadcastNeg64).Merge(dataA, archsimd.Mask8x32FromBits(uint32(maskEq)))
					dataB = dataB.Add(broadcastNeg64).Merge(dataB, archsimd.Mask8x32FromBits(uint32(maskEq>>32)))
				} else {
					// convert maskEq into vector form (i.e. reverse pmovmskb)
					vMaskEqBytes := archsimd.BroadcastUint64x4(maskEq).AsUint8x32()
					vMaskEqA := vMaskEqBytes.PermuteOrZeroGrouped(permuteA).And(permuteBitMask).AsInt8x32().ToMask()
					vMaskEqB := vMaskEqBytes.PermuteOrZeroGrouped(permuteB).And(permuteBitMask).AsInt8x32().ToMask()
					dataA = oDataA.Add(broadcastNeg106.Merge(yencOffset, vMaskEqA))
					dataB = oDataB.Add(broadcastNeg106.Merge(broadcastNeg42, vMaskEqB))
				}
			} else {
				escFirst = maskEq >> 63

				if avx3 { // use_isa >= ISA_LEVEL_AVX3: masked add of -64
					dataA = dataA.Add(broadcastNeg64).Merge(dataA, archsimd.Mask8x32FromBits(uint32(maskEq<<1)))
					dataB = dataB.Add(broadcastNeg64).Merge(dataB, archsimd.Mask8x32FromBits(uint32(maskEq>>31)))
				} else {
					vecA := broadcastNeg106.Merge(
						yencOffset,
						cmpEqA.ToInt8x32().AsUint8x32().ConcatShiftBytesRightGrouped(
							cmpEqA.ToInt8x32().ConcatPermute128Scalars(2, 0, broadcastEQ).AsUint8x32(),
							15,
						).Equal(broadcastFF),
					)
					vecB := broadcastNeg106.Merge(
						broadcastNeg42,
						broadcastEQ.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 31))).AsInt8x32()),
					)
					dataA = oDataA.Add(vecA)
					dataB = oDataB.Add(vecB)
				}
			}

			// subtract 64 from first element if escFirst == 1
			if avx3 { // use_isa >= ISA_LEVEL_AVX3
				yencOffset = broadcastNeg42.Add(broadcastNeg64).Merge(broadcastNeg42, archsimd.Mask8x32FromBits(uint32(escFirst)))
			} else if escFirst > 0 {
				yencOffset = broadcastEscapeFirst
			} else {
				yencOffset = broadcastNeg42
			}

			// all that's left is to 'compress' the data (skip over masked chars)
			if vbmi2 { // use_isa >= ISA_LEVEL_VBMI2
				// COMPRESS_STORE as the C++ defines it outside Intel tuning:
				// the register form of VPCOMPRESSB and a full store, avoiding
				// the store form that is microcoded on Zen 4
				dataA.Compress(archsimd.Mask8x32FromBits(^uint32(mask))).AsUint8x32().StoreArray((*[32]uint8)(d))
				destB := unsafe.Add(d, 32-bits.OnesCount32(uint32(mask)))
				dataB.Compress(archsimd.Mask8x32FromBits(^uint32(mask >> 32))).AsUint8x32().StoreArray((*[32]uint8)(destB))
				produced += 64 - bits.OnesCount64(mask)
			} else {
				// lookup compress masks and shuffle
				dataA = dataA.PermuteOrZeroGrouped(new(archsimd.Uint8x32).
					SetLo(archsimd.LoadUint8x16Array(&compactLUT[mask&0x7fff])).
					SetHi(archsimd.LoadUint8x16Array(&compactLUT[(mask>>16)&0x7fff])).
					AsInt8x32())
				// Store lower 128 bits
				dataA.GetLo().AsUint8x16().StoreArray((*[16]uint8)(d))
				// Store upper 128 bits
				dataA.GetHi().AsUint8x16().StoreArray((*[16]uint8)(unsafe.Add(d, 16-bits.OnesCount64(mask&0xffff))))

				dataB = dataB.PermuteOrZeroGrouped(new(archsimd.Uint8x32).
					SetLo(archsimd.LoadUint8x16Array(&compactLUT[(mask>>32)&0x7fff])).
					SetHi(archsimd.LoadUint8x16Array(&compactLUT[(mask>>48)&0x7fff])).
					AsInt8x32())
				// Store lower 128 bits
				dataB.GetLo().AsUint8x16().StoreArray((*[16]uint8)(unsafe.Add(d, 32-bits.OnesCount64(mask&0xffffffff))))
				// Store upper 128 bits
				dataB.GetHi().AsUint8x16().StoreArray((*[16]uint8)(unsafe.Add(d, 48-bits.OnesCount64(mask&0xffffffffffff))))
				produced += 64 - bits.OnesCount64(mask)
			}
		}
	}
	archsimd.ClearAVXUpperBits()
	return consumed, produced, escFirst, nextMask
}

// decodeAVX2Common is the commonDecoder for AVX2.
func decodeAVX2Common(dest, src []byte, escFirst uint64) (consumed, produced int, esc uint64, stopped bool) {
	n := len(src)
	if n < 64+commonReadAhead {
		return 0, 0, escFirst, false
	}
	if len(dest) < n {
		panic("slice y is shorter than slice x")
	}

	eq, lut, dot := broadcastEQ, specialLut, broadcastDOT.AsUint8x32()
	neg42, c64 := broadcastNeg42, archsimd.BroadcastInt8x32(64)

	// the '=' matches of the vector before A
	var prevEq archsimd.Int8x32
	if escFirst > 0 {
		prevEq = broadcastFF.AsInt8x32()
	}

	srcP := unsafe.Pointer(&src[0])
	destP := unsafe.Pointer(&dest[0])
	for ; consumed+64+commonReadAhead <= n; consumed += 64 {
		s := unsafe.Add(srcP, consumed)
		d := unsafe.Add(destP, produced)
		oDataA := archsimd.LoadUint8x32Array((*[32]uint8)(s)).AsInt8x32()
		oDataB := archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 32))).AsInt8x32()

		cmpA := oDataA.Equal(lut.PermuteOrZeroGrouped(oDataA.AsUint8x32().Min(dot).AsInt8x32()))
		cmpB := oDataB.Equal(lut.PermuteOrZeroGrouped(oDataB.AsUint8x32().Min(dot).AsInt8x32()))
		mask := uint64(cmpB.ToBits())<<32 | uint64(cmpA.ToBits())

		if mask == 0 && escFirst == 0 {
			oDataA.Add(neg42).AsUint8x32().StoreArray((*[32]uint8)(d))
			oDataB.Add(neg42).AsUint8x32().StoreArray((*[32]uint8)(unsafe.Add(d, 32)))
			produced += 64
			continue
		}

		cmpEqA := oDataA.Equal(eq)
		cmpEqB := oDataB.Equal(eq)
		maskEq := uint64(cmpEqB.ToBits())<<32 | uint64(cmpEqA.ToBits())

		if hasLineEvent(s, mask^maskEq) || mask&(maskEq<<1|escFirst) != 0 {
			stopped = true
			break
		}
		escFirst = maskEq >> 63

		// add -42, or -42-64 (-42 with bit 6 cleared) after an '='
		eqA := cmpEqA.ToInt8x32()
		escA := eqA.AsUint8x32().ConcatShiftBytesRightGrouped(eqA.ConcatPermute128Scalars(3, 0, prevEq).AsUint8x32(), 15).AsInt8x32()
		escB := eq.Equal(archsimd.LoadUint8x32Array((*[32]uint8)(unsafe.Add(s, 31))).AsInt8x32()).ToInt8x32()
		dataA := oDataA.Add(neg42.Xor(escA.And(c64)))
		dataB := oDataB.Add(neg42.Xor(escB.And(c64)))
		prevEq = cmpEqB.ToInt8x32()

		n16, n32, n48, n64 := dropCounts(mask)
		dataA = dataA.PermuteOrZeroGrouped(new(archsimd.Uint8x32).
			SetLo(archsimd.LoadUint8x16Array(&compactLUT[mask&0x7fff])).
			SetHi(archsimd.LoadUint8x16Array(&compactLUT[(mask>>16)&0x7fff])).
			AsInt8x32())
		dataB = dataB.PermuteOrZeroGrouped(new(archsimd.Uint8x32).
			SetLo(archsimd.LoadUint8x16Array(&compactLUT[(mask>>32)&0x7fff])).
			SetHi(archsimd.LoadUint8x16Array(&compactLUT[(mask>>48)&0x7fff])).
			AsInt8x32())
		// each store overwrites the unused end of the one before
		dataA.AsUint8x32().StoreArray((*[32]uint8)(d))
		dataA.GetHi().AsUint8x16().StoreArray((*[16]uint8)(unsafe.Add(d, 16-n16)))
		dataB.AsUint8x32().StoreArray((*[32]uint8)(unsafe.Add(d, 32-n32)))
		dataB.GetHi().AsUint8x16().StoreArray((*[16]uint8)(unsafe.Add(d, 48-n48)))
		produced += 64 - n64
	}
	archsimd.ClearAVXUpperBits()
	return consumed, produced, escFirst, stopped
}

// resolve invalid sequences of = to deal with cases like '===='
// bit hack inspired from simdjson: https://youtu.be/wlvKAT7SZIQ?t=33m38s
func fixEqMask(mask, maskShift1 uint64) uint64 {
	// isolate the start of each consecutive bit group (e.g. 01011101 -> 01000101)
	start := mask & ^maskShift1

	// this strategy works by firstly separating groups that start on even/odd bits
	// generally, it doesn't matter which one (even/odd) we pick, but clearing even groups specifically allows the escFirst bit in maskShift1 to work
	// (this is because the start of the escFirst group is at index -1, an odd bit, but we can't clear it due to being < 0, so we just retain all odd groups instead)

	even := uint64(0x5555555555555555) // every even bit (01010101...)

	// obtain groups which start on an odd bit (clear groups that start on an even bit, but this leaves an unwanted trailing bit)
	oddGroups := mask + (start & even)

	// clear even bits in odd groups, whilst conversely preserving even bits in even groups
	// the `& mask` also conveniently gets rid of unwanted trailing bits
	return (oddGroups ^ even) & mask
}
