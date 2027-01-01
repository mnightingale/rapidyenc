// Package e2e exercises the public decoder against an independent yEnc
// encoder and a loopback NNTP server. Run go test ./... from this directory.
package e2e

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-while/nntp-testkit/fakeserver"
	"github.com/go-while/nntp-testkit/yenc"
	"github.com/mnightingale/rapidyenc"
)

type session struct {
	conn net.Conn
	dec  *rapidyenc.Decoder
}

// The same decoder owns every reply, including any bytes read ahead.
func connect(t *testing.T, posts [][]string, faults fakeserver.Faults, opts ...rapidyenc.DecoderOption) session {
	t.Helper()
	st := fakeserver.NewStore()
	st.AddGroup("test.binary", "test articles")
	for _, body := range posts {
		st.AddArticle("test.binary", fakeserver.Article{Body: body})
	}
	s := fakeserver.New(t, fakeserver.Options{Store: st, Faults: faults})
	conn, err := net.DialTimeout("tcp", s.Addr(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	c := session{conn, rapidyenc.NewDecoder(conn, opts...)}
	c.next(t, 200, nil)
	c.send(t, "GROUP test.binary")
	c.next(t, 211, nil)
	return c
}

func (c session) send(t *testing.T, cmd string) {
	t.Helper()
	if _, err := io.WriteString(c.conn, cmd+"\r\n"); err != nil {
		t.Fatal(err)
	}
}

func (c session) next(t *testing.T, code int, want error) *rapidyenc.Response {
	t.Helper()
	r, err := c.dec.Next()
	if !errors.Is(err, want) || r == nil {
		t.Fatalf("Next: response present=%t, err=%v, want response and %v", r != nil, err, want)
	}
	if r.Metadata.StatusCode != code {
		t.Fatalf("status %q, want %d", r.Metadata.Message, code)
	}
	return r
}

func (c session) body(t *testing.T, n int, want error) *rapidyenc.Response {
	t.Helper()
	c.send(t, fmt.Sprintf("BODY %d", n))
	return c.next(t, 222, want)
}

func checkData(t *testing.T, r *rapidyenc.Response, data []byte) {
	t.Helper()
	m := r.Metadata
	crc := crc32.ChecksumIEEE(data)
	if !bytes.Equal(r.Data, data) || m.Format != rapidyenc.FormatYenc ||
		m.BytesProduced != int64(len(data)) || m.CRC != crc || m.ExpectedCRC != crc {
		t.Fatalf("got %d bytes, metadata %+v, want %d bytes and CRC %08x", len(r.Data), m, len(data), crc)
	}
}

func TestNNTPFetch(t *testing.T) {
	t.Logf("decoder=%s encoder=%s", rapidyenc.DecodeKernel(), rapidyenc.EncodeKernel())
	for _, tc := range []struct {
		profile yenc.Profile
		size    int
		line    int
	}{
		{yenc.Plain, 4097, 128},
		{yenc.Escapes, 8191, 63},
		{yenc.Edges, 32769, 64},
		{yenc.Random, 750000, 128},
	} {
		t.Run(fmt.Sprint(tc.profile), func(t *testing.T) {
			data := yenc.Data(tc.profile, tc.size, 7)
			lines := yenc.Encode("sample.bin", data, yenc.Options{Line: tc.line, RawDots: true, RawSpaces: true})
			c := connect(t, [][]string{lines}, fakeserver.Faults{})
			r := c.body(t, 1, nil)
			checkData(t, r, data)
			if r.Metadata.FileName != "sample.bin" || r.Metadata.FileSize != int64(tc.size) {
				t.Fatalf("wrong file metadata: %+v", r.Metadata)
			}
		})
	}
}

func TestNNTPMultipart(t *testing.T) {
	const size = 16385
	data := yenc.Data(yenc.Edges, 3*size+17, 8)
	parts := yenc.EncodeParts("parts.bin", data, size, yenc.Options{RawDots: true})
	c := connect(t, parts, fakeserver.Faults{})
	got := make([]byte, len(data))
	for i := range parts {
		r := c.body(t, i+1, nil)
		m := r.Metadata
		start, end := i*size, min((i+1)*size, len(data))
		if m.PartNumber != int64(i+1) || m.TotalParts != int64(len(parts)) ||
			m.Begin() != int64(start+1) || m.End() != int64(end) || m.FileSize != int64(len(data)) {
			t.Fatalf("part %d: %+v", i+1, m)
		}
		checkData(t, r, data[start:end])
		copy(got[m.Offset:], r.Data)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("assembled file differs")
	}
}

func TestNNTPConnectionReuse(t *testing.T) {
	data := bytes.Repeat([]byte("a"), 1023)
	next := yenc.Data(yenc.Random, 4097, 42)
	good := yenc.Encode("ok.bin", next, yenc.Options{})
	// The 1023-byte body leaves one byte in the minimum 1024-byte output buffer.
	oversized := yenc.Encode("large.bin", data, yenc.Options{})
	oversized[0] = strings.Replace(oversized[0], "size=1023 ", "size=3 ", 1)
	posts := [][]string{good, yenc.Encode("crc.bin", data, yenc.Options{BadCRC: true}),
		oversized, yenc.Encode("short.bin", data, yenc.Options{NoEnd: true})}
	c := connect(t, posts, fakeserver.Faults{})
	for i, want := range []error{rapidyenc.ErrCrcMismatch, rapidyenc.ErrDataCorruption, rapidyenc.ErrDataCorruption} {
		t.Logf("BODY %d, then a valid BODY 1", i+2)
		r := c.body(t, i+2, want)
		if !bytes.Equal(r.Data, data) {
			t.Fatalf("BODY %d: unexpected data on error", i+2)
		}
		checkData(t, c.body(t, 1, nil), next)
	}
}

func TestNNTPPipeline(t *testing.T) {
	var posts [][]string
	var data [][]byte
	for i, size := range []int{63, 64, 65, 32769} {
		b := yenc.Data(yenc.Random, size, uint64(i))
		data = append(data, b)
		posts = append(posts, yenc.Encode("p.bin", b, yenc.Options{}))
	}
	for _, size := range []int{1024, 32768} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			c := connect(t, posts, fakeserver.Faults{}, rapidyenc.WithBufferSize(size))
			c.send(t, "BODY 1\r\nBODY 2\r\nBODY 3\r\nBODY 4")
			for _, b := range data {
				checkData(t, c.next(t, 222, nil), b)
			}
		})
	}
}

func TestNNTPCutOff(t *testing.T) {
	data := yenc.Data(yenc.Random, 8192, 9)
	lines := yenc.Encode("x.bin", data, yenc.Options{})
	// DropInMultiline counts the status line and =ybegin before the data.
	const bodyLines = 3
	c := connect(t, [][]string{lines}, fakeserver.Faults{DropInMultiline: map[string]int{"BODY": 2 + bodyLines}})
	c.send(t, "BODY 1")
	r := c.next(t, 222, io.ErrUnexpectedEOF)

	// Each escape adds one byte to the encoded line.
	want := 0
	for _, line := range lines[1 : 1+bodyLines] {
		want += len(line) - strings.Count(line, "=")
	}
	if !bytes.Equal(r.Data, data[:want]) || r.Metadata.BytesProduced != int64(want) {
		t.Fatalf("partial body: got %d bytes, metadata %+v, want %d bytes", len(r.Data), r.Metadata, want)
	}
	if r, err := c.dec.Next(); r != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("response present=%t, err=%v, want nil and unexpected EOF on the next call", r != nil, err)
	}
}

func TestNNTPCorpus(t *testing.T) {
	for _, tc := range yenc.Corpus() {
		t.Run(tc.Name, func(t *testing.T) {
			c := connect(t, [][]string{tc.Lines}, fakeserver.Faults{})
			var want error
			switch tc.Name {
			case "bad-crc32":
				want = rapidyenc.ErrCrcMismatch
			case "no-yend":
				want = rapidyenc.ErrDataCorruption
			case "bad-size":
				// Only the trailer is wrong. The decoder currently exposes this
				// through EndSize. A corruption error is also a valid outcome.
				c.send(t, "BODY 1")
				r, err := c.dec.Next()
				if r == nil || r.Metadata.StatusCode != 222 || (err != nil && !errors.Is(err, rapidyenc.ErrDataCorruption)) {
					t.Fatalf("bad-size: expected a BODY response, got err=%v", err)
				}
				m := r.Metadata
				if err == nil && (m.EndSize != m.BytesProduced+1 || m.FileSize != m.BytesProduced || m.BytesProduced != int64(len(r.Data))) {
					t.Fatalf("unexpected sizes: %+v", m)
				}
				return
			default:
				if tc.Want != fakeserver.WantAccept {
					t.Fatalf("missing expectation for %s", tc.Name)
				}
			}
			r := c.body(t, 1, want)
			if want == nil {
				checkData(t, r, tc.Data)
			}
		})
	}
}
