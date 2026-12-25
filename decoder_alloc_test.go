package rapidyenc

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// Response.Data is handed to the caller and keeps its capacity for the lifetime
// of the response, so anything allocated beyond the decoded length is overhead
// the caller cannot reclaim. It is sized once, from the =ypart range.
func wantCap(partSize int) int {
	return max(partSize+64, yencMinBufferSize)
}

func TestDecodeNoExcessAllocation(t *testing.T) {
	for _, size := range []int{1, 100, 1000, 5000, 100_000, 768_000} {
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

func uuArticle(raw []byte) string {
	var b strings.Builder
	b.WriteString("begin 644 test.bin\r\n")
	for i := 0; i < len(raw); i += 45 {
		b.WriteString(uuLine(raw[i:min(i+45, len(raw))]) + "\r\n")
	}
	b.WriteString("`\r\nend\r\n.\r\n")
	return b.String()
}

func TestDecodeUUWithDataFunc(t *testing.T) {
	raw := bytes.Repeat([]byte("abcdefghi"), 1000)
	for _, poolCap := range []int{0, 512, len(raw), 1 << 20} {
		calls := 0
		buf := make([]byte, 0, poolCap)
		dec := NewDecoder(strings.NewReader(uuArticle(raw)), WithStatusLineAlreadyRead(), WithDataFunc(func() []byte {
			calls++
			return buf
		}))
		response, err := dec.Next()
		require.NoError(t, err)
		require.Equal(t, FormatUU, response.Metadata.Format)
		require.Equal(t, raw, response.Data)
		require.Equal(t, 1, calls, "poolCap=%d", poolCap)
		if poolCap >= len(raw) {
			require.Same(t, &buf[:1][0], &response.Data[0], "poolCap=%d", poolCap)
		}
	}
}

func TestDecodeUUAllocationsIndependentOfLength(t *testing.T) {
	buf := make([]byte, 0, 1<<20)
	allocs := func(lines int) float64 {
		article := strings.NewReader(uuArticle(bytes.Repeat([]byte("abcdefghi"), 5*lines)))
		dec := NewDecoder(article, WithStatusLineAlreadyRead(), WithDataFunc(func() []byte { return buf }))
		return testing.AllocsPerRun(20, func() {
			_, err := article.Seek(0, io.SeekStart)
			require.NoError(t, err)
			response, err := dec.Next()
			require.NoError(t, err)
			require.Len(t, response.Data, 45*lines)
		})
	}
	require.Equal(t, allocs(10), allocs(1000))
}
