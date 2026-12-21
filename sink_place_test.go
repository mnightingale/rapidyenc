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
	first := partArticle("=ybegin part=1 line=128 size=1000 name=f\r\n=ypart begin=1 end=100\r\n", 100)
	second := strings.TrimPrefix(partArticle("=ybegin part=9 line=128 size=1000 name=f\r\n=ypart begin=801 end=900\r\n", 100), "222 0 <p@x>\r\n")
	article := strings.TrimSuffix(first, ".\r\n") + second

	sink := new(recordingWriterAt)
	dec := NewDecoder(strings.NewReader(article + followUp))
	dec.Expect("request", sink)

	resp, _ := dec.Next()
	require.True(t, resp.SinkFailed)
	require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
	require.Equal(t, int64(100), sink.max, "nothing of the second body may be written")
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

// A single-part =ybegin fixes the sink at offset 0; a following =ypart must not
// write at offset 0 while Metadata reports the =ypart offset.
func TestSinkRejectsConflictingYpartAfterSinglePartBegin(t *testing.T) {
	t.Run("missing part attribute", func(t *testing.T) {
		sink := new(recordingWriterAt)
		article := partArticle("=ybegin line=128 size=1000 name=f\r\n=ypart begin=501 end=600\r\n", 100)
		dec := NewDecoder(strings.NewReader(article + followUp))
		dec.Expect("request", sink, WithSinkEnd(1000))

		resp, err := dec.Next()
		require.NoError(t, err)
		require.True(t, resp.SinkFailed)
		require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
		require.Zero(t, sink.writes)
		requireFollowUp(t, dec)
	})

	t.Run("second body after yend", func(t *testing.T) {
		first := partArticle("=ybegin line=128 size=100 name=f\r\n", 100)
		second := strings.TrimPrefix(partArticle("=ypart begin=501 end=600\r\n", 100), "222 0 <p@x>\r\n")
		article := strings.TrimSuffix(first, ".\r\n") + second

		sink := new(recordingWriterAt)
		dec := NewDecoder(strings.NewReader(article + followUp))
		dec.Expect("request", sink, WithSinkEnd(1000))

		resp, _ := dec.Next()
		require.True(t, resp.SinkFailed)
		require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
		require.Equal(t, int64(100), sink.max, "nothing of the second body may be written")
		requireFollowUp(t, dec)
	})
}

type checkedWriterAt struct {
	t       *testing.T
	written int64
}

func (w *checkedWriterAt) WriteAt(p []byte, off int64) (int, error) {
	require.GreaterOrEqual(w.t, off, int64(0), "WriteAt must not receive a negative offset")
	w.written += int64(len(p))
	return len(p), nil
}

// A part whose range ends at math.MaxInt64 must not overflow the sink bounds
// check, write past PartSize, or wrap the next chunk's offset negative.
func TestSinkBoundsCheckNoInt64Overflow(t *testing.T) {
	article := partArticle(fmt.Sprintf("=ybegin part=1 line=128 size=100 name=f\r\n=ypart begin=%d end=%d\r\n", math.MaxInt64, math.MaxInt64), 300)
	sink := &checkedWriterAt{t: t}
	// Split across two reads so a second chunk would wrap pos negative without the guard.
	mid := len(article) / 2
	dec := NewDecoder(&chunkReader{parts: [][]byte{[]byte(article[:mid]), []byte(article[mid:] + followUp)}})
	dec.Expect("request", sink)

	resp, err := dec.Next()
	require.ErrorIs(t, err, ErrDataCorruption)
	require.False(t, resp.SinkFailed)
	require.Equal(t, int64(1), sink.written)
	requireFollowUp(t, dec)
}
