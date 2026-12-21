//go:build !cgo && goexperiment.simd && (amd64 || arm64)

package rapidyenc

var (
	// encodeKernels lists the encode kernels for this architecture, best first.
	encodeKernels      = append(archEncodeKernels(), &kernel[blockEncoder]{name: "generic"})
	encodeKernelActive = chooseKernel(encodeKernels)
)

// EncodeKernel returns the name of the implementation being used for encode operations
func EncodeKernel() string {
	return encodeKernelActive.name
}

func encodeIncremental(lineSize int, colOffset *int, src []byte, dest []byte, doEnd bool) []byte {
	return encodeWith(encodeKernelActive, lineSize, colOffset, src, dest, doEnd)
}

// encodeWith encodes as encodeIncremental does, with kernel k.
func encodeWith(k *kernel[blockEncoder], lineSize int, colOffset *int, src []byte, dest []byte, doEnd bool) []byte {
	if k.blocks == nil {
		return encodeGeneric(lineSize, colOffset, src, dest, doEnd)
	}
	return encodeSIMD(lineSize, colOffset, src, dest, doEnd, k.blocks)
}

// blockEncoder is a SIMD encode kernel. It encodes as much of src into dest as
// it can in whole vectors, starting at column, and returns how many bytes it
// consumed and wrote and the column the next byte starts at.
type blockEncoder func(lineSize, column int, src, dest []byte) (consumed, written, col int)

func encodeSIMD(
	lineSize int,
	colOffset *int,
	src []byte,
	dest []byte,
	doEnd bool,
	kernel blockEncoder,
) []byte {
	length := len(src)
	if length < 1 {
		return dest[:0]
	}
	if colOffset == nil {
		colOffset = new(int)
	}
	if *colOffset < 0 {
		*colOffset = 0
	}

	if length < 12 {
		return encodeGeneric(lineSize, colOffset, src, dest, doEnd)
	}

	consumed, written, col := kernel(lineSize, *colOffset, src, dest)
	*colOffset = col

	if consumed >= length {
		// The kernels always leave a tail, so this is defensive: a kernel that
		// consumed everything would leave no tail for encodeGeneric, so apply
		// its trailing whitespace escape here
		if doEnd && written > 0 {
			if lc := dest[written-1]; lc == '\t' || lc == ' ' {
				dest[written-1] = '='
				dest[written] = lc + 64
				written++
				*colOffset = *colOffset + 1
			}
		}
		return dest[:written]
	}

	// scalar loop to process remaining bytes
	scalarOut := encodeGeneric(lineSize, colOffset, src[consumed:], dest[written:], doEnd)
	return dest[:written+len(scalarOut)]
}
