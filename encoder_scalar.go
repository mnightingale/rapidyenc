//go:build !cgo && !(goexperiment.simd && (amd64 || arm64))

package rapidyenc

// EncodeKernel returns the name of the implementation being used for encode operations
func EncodeKernel() string {
	return "generic"
}

func encodeIncremental(lineLength int, column *int, src []byte, dest []byte, isEnd bool) []byte {
	return encodeGeneric(lineLength, column, src, dest, isEnd)
}
