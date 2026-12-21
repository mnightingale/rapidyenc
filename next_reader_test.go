package rapidyenc

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

// readerArticle is a complete BODY response, status line included.
func readerArticle(t *testing.T) ([]byte, []byte) {
	t.Helper()
	raw := bytes.Repeat([]byte("0123456789abcdef\x00\r\n=.\t "), 4000)
	encoded, err := part(raw, "file.bin", int64(len(raw)), 0, 1, 1)
	require.NoError(t, err)
	return raw, append([]byte("222 0 <id@host>\r\n"), encoded...)
}

// lastBytesErrReader returns err together with the last bytes of r.
type lastBytesErrReader struct {
	r   *bytes.Reader
	err error
}

func (l *lastBytesErrReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if l.r.Len() == 0 {
		return n, l.err
	}
	return n, err
}

func TestNextReaderShapes(t *testing.T) {
	raw, article := readerArticle(t)

	cases := []struct {
		name string
		r    func() io.Reader
	}{
		{"whole", func() io.Reader { return bytes.NewReader(article) }},
		{"one byte", func() io.Reader { return iotest.OneByteReader(bytes.NewReader(article)) }},
		{"half", func() io.Reader { return iotest.HalfReader(bytes.NewReader(article)) }},
		{"eof with data", func() io.Reader { return iotest.DataErrReader(bytes.NewReader(article)) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec := NewDecoder(tc.r())
			dec.Expect("article", nil)

			response, err := dec.Next()
			require.NoError(t, err)
			require.Equal(t, "article", response.Request)
			require.Equal(t, raw, response.Data)
		})
	}
}

// A timeout that arrives with the end of a response still finishes the response.
func TestNextTimeoutWithLastBytes(t *testing.T) {
	raw, article := readerArticle(t)

	dec := NewDecoder(&lastBytesErrReader{r: bytes.NewReader(article), err: os.ErrDeadlineExceeded})
	response, err := dec.Next()
	require.NoError(t, err)
	require.Equal(t, raw, response.Data)
}

// A timeout mid-response is returned once the bytes that came with it are decoded.
func TestNextTimeoutMidResponse(t *testing.T) {
	_, article := readerArticle(t)

	dec := NewDecoder(iotest.TimeoutReader(iotest.HalfReader(bytes.NewReader(article))))
	response, err := dec.Next()
	require.ErrorIs(t, err, iotest.ErrTimeout)
	require.NotNil(t, response)
	require.Positive(t, response.Metadata.BytesProduced)
}

type emptyReader struct{}

func (emptyReader) Read([]byte) (int, error) { return 0, nil }

func TestNextReaderWithoutProgress(t *testing.T) {
	dec := NewDecoder(emptyReader{})
	_, err := dec.Next()
	require.True(t, errors.Is(err, io.ErrNoProgress), "got %v", err)
}

type oneShotErrReader struct {
	reads int
	data  string
	err   error
}

func (r *oneShotErrReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 1 {
		return copy(p, r.data), r.err
	}
	return 0, io.EOF
}

// An error returned together with a complete response and the start of the next
// one must be retained and returned for the second response without reading again.
func TestNextPreservesReadErrorAcrossResponses(t *testing.T) {
	sentinel := errors.New("one-time read error")
	rd := &oneShotErrReader{
		data: "200 hello\r\n222 body par",
		err:  sentinel,
	}
	dec := NewDecoder(rd)
	dec.Expect("A", nil)
	dec.Expect("B", nil)

	a, err := dec.Next()
	require.NoError(t, err)
	require.Equal(t, "A", a.Request)

	b, err := dec.Next()
	require.NotNil(t, b)
	require.Equal(t, "B", b.Request)
	require.ErrorIs(t, err, sentinel)

	next, err := dec.Next()
	require.Nil(t, next)
	require.ErrorIs(t, err, sentinel)
	require.Equal(t, []any{"B"}, dec.Pending())
	require.Equal(t, 1, rd.reads)
}
