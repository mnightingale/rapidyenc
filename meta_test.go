package rapidyenc

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMetaValidation(t *testing.T) {
	m := Meta{}

	require.ErrorIs(t, m.validate(), errFileNameEmpty)
	m.FileName = "foobar"

	require.ErrorIs(t, m.validate(), errFileSize)
	m.FileSize = 1000

	require.ErrorIs(t, m.validate(), errPartNumber)
	m.PartNumber = 1

	require.ErrorIs(t, m.validate(), errTotalParts)
	m.TotalParts = 10

	m.Offset = -1
	require.ErrorIs(t, m.validate(), errOffset)
	m.Offset = 0

	require.ErrorIs(t, m.validate(), errPartSize)
	m.PartSize = 100

	require.NoError(t, m.validate())
}

// The yEnc headers of a decoded part describe it fully enough to encode it again.
func TestDecodedMetaEncodesAgain(t *testing.T) {
	raw := bytes.Repeat([]byte("x"), 1000)
	encoded, err := part(raw, "f.bin", 3000, 1000, 2, 3)
	require.NoError(t, err)

	response, err := NewDecoder(bytes.NewReader(encoded), WithStatusLineAlreadyRead()).Next()
	require.NoError(t, err)
	require.Equal(t, Meta{FileName: "f.bin", FileSize: 3000, PartNumber: 2, TotalParts: 3, Offset: 1000, PartSize: 1000}, response.Metadata.Meta)

	_, err = NewEncoder(io.Discard, response.Metadata.Meta)
	require.NoError(t, err)
}
