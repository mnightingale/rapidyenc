//go:build !cgo && !(goexperiment.simd && (amd64 || arm64))

package rapidyenc

// DecodeKernel returns the name of the implementation being used for decode operations
func DecodeKernel() string {
	return "generic"
}

func decodeIncremental(dst, src []byte, state State) (int, []byte, State, End, error) {
	return decodeGeneric(dst, src, state)
}
