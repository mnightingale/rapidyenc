package rapidyenc

import (
	"bytes"
	"crypto/rand"
	"hash/crc32"
	"io"
	"math"
	randv2 "math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

type encoderCase struct {
	name     string
	input    []byte
	expected []byte
}

func TestEncoderSimple(t *testing.T) {
	cases := []encoderCase{
		{"NUL", []byte("\x00"), []byte("\x2a")},
		{"SPACE", []byte("\x20"), []byte("\x4a")},
		{"ESCAPE", []byte("\xF6"), []byte("\x3D\x60")},                // Ends with <space> so must be escaped
		{"ESCAPE_NOT_FIRST", []byte("H\xF6"), []byte("\x72\x3D\x60")}, // Ends with <space> and not the first column, so must be escaped
		{"Hello World", []byte("Hello World"), []byte("\x72\x8F\x96\x96\x99\x4A\x81\x99\x9C\x96\x8E")},
		{"3DD4", []byte("\x3D\xD4"), []byte("\x67\xFE")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := bytes.NewReader(tc.input)

			encoded := new(bytes.Buffer)
			w, err := NewEncoder(encoded, Meta{
				FileName:   "filename",
				FileSize:   int64(len(tc.input)),
				PartSize:   int64(len(tc.input)),
				PartNumber: 1,
				TotalParts: 1,
			})
			require.NoError(t, err)
			_, err = io.Copy(w, input)
			require.NoError(t, err)
			err = w.Close()
			require.NoError(t, err)

			// Check contains the expected encoded value
			require.Contains(t, string(encoded.Bytes()), string(slices.Concat([]byte("\r\n"), tc.expected, []byte("\r\n"))))

			// Decoder reads until NNTP ".\r\n"
			encoded.WriteString(".\r\n")

			// Check that we can decode it back again
			dec := NewDecoder(encoded, WithStatusLineAlreadyRead())
			response, err := dec.Next()
			require.NoError(t, err)
			require.Equal(t, tc.input, response.Data)
			require.Equal(t, int64(len(tc.input)), response.Metadata.PartSize)
			require.Equal(t, crc32.ChecksumIEEE(tc.input), response.Metadata.CRC)
			require.Equal(t, int64(len(tc.input)), response.Metadata.End())
		})
	}
}

func TestEncoder(t *testing.T) {
	raw := make([]byte, 1024*1024)
	_, err := randv2.NewChaCha8([32]byte(bytes.Repeat([]byte{0xBA, 0xAD, 0xF0, 0x0D}, 8))).Read(raw)
	require.NoError(t, err)

	encoded := new(bytes.Buffer)
	w, err := NewEncoder(encoded, Meta{
		FileName:   "filename",
		FileSize:   int64(len(raw)),
		PartSize:   int64(len(raw)),
		PartNumber: 1,
		TotalParts: 1,
	})
	require.NoError(t, err)
	_, err = io.Copy(w, bytes.NewReader(raw))
	require.NoError(t, err)
	err = w.Close()
	require.NoError(t, err)

	require.Equal(t, uint32(0xa623f24e), w.crc)

	// Decoder reads until NNTP ".\r\n"
	encoded.WriteString(".\r\n")

	// Check that we can decode it back again
	dec := NewDecoder(encoded, WithStatusLineAlreadyRead())
	response, err := dec.Next()
	require.NoError(t, err)
	require.Equal(t, raw, response.Data)
}

func TestEncoderResetRestoresLinePosition(t *testing.T) {
	firstMeta := Meta{
		FileName: "first.bin", FileSize: 1, PartSize: 1,
		PartNumber: 1, TotalParts: 1,
	}
	secondMeta := Meta{
		FileName: "second.bin", FileSize: 128, PartSize: 128,
		PartNumber: 1, TotalParts: 1,
	}

	var discarded bytes.Buffer
	enc, err := NewEncoder(&discarded, firstMeta)
	require.NoError(t, err)
	_, err = enc.Write([]byte{0})
	require.NoError(t, err)
	require.NoError(t, enc.Close())

	payload := make([]byte, secondMeta.PartSize)
	var reused bytes.Buffer
	require.NoError(t, enc.Reset(&reused, secondMeta))
	_, err = enc.Write(payload)
	require.NoError(t, err)
	require.NoError(t, enc.Close())

	var fresh bytes.Buffer
	freshEnc, err := NewEncoder(&fresh, secondMeta)
	require.NoError(t, err)
	_, err = freshEnc.Write(payload)
	require.NoError(t, err)
	require.NoError(t, freshEnc.Close())

	require.Equal(t, fresh.Bytes(), reused.Bytes())
}

func TestEncoderRejectsLineLength(t *testing.T) {
	lengths := []int{math.MinInt, -128, -1, 0}
	if strconv.IntSize == 64 {
		tooLong := int64(math.MaxInt32) + 1
		lengths = append(lengths, int(tooLong), int(2*tooLong), math.MaxInt)
	}
	meta := Meta{FileName: "f", FileSize: 1, PartSize: 1, PartNumber: 1, TotalParts: 1}

	for _, lineLength := range lengths {
		for _, opts := range [][]EncoderOption{
			{WithLineLength(lineLength)},
			{WithLineLength(lineLength), WithRaw()},
		} {
			enc, err := NewEncoder(io.Discard, meta, opts...)
			require.ErrorIs(t, err, errLineLength, "lineLength=%d", lineLength)
			require.Nil(t, enc)
		}
	}
}

func TestEncoderLineLengthLimits(t *testing.T) {
	payload := bytes.Repeat([]byte{214, 214 + '\r', 'a', '=' - 42, 214 + ' ', '.' - 42}, 100)
	meta := Meta{
		FileName: "f", FileSize: int64(len(payload)), PartSize: int64(len(payload)),
		PartNumber: 1, TotalParts: 1,
	}

	for _, lineLength := range []int{1, 2, math.MaxInt32} {
		var encoded bytes.Buffer
		enc, err := NewEncoder(&encoded, meta, WithLineLength(lineLength))
		require.NoError(t, err)
		_, err = enc.Write(payload)
		require.NoError(t, err)
		require.NoError(t, enc.Close())
		require.Contains(t, encoded.String(), " line="+strconv.Itoa(lineLength)+" ")
		encoded.WriteString(".\r\n")

		response, err := NewDecoder(&encoded, WithStatusLineAlreadyRead()).Next()
		require.NoError(t, err)
		require.Equal(t, payload, response.Data, "lineLength=%d", lineLength)
	}
}

func TestZeroEncoderReset(t *testing.T) {
	var enc Encoder
	meta := Meta{FileName: "f", FileSize: 1, PartSize: 1, PartNumber: 1, TotalParts: 1}
	require.ErrorIs(t, enc.Reset(io.Discard, meta), errLineLength)
	_, err := enc.Write([]byte("a"))
	require.ErrorIs(t, err, errWriterNil)
}

func TestEncoderReadFromMatchesWrite(t *testing.T) {
	for _, size := range []int{1, 127, 128, 32*1024 - 1, 32 * 1024, 100_000} {
		payload := make([]byte, size)
		_, err := rand.Read(payload)
		require.NoError(t, err)
		meta := Meta{
			FileName:   "filename",
			FileSize:   int64(size),
			PartSize:   int64(size),
			PartNumber: 1,
			TotalParts: 1,
		}

		var written bytes.Buffer
		enc, err := NewEncoder(&written, meta)
		require.NoError(t, err)
		_, err = enc.Write(payload)
		require.NoError(t, err)
		require.NoError(t, enc.Close())

		var read bytes.Buffer
		enc, err = NewEncoder(&read, meta)
		require.NoError(t, err)
		n, err := io.Copy(enc, struct{ io.Reader }{bytes.NewReader(payload)})
		require.NoError(t, err)
		require.Equal(t, int64(size), n)
		require.NoError(t, enc.Close())

		require.Equal(t, written.Bytes(), read.Bytes(), "size=%d", size)
	}
}

func TestEncoderReadFromNoAllocs(t *testing.T) {
	payload := make([]byte, 256*1024)
	src := bytes.NewReader(payload)
	r := io.Reader(struct{ io.Reader }{src})
	meta := Meta{
		FileName:   "filename",
		FileSize:   int64(len(payload)),
		PartSize:   int64(len(payload)),
		PartNumber: 1,
		TotalParts: 1,
	}
	enc, err := NewEncoder(io.Discard, meta)
	require.NoError(t, err)

	run := func() {
		src.Reset(payload)
		_ = enc.Reset(io.Discard, meta)
		_, _ = io.Copy(enc, r)
		_ = enc.Close()
	}
	run()

	require.Zero(t, testing.AllocsPerRun(10, run))
}

func BenchmarkEncoder(b *testing.B) {
	raw := make([]byte, 1024*1024)
	_, err := rand.Read(raw)
	require.NoError(b, err)

	// A bytes.Reader would be copied with WriteTo, handing the encoder the
	// whole payload in one Write. Hide it so io.Copy uses its own buffer, as
	// it would when streaming from a file or a connection.
	src := bytes.NewReader(raw)
	r := io.Reader(struct{ io.Reader }{src})

	meta := Meta{
		FileName:   "filename",
		FileSize:   int64(len(raw)),
		PartSize:   int64(len(raw)),
		PartNumber: 1,
		TotalParts: 1,
	}

	enc, err := NewEncoder(io.Discard, meta)
	require.NoError(b, err)

	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for b.Loop() {
		_, err = io.Copy(enc, r)
		require.NoError(b, err)
		err = enc.Close()
		require.NoError(b, err)
		_, err = src.Seek(0, io.SeekStart)
		require.NoError(b, err)
		enc.Reset(io.Discard, meta)
	}
}
