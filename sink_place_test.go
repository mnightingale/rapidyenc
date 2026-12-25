package rapidyenc

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// recordingWriterAt records the range its writes covered.
type recordingWriterAt struct {
	writes   int
	min, max int64
}

func (w *recordingWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if w.writes == 0 || off < w.min {
		w.min = off
	}
	w.max = max(w.max, off+int64(len(p)))
	w.writes++
	return len(p), nil
}

func TestSinkPlacesPartAtItsRange(t *testing.T) {
	sink := new(recordingWriterAt)
	dec := NewDecoder(strings.NewReader(partArticle("=ybegin part=2 line=128 size=1000 name=f\r\n=ypart begin=501 end=600\r\n", 100) + followUp))
	dec.Expect("request", sink, WithSinkEnd(1000))

	resp, err := dec.Next()
	require.NoError(t, err)
	require.False(t, resp.SinkFailed)
	require.Equal(t, int64(500), sink.min)
	require.Equal(t, int64(600), sink.max)
	requireFollowUp(t, dec)
}

// Some encoders leave out part=. The =ypart range still says where the body goes.
func TestSinkPlacesPartWithoutPartNumber(t *testing.T) {
	sink := new(recordingWriterAt)
	dec := NewDecoder(strings.NewReader(partArticle("=ybegin line=128 size=1000 name=f\r\n=ypart begin=501 end=600\r\n", 100) + followUp))
	dec.Expect("request", sink, WithSinkEnd(1000))

	resp, err := dec.Next()
	require.NoError(t, err)
	require.False(t, resp.SinkFailed)
	require.Equal(t, int64(500), resp.Metadata.Offset)
	require.Equal(t, int64(500), sink.min)
	require.Equal(t, int64(600), sink.max)
	requireFollowUp(t, dec)
}

// Without part= the =ybegin size could be the body's, until a =ypart follows.
func TestSinkPlacesPartWithoutPartNumberOfLargerFile(t *testing.T) {
	sink := new(recordingWriterAt)
	dec := NewDecoder(strings.NewReader(partArticle("=ybegin line=128 size=1000 name=f\r\n=ypart begin=1 end=100\r\n", 100) + followUp))
	dec.Expect("request", sink, WithSinkEnd(500))

	resp, err := dec.Next()
	require.NoError(t, err)
	require.False(t, resp.SinkFailed)
	require.Zero(t, sink.min)
	require.Equal(t, int64(100), sink.max)
	requireFollowUp(t, dec)
}

func TestSinkRejectsUnplaceableBodies(t *testing.T) {
	cases := map[string]struct {
		headers string
		opts    []ExpectOption
	}{
		"begin below 1": {
			headers: "=ybegin part=2 line=128 size=1000 name=f\r\n=ypart begin=0 end=100\r\n",
		},
		"end before begin": {
			headers: "=ybegin part=2 line=128 size=1000 name=f\r\n=ypart begin=501 end=400\r\n",
		},
		"no begin or end": {
			headers: "=ybegin part=2 line=128 size=1000 name=f\r\n=ypart \r\n",
		},
		"no part, begin below 1": {
			headers: "=ybegin line=128 size=1000 name=f\r\n=ypart begin=0 end=100\r\n",
		},
		"no part, range past the end of the sink": {
			headers: "=ybegin line=128 size=1000 name=f\r\n=ypart begin=951 end=1050\r\n",
			opts:    []ExpectOption{WithSinkEnd(1000)},
		},
		"range past the end of the sink": {
			headers: "=ybegin part=2 line=128 size=1000 name=f\r\n=ypart begin=951 end=1050\r\n",
			opts:    []ExpectOption{WithSinkEnd(1000)},
		},
		"single part larger than the sink": {
			headers: "=ybegin line=128 size=100 name=f\r\n",
			opts:    []ExpectOption{WithSinkEnd(50)},
		},
	}

	for name, tc := range cases {
		for _, size := range []int{100, 0} {
			t.Run(fmt.Sprintf("%s/%d bytes", name, size), func(t *testing.T) {
				sink := new(recordingWriterAt)
				dec := NewDecoder(strings.NewReader(partArticle(tc.headers, size) + followUp))
				dec.Expect("request", sink, tc.opts...)

				resp, _ := dec.Next()
				require.True(t, resp.SinkFailed)
				require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
				require.Zero(t, sink.writes)
				requireFollowUp(t, dec)
			})
		}
	}
}

// A second body's headers would move it elsewhere in the sink.
func TestSinkRejectsSecondBody(t *testing.T) {
	cases := map[string]struct{ first, second string }{
		"second =ybegin": {
			first:  "=ybegin part=1 line=128 size=1000 name=f\r\n=ypart begin=1 end=100\r\n",
			second: "=ybegin part=9 line=128 size=1000 name=f\r\n=ypart begin=801 end=900\r\n",
		},
		"=ypart after a single part": {
			first:  "=ybegin line=128 size=1000 name=f\r\n",
			second: "=ypart begin=501 end=600\r\n",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			second := strings.TrimPrefix(partArticle(tc.second, 100), "222 0 <p@x>\r\n")
			article := strings.TrimSuffix(partArticle(tc.first, 100), ".\r\n") + second

			sink := new(recordingWriterAt)
			dec := NewDecoder(strings.NewReader(article + followUp))
			dec.Expect("request", sink)

			resp, _ := dec.Next()
			require.True(t, resp.SinkFailed)
			require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
			require.Equal(t, int64(100), sink.max, "nothing of the second body may be written")
			requireFollowUp(t, dec)
		})
	}
}

// The place in the sink was the first body's, even though that one was empty.
func TestSinkRejectsBodyAfterEmptyOne(t *testing.T) {
	article := "222 0 <p@x>\r\n=ybegin line=128 size=0 name=a\r\n=yend size=0\r\n" +
		"=ypart begin=2 end=2\r\n\x8c\r\n=yend size=1 pcrc32=71beeff9\r\n.\r\n"
	sink := new(recordingWriterAt)
	dec := NewDecoder(strings.NewReader(article + followUp))
	dec.Expect("request", sink)

	resp, _ := dec.Next()
	require.True(t, resp.SinkFailed)
	require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
	require.Zero(t, sink.writes)
	requireFollowUp(t, dec)
}

// A =ypart inside a body that has already started must not move it.
func TestSinkRejectsPartAfterBodyBytes(t *testing.T) {
	sink := new(recordingWriterAt)
	headers := "=ybegin line=128 size=1000 name=f\r\n" + strings.Repeat("\x8b", 100) + "\r\n=ypart begin=501 end=600\r\n"
	dec := NewDecoder(strings.NewReader(partArticle(headers, 100) + followUp))
	dec.Expect("request", sink)

	resp, _ := dec.Next()
	require.True(t, resp.SinkFailed)
	require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
	require.Equal(t, int64(100), sink.max, "nothing after the =ypart may be written")
	requireFollowUp(t, dec)
}

// Bytes past the declared range are dropped and left to the size check.
func TestSinkDropsBytesPastPartEnd(t *testing.T) {
	sink := new(recordingWriterAt)
	dec := NewDecoder(strings.NewReader(partArticle("=ybegin part=2 line=128 size=1000 name=f\r\n=ypart begin=501 end=600\r\n", 300) + followUp))
	dec.Expect("request", sink)

	resp, err := dec.Next()
	require.ErrorIs(t, err, ErrDataCorruption)
	require.False(t, resp.SinkFailed)
	require.Equal(t, int64(600), sink.max)
	requireFollowUp(t, dec)
}

func TestSequentialSinkStopsAtSinkEnd(t *testing.T) {
	var out strings.Builder
	dec := NewDecoder(strings.NewReader(partArticle("=ybegin line=128 size=-1 name=f\r\n", 300) + followUp))
	dec.Expect("request", Sequential(&out), WithSinkEnd(200))

	resp, _ := dec.Next()
	require.True(t, resp.SinkFailed)
	require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
	require.Equal(t, strings.Repeat("a", 200), out.String())
	requireFollowUp(t, dec)
}

// Only the last addressable byte is written, at its offset.
func TestSinkPlacesPartEndingAtMaxInt64(t *testing.T) {
	article := partArticle(fmt.Sprintf("=ybegin part=1 line=128 size=100 name=f\r\n=ypart begin=%d end=%d\r\n", math.MaxInt64, math.MaxInt64), 300)
	sink := new(recordingWriterAt)
	mid := len(article) / 2
	dec := NewDecoder(&chunkReader{parts: [][]byte{[]byte(article[:mid]), []byte(article[mid:] + followUp)}})
	dec.Expect("request", sink)

	resp, err := dec.Next()
	require.ErrorIs(t, err, ErrDataCorruption)
	require.False(t, resp.SinkFailed)
	require.Equal(t, 1, sink.writes)
	require.Equal(t, int64(math.MaxInt64-1), sink.min)
	require.Equal(t, int64(math.MaxInt64), sink.max)
	requireFollowUp(t, dec)
}
