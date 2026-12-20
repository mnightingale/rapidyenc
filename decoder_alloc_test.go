package rapidyenc

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"io"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// Response.Data is handed to the caller and keeps its capacity for the lifetime
// of the response, so anything allocated beyond the decoded length is overhead
// the caller cannot reclaim. It is sized from the =ypart range, growing past
// yencMaxInitialSize only as the body arrives.
func wantCap(partSize int) int {
	return max(partSize+64, yencMinBufferSize)
}

func TestDecodeNoExcessAllocation(t *testing.T) {
	for _, size := range []int{1, 100, 1000, 5000, 100_000, 768_000, yencMaxInitialSize, 3_000_000, 9_000_000} {
		raw := bytes.Repeat([]byte("abcdefgh"), size/8+1)[:size]

		encoded, err := body(raw)
		require.NoError(t, err)

		dec := NewDecoder(encoded, WithStatusLineAlreadyRead())
		response, err := dec.Next()
		require.NoError(t, err)
		require.Equal(t, raw, response.Data)
		require.Equal(t, wantCap(size), cap(response.Data), "size=%d was grown or over-allocated", size)
	}
}

// Input regularly spans several responses, so the tail of one sits in the same
// read buffer as the whole of the next. That trailing data must not drive this
// response's buffer size.
func TestDecodeNoExcessAllocationMultipleResponses(t *testing.T) {
	sizes := []int{1000, 50_000, 300, 120_000}

	for _, bufSize := range []int{1024, 8 * 1024, 64 * 1024, 512 * 1024} {
		stream := new(bytes.Buffer)
		raws := make([][]byte, len(sizes))
		for i, size := range sizes {
			raws[i] = bytes.Repeat([]byte("abcdefgh"), size/8+1)[:size]
			encoded, err := body(raws[i])
			require.NoError(t, err)
			_, err = io.Copy(stream, encoded)
			require.NoError(t, err)
		}

		dec := NewDecoder(stream, WithStatusLineAlreadyRead(), WithBufferSize(bufSize))
		for i, size := range sizes {
			response, err := dec.Next()
			require.NoError(t, err, "bufSize=%d response=%d", bufSize, i)
			require.Equal(t, raws[i], response.Data, "bufSize=%d response=%d", bufSize, i)
			require.Equal(t, wantCap(size), cap(response.Data),
				"bufSize=%d response=%d was grown or over-allocated", bufSize, i)
		}
	}
}

// A pooled buffer that is already big enough is used as-is; one that is too
// small is replaced with an exactly sized buffer rather than a doubled one.
func TestDecodeNoExcessAllocationWithDataFunc(t *testing.T) {
	for _, poolCap := range []int{0, 512, 5000, 1 << 20} {
		pool := sync.Pool{New: func() any { return make([]byte, 0, poolCap) }}

		const size = 100_000
		raw := bytes.Repeat([]byte("abcdefgh"), size/8+1)[:size]
		encoded, err := body(raw)
		require.NoError(t, err)

		dec := NewDecoder(encoded, WithStatusLineAlreadyRead(), WithDataFunc(func() []byte {
			return pool.Get().([]byte)
		}))
		response, err := dec.Next()
		require.NoError(t, err)
		require.Equal(t, raw, response.Data)

		want := wantCap(size)
		if poolCap > want {
			want = poolCap
		}
		require.Equal(t, want, cap(response.Data), "poolCap=%d", poolCap)
	}
}

// Without =ypart the =ybegin size is ignored: a body that claims to be huge
// gets the minimum buffer, and a real body without =ypart grows to fit.
func TestDecodeSinglePartIgnoresBeginSize(t *testing.T) {
	dec := NewDecoder(bytes.NewReader([]byte("=ybegin size=99999999 name=x\r\n.\r\n")), WithStatusLineAlreadyRead())
	response, _ := dec.Next()
	require.NotNil(t, response)
	require.Equal(t, yencMinBufferSize, cap(response.Data))

	raw := bytes.Repeat([]byte("abcdefgh"), 100_000/8)
	encoded := new(bytes.Buffer)
	enc, err := NewEncoder(encoded, Meta{}, WithRaw())
	require.NoError(t, err)
	_, err = enc.Write(raw)
	require.NoError(t, err)
	require.NoError(t, enc.Close())

	stream := new(bytes.Buffer)
	fmt.Fprintf(stream, "=ybegin line=128 size=%d name=x\r\n", len(raw))
	stream.Write(encoded.Bytes())
	fmt.Fprintf(stream, "\r\n=yend size=%d crc32=%08x\r\n.\r\n", len(raw), crc32.ChecksumIEEE(raw))

	response, err = NewDecoder(stream, WithStatusLineAlreadyRead()).Next()
	require.NoError(t, err)
	require.Equal(t, raw, response.Data)
}

// A =ypart range with no body to back it allocates no more than
// yencMaxInitialSize.
func TestDecodeYpartSizeCapped(t *testing.T) {
	in := "=ybegin part=1 total=1 line=128 size=10000000 name=x\r\n=ypart begin=1 end=10000000\r\n\x8b\r\n=yend size=1 part=1\r\n.\r\n"
	response, _ := NewDecoder(bytes.NewReader([]byte(in)), WithStatusLineAlreadyRead()).Next()
	require.NotNil(t, response)
	require.Equal(t, yencMaxInitialSize, cap(response.Data))
}
