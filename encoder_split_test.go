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

// Empty writes must not flush a held trailing space or tab unescaped before Close.
func TestEncoderEmptyWriteKeepsPendingWhitespace(t *testing.T) {
	for _, last := range []byte{0xf6, 0xdf} { // encodes to ' ' and '\t'
		for _, raw := range []bool{true, false} {
			encode := func(emptyWrites int) []byte {
				var out bytes.Buffer
				meta := Meta{FileName: "f", FileSize: 2, PartSize: 2, PartNumber: 1, TotalParts: 1}
				var opts []EncoderOption
				if raw {
					opts = append(opts, WithRaw())
				}
				enc, err := NewEncoder(&out, meta, opts...)
				require.NoError(t, err)
				_, err = enc.Write([]byte{'H', last})
				require.NoError(t, err)
				for range emptyWrites {
					_, err = enc.Write(nil)
					require.NoError(t, err)
				}
				require.NoError(t, enc.Close())
				return out.Bytes()
			}
			want := encode(0)
			require.Equal(t, want, encode(1), "last=%#x raw=%v emptyWrites=1", last, raw)
			require.Equal(t, want, encode(2), "last=%#x raw=%v emptyWrites=2", last, raw)
		}
	}
}

// TestEncoderWriteEndingOnLineEnd writes data that fills a line exactly at the
// end of a Write. The line break belongs to whatever comes next, so
// Close must not leave an empty line before =yend, and the output must be the
// same as a single Write.
func TestEncoderWriteEndingOnLineEnd(t *testing.T) {
	// From the FuzzEncodeSIMDMatchesGeneric corpus: after one byte at column
	// 0, these 192 bytes, dense with bytes that need escaping, end exactly on
	// the last character of the third 96-character line.
	tail := bytes.Repeat([]byte("\xd6\xe3\xe0\x130000"), 18)
	tail = append(tail, "\xd6\xe3\xe0\x1300000\xe3\xe0\x130000\xd6\xe3\xe0\x130000\xd6\xe3\xe0\x130000\xd6\xe3\xe0\x130000\xd6\xe3\xe0\x130000"...)
	payload := append([]byte{'a'}, tail...)
	meta := Meta{FileName: "f", FileSize: int64(len(payload)), PartSize: int64(len(payload)), PartNumber: 1, TotalParts: 1}

	encode := func(writes ...[]byte) []byte {
		t.Helper()
		var out bytes.Buffer
		enc, err := NewEncoder(&out, meta, WithLineLength(96))
		require.NoError(t, err)
		for _, w := range writes {
			_, err = enc.Write(w)
			require.NoError(t, err)
		}
		require.NoError(t, enc.Close())
		return out.Bytes()
	}

	split := encode(payload[:1], payload[1:])
	require.NotContains(t, string(split), "\r\n\r\n=yend", "empty line before =yend")
	require.Equal(t, string(encode(payload)), string(split), "output differs from a single Write")
}
