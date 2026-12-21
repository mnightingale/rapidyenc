package rapidyenc

import (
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
		article string
		opts    []ExpectOption
	}{
		"begin below 1": {
			article: partArticle("=ybegin part=2 line=128 size=1000 name=f\r\n=ypart begin=0 end=100\r\n", 100),
		},
		"end before begin": {
			article: partArticle("=ybegin part=2 line=128 size=1000 name=f\r\n=ypart begin=501 end=400\r\n", 100),
		},
		"no begin or end": {
			article: partArticle("=ybegin part=2 line=128 size=1000 name=f\r\n=ypart \r\n", 100),
		},
		"range past the end of the sink": {
			article: partArticle("=ybegin part=2 line=128 size=1000 name=f\r\n=ypart begin=951 end=1050\r\n", 100),
			opts:    []ExpectOption{WithSinkEnd(1000)},
		},
		"single part larger than the sink": {
			article: partArticle("=ybegin line=128 size=100 name=f\r\n", 100),
			opts:    []ExpectOption{WithSinkEnd(50)},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sink := new(recordingWriterAt)
			dec := NewDecoder(strings.NewReader(tc.article + followUp))
			dec.Expect("request", sink, tc.opts...)

			resp, _ := dec.Next()
			require.True(t, resp.SinkFailed)
			require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
			require.Zero(t, sink.writes)
			requireFollowUp(t, dec)
		})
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
