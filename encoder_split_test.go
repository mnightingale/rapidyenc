package rapidyenc

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEncoderSplitWriteMatchesSingleWrite(t *testing.T) {
	payload := make([]byte, 600)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range payload {
		payload[i] = byte(r.IntN(200) + 20)
	}
	meta := Meta{FileName: "f", FileSize: int64(len(payload)), PartSize: int64(len(payload)), PartNumber: 1, TotalParts: 1}

	var want bytes.Buffer
	enc, err := NewEncoder(&want, meta)
	require.NoError(t, err)
	_, err = enc.Write(payload)
	require.NoError(t, err)
	require.NoError(t, enc.Close())

	for split := 1; split < len(payload); split++ {
		var got bytes.Buffer
		enc, err := NewEncoder(&got, meta)
		require.NoError(t, err)
		_, err = enc.Write(payload[:split])
		require.NoError(t, err)
		_, err = enc.Write(payload[split:])
		require.NoError(t, err)
		require.NoError(t, enc.Close())
		if !bytes.Equal(want.Bytes(), got.Bytes()) {
			t.Fatalf("split=%d: output differs from a single Write", split)
		}
	}
}
