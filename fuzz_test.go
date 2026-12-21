package rapidyenc

import (
	"bytes"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"testing"
)

// limitedReader returns at most n bytes per Read, so the decoder sees its input
// split at arbitrary points.
type limitedReader struct {
	r io.Reader
	n int
}

func (c *limitedReader) Read(p []byte) (int, error) {
	return c.r.Read(p[:min(len(p), c.n)])
}

func FuzzRoundTrip(f *testing.F) {
	f.Add([]byte("foobar"), uint8(128), uint16(4096))
	f.Add([]byte("\x00\x0a\x0d\x3d\xd6\xe0\xe3\xf6\x04"), uint8(1), uint16(1))
	f.Add(bytes.Repeat([]byte{214, 214 + '\r', 214 + '\n', '=' - 42, 214 + '\t', 214 + ' ', '.' - 42}, 40), uint8(64), uint16(7))

	f.Fuzz(func(t *testing.T, raw []byte, lineLength uint8, chunk uint16) {
		if len(raw) == 0 {
			t.Skip("the encoder rejects an empty part")
		}
		w := new(bytes.Buffer)
		enc, err := NewEncoder(w, Meta{
			FileName:   "filename",
			FileSize:   int64(len(raw)),
			PartSize:   int64(len(raw)),
			PartNumber: 1,
			TotalParts: 1,
		}, WithLineLength(int(lineLength)+1))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := enc.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
		w.WriteString(".\r\n")

		dec := NewDecoder(&limitedReader{r: w, n: int(chunk) + 1}, WithStatusLineAlreadyRead())
		resp, err := dec.Next()
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !bytes.Equal(resp.Data, raw) {
			t.Fatalf("round trip mismatch: got %d bytes, want %d", len(resp.Data), len(raw))
		}
		if want := crc32.ChecksumIEEE(raw); resp.Metadata.CRC != want {
			t.Fatalf("crc %08x, want %08x", resp.Metadata.CRC, want)
		}
	})
}

// FuzzDecoder feeds arbitrary bytes to the decoder. It must not panic, must
// stop, and must not claim to have consumed more than it was given.
func FuzzDecoder(f *testing.F) {
	f.Add([]byte("=ybegin part=1 total=1 line=128 size=6 name=filename\r\n=ypart begin=1 end=6\r\n\x90\x99\x99\x8c\x8b\x9c\r\n=yend size=6 part=1 pcrc32=9ef61f95\r\n.\r\n"), false, uint16(4096))
	f.Add([]byte("222 0 <id> body\r\n=ybegin line=128 size=3 name=x\r\n\x8b\x8c\x8d\r\n=yend size=3\r\n.\r\n"), false, uint16(3))
	f.Add([]byte("begin 644 file\r\n#86)C\r\n`\r\nend\r\n.\r\n"), true, uint16(1))
	f.Add([]byte("101 Capability list:\r\nVERSION 2\r\n.\r\n"), false, uint16(10))
	f.Add([]byte("430 No such article\r\n"), false, uint16(100))
	f.Add([]byte{}, false, uint16(0))
	if uu, err := os.ReadFile("testdata/logo_full.uu"); err == nil {
		f.Add(append(uu, ".\r\n"...), true, uint16(512))
	}

	f.Fuzz(func(t *testing.T, input []byte, statusRead bool, chunk uint16) {
		var opts []DecoderOption
		if statusRead {
			opts = append(opts, WithStatusLineAlreadyRead())
		}
		dec := NewDecoder(&limitedReader{r: bytes.NewReader(input), n: int(chunk) + 1}, opts...)

		var consumed int64
		for range len(input) + 1 {
			resp, err := dec.Next()
			if resp != nil {
				consumed += resp.Metadata.BytesConsumed
				if consumed > int64(len(input)) {
					t.Fatalf("consumed %d of %d bytes", consumed, len(input))
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					// The reader ended, between responses or inside one.
					return
				}
				// A response error leaves the stream positioned for the next one.
				continue
			}
			if consumed == int64(len(input)) {
				return
			}
		}
		t.Fatalf("decoder did not reach the end of %d bytes of input", len(input))
	})
}
