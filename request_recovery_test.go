package rapidyenc

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

// A stream that dies inside a response keeps its request recoverable through
// Pending, and the Decoder stays failed until the connection is reset.
func TestStreamErrorKeepsRequestInFlight(t *testing.T) {
	_, article := readerArticle(t)
	bodyStart := bytes.Index(article, []byte("=ypart"))
	require.Positive(t, bodyStart)

	cuts := map[string]int{
		"status line": 5,
		"headers":     bodyStart + 3,
		"body":        len(article) / 2,
		"terminator":  len(article) - 2,
	}

	for name, cut := range cuts {
		t.Run(name, func(t *testing.T) {
			dec := NewDecoder(bytes.NewReader(article[:cut]))
			dec.Expect("a", nil)
			dec.Expect("b", nil)

			response, err := dec.Next()
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.NotNil(t, response)
			require.Equal(t, "a", response.Request)
			require.Equal(t, []any{"a", "b"}, dec.Pending())
			require.Equal(t, 2, dec.Expected())

			response, err = dec.Next()
			require.Nil(t, response)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			require.Equal(t, []any{"a", "b"}, dec.Pending())

			dec.ClearExpected()
			require.Empty(t, dec.Pending())
			require.Zero(t, dec.Expected())
		})
	}
}

// A reader that ends between responses gives io.EOF and leaves the next request
// unpaired.
func TestEOFBetweenResponses(t *testing.T) {
	raw, article := readerArticle(t)

	dec := NewDecoder(bytes.NewReader(article))
	dec.Expect("a", nil)
	dec.Expect("b", nil)

	response, err := dec.Next()
	require.NoError(t, err)
	require.Equal(t, raw, response.Data)

	response, err = dec.Next()
	require.Nil(t, response)
	require.ErrorIs(t, err, io.EOF)
	require.NotErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Equal(t, []any{"b"}, dec.Pending())

	_, err = dec.Next()
	require.ErrorIs(t, err, io.EOF)
}

// A response that reaches its end answers its request even when its content is
// bad, and the next response is still decoded.
func TestResponseErrorAnswersRequest(t *testing.T) {
	raw, article := readerArticle(t)

	corrupt := bytes.Clone(article)
	data := bytes.Index(corrupt, []byte("=ypart"))
	data += bytes.Index(corrupt[data:], []byte("\r\n")) + 2
	corrupt[data] ^= 0x01

	dec := NewDecoder(bytes.NewReader(append(corrupt, article...)))
	dec.Expect("a", nil)
	dec.Expect("b", nil)

	response, err := dec.Next()
	require.ErrorIs(t, err, ErrCrcMismatch)
	require.Equal(t, "a", response.Request)
	require.Equal(t, []any{"b"}, dec.Pending())

	response, err = dec.Next()
	require.NoError(t, err)
	require.Equal(t, "b", response.Request)
	require.Equal(t, raw, response.Data)
	require.Empty(t, dec.Pending())
}
