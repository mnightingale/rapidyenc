package rapidyenc

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

// chunkReader returns its parts one Read at a time.
type chunkReader struct{ parts [][]byte }

func (r *chunkReader) Read(p []byte) (int, error) {
	for len(r.parts) > 0 && len(r.parts[0]) == 0 {
		r.parts = r.parts[1:]
	}
	if len(r.parts) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.parts[0])
	r.parts[0] = r.parts[0][n:]
	return n, nil
}

// followUp is a second response that must decode after the first one.
var followUp = "222 0 <b@x>\r\n=ybegin line=128 size=200 name=y\r\n" +
	strings.Repeat("\x8e", 128) + "\r\n" + strings.Repeat("\x8e", 72) + "\r\n=yend size=200\r\n.\r\n"

func requireFollowUp(t *testing.T, dec *Decoder, msgAndArgs ...any) {
	t.Helper()
	resp, err := dec.Next()
	require.NoError(t, err, msgAndArgs...)
	require.Equal(t, bytes.Repeat([]byte("d"), 200), resp.Data, msgAndArgs...)
}

// yencArticle returns a response whose body has size bytes of 'a' in
// 128-byte lines under a header that declares size=declared, followed by trailer.
func yencArticle(declared, size int, trailer string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "222 0 <c@x>\r\n=ybegin line=128 size=%d name=z\r\n", declared)
	for left := size; left > 0; left -= 128 {
		b.WriteString(strings.Repeat("\x8b", min(left, 128)) + "\r\n")
	}
	b.WriteString(trailer)
	return b.String()
}

func TestSplitReadsBodyEnd(t *testing.T) {
	// "..\x8c\x8d" is a dot-stuffed line: it decodes to 0x04, 'b', 'c'.
	const body = "=ybegin line=128 size=3 name=x\r\n..\x8c\x8d\r\n"
	cases := []struct {
		name, article string
		wantErr       error
	}{
		{"with yend", "222 0 <a@x>\r\n" + body + "=yend size=3\r\n.\r\n", nil},
		{"without yend", "222 0 <a@x>\r\n" + body + ".\r\n", ErrDataCorruption},
		{"second body", "222 0 <a@x>\r\n=ybegin line=128 size=0 name=w\r\n=yend size=0\r\n" + body + "=yend size=3\r\n.\r\n", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.article + followUp)
			decodeParts := func(desc string, parts ...[]byte) {
				dec := NewDecoder(&chunkReader{parts: parts})
				resp, err := dec.Next()
				if tc.wantErr == nil {
					require.NoError(t, err, desc)
				} else {
					require.ErrorIs(t, err, tc.wantErr, desc)
				}
				require.Equal(t, []byte{0x04, 'b', 'c'}, resp.Data, desc)
				requireFollowUp(t, dec, desc)
			}
			decodeParts("one read", raw)
			for i := 1; i < len(raw); i++ {
				decodeParts(fmt.Sprintf("split after %d", i), raw[:i], raw[i:])
			}
			for i := 1; i < len(tc.article); i++ {
				for j := i + 1; j <= len(tc.article)+4; j++ {
					decodeParts(fmt.Sprintf("split after %d and %d", i, j), raw[:i], raw[i:j], raw[j:])
				}
			}
		})
	}
}

// TestBodyLargerThanDeclared decodes bodies that outgrow the Data buffer
// sized from size=3, so the input is split into chunks near the body's end.
func TestBodyLargerThanDeclared(t *testing.T) {
	for _, trailer := range []string{".\r\n", "=yend size=3\r\n.\r\n"} {
		for size := 960; size <= 1100; size++ {
			t.Run(fmt.Sprintf("%q/%d", trailer, size), func(t *testing.T) {
				dec := NewDecoder(strings.NewReader(yencArticle(3, size, trailer) + followUp))
				resp, err := dec.Next()
				require.ErrorIs(t, err, ErrDataCorruption)
				require.Equal(t, bytes.Repeat([]byte("a"), size), resp.Data)
				requireFollowUp(t, dec)
			})
		}
	}
}

func TestBodyLargerThanMaxPartSize(t *testing.T) {
	size := maxBodySize + 1000
	dec := NewDecoder(strings.NewReader(yencArticle(3, size, "=yend size=3\r\n.\r\n") + followUp))
	resp, err := dec.Next()
	require.ErrorIs(t, err, ErrBodyTooLarge)
	require.ErrorIs(t, err, ErrDataCorruption)
	require.Empty(t, resp.Data)
	require.LessOrEqual(t, cap(resp.Data), maxBodySize)
	require.Zero(t, resp.Metadata.BytesProduced)
	requireFollowUp(t, dec)
}

func TestBodyLimitIndependentOfCapacity(t *testing.T) {
	for _, size := range []int{maxBodySize - 1, maxBodySize, maxBodySize + 1, maxBodySize + 1<<20} {
		want := bytes.Repeat([]byte("a"), size)
		wire := yencArticle(size, size, fmt.Sprintf("=yend size=%d crc32=%08x\r\n.\r\n", size, crc32.ChecksumIEEE(want)))
		for _, poolCap := range []int{0, maxBodySize, maxBodySize + 2<<20} {
			t.Run(fmt.Sprintf("size=%d/pool=%d", size, poolCap), func(t *testing.T) {
				var opts []DecoderOption
				if poolCap > 0 {
					opts = append(opts, WithDataFunc(func() []byte { return make([]byte, 0, poolCap) }))
				}
				dec := NewDecoder(strings.NewReader(wire+followUp), opts...)
				resp, err := dec.Next()
				require.NotNil(t, resp)
				if size <= maxBodySize {
					require.NoError(t, err)
					require.Len(t, resp.Data, size)
					require.True(t, bytes.Equal(want, resp.Data))
					require.Equal(t, resp.Metadata.ExpectedCRC, resp.Metadata.CRC)
				} else {
					require.ErrorIs(t, err, ErrBodyTooLarge)
					require.Empty(t, resp.Data)
					require.Zero(t, resp.Metadata.BytesProduced)
				}
				requireFollowUp(t, dec)
			})
		}
	}
}

func TestUUBodyLargerThanMaxPartSize(t *testing.T) {
	line := uuLine(bytes.Repeat([]byte("abc"), 15)) + "\r\n"
	var b strings.Builder
	b.WriteString("222 0 <uu@x>\r\nbegin 644 big.bin\r\n")
	for range maxBodySize/45 + 100 {
		b.WriteString(line)
	}
	b.WriteString("`\r\nend\r\n.\r\n")

	dec := NewDecoder(strings.NewReader(b.String() + followUp))
	resp, err := dec.Next()
	require.ErrorIs(t, err, ErrBodyTooLarge)
	require.Empty(t, resp.Data)
	require.LessOrEqual(t, cap(resp.Data), 2*maxBodySize)
	require.Zero(t, resp.Metadata.BytesProduced)
	requireFollowUp(t, dec)
}

// A body that follows another in the same response starts at the start of a
// line, like the first: an empty one ends at its =yend.
func TestEmptySecondBody(t *testing.T) {
	article := "222 0 <a@x>\r\n" +
		"=ybegin line=128 size=1 name=a\r\n\x8b\r\n=yend size=1\r\n" +
		"=ybegin line=128 size=0 name=b\r\n=yend size=0\r\n.\r\n"

	dec := NewDecoder(strings.NewReader(article + followUp))
	resp, err := dec.Next()
	require.NoError(t, err)
	require.Equal(t, []byte("a"), resp.Data)
	requireFollowUp(t, dec)
}

// Each body is checked against its own headers and trailer, and only one body in
// a response may have data. "\x8b" decodes to "a" and "\x8c" to "b".
func TestSecondBodyChecks(t *testing.T) {
	const (
		emptyBody = "=ybegin line=128 size=0 name=e\r\n=yend size=0\r\n"
		emptyCRC  = "=ybegin line=128 size=0 name=e\r\n=yend size=0 crc32=00000000\r\n"
		emptyPart = "=ybegin part=1 total=2 line=128 size=2 name=f\r\n=ypart begin=5 end=4\r\n=yend size=0 part=1\r\n"
		single    = "=ybegin line=128 size=1 name=f\r\n\x8b\r\n=yend size=1 crc32=e8b7be43\r\n"
		noSize    = "=ybegin line=128 name=f\r\n\x8b\r\n=yend size=1\r\n"
		begin1    = "=ybegin part=1 total=2 line=128 size=2 name=f\r\n"
		part1     = "=ypart begin=1 end=1\r\n"
		data1     = "\x8b\r\n=yend size=1 part=1 pcrc32=e8b7be43\r\n"
		part2     = "=ybegin part=2 total=2 line=128 size=2 name=f\r\n=ypart begin=2 end=2\r\n\x8c\r\n=yend size=1 part=2 pcrc32=71beeff9\r\n"
	)
	cases := []struct {
		name, bodies string
		want         error
		data         string
	}{
		{"empty then single", emptyBody + single, nil, "a"},
		{"empty with crc then single without", emptyCRC + "=ybegin line=128 size=1 name=f\r\n\x8b\r\n=yend size=1\r\n", nil, "a"},
		{"empty part then single", emptyPart + single, nil, "a"},
		{"empty part then single without size", emptyPart + noSize, nil, "a"},
		{"single then empty with crc", single + emptyCRC, nil, "a"},
		{"part then empty single", begin1 + part1 + data1 + emptyBody, nil, "a"},
		{"part then empty part", begin1 + part1 + data1 + emptyPart, nil, "a"},
		{"single then empty part", single + emptyPart, nil, "a"},
		{"repeated =ypart", begin1 + part1 + part1 + data1, nil, "a"},
		{"repeated =ybegin", begin1 + begin1 + part1 + data1, nil, "a"},

		{"empty then no =yend", emptyBody + "=ybegin line=128 size=1 name=f\r\n\x8b\r\n", ErrDataCorruption, "a"},
		{"no =yend then empty", "=ybegin line=128 size=1 name=f\r\n\x8b\r\n" + emptyBody, ErrDataCorruption, "a"},
		{"no =yend then =ypart", "=ybegin line=128 size=1 name=f\r\n\x8b\r\n=ypart begin=1 end=1\r\n=yend size=1\r\n", ErrDataCorruption, "a"},
		{"two parts", begin1 + part1 + data1 + part2, ErrDataCorruption, "ab"},
		{"two bodies without size", noSize + noSize, ErrDataCorruption, "aa"},
		{"=ypart without a range", "=ybegin part=1 line=128 size=3 name=f\r\n=ypart begin=1 end=3\r\n\x8b\x8b\x8b\r\n=yend size=3\r\n" +
			"=ypart \r\n\x8b\x8b\x8b\r\n=yend size=3\r\n", ErrDataCorruption, "aaaaaa"},
		{"single then missing data", single + "=ybegin line=128 size=1 name=f\r\n=yend size=1\r\n", ErrDataCorruption, "a"},
		{"empty then =ypart without =ybegin", emptyBody + "=ypart begin=1 end=1\r\n" + data1, ErrDataCorruption, "a"},
		{"part then missing data", begin1 + part1 + data1 + "=ybegin part=2 total=2 line=128 size=2 name=f\r\n=ypart begin=2 end=2\r\n=yend size=1 part=2\r\n", ErrDataCorruption, "a"},
		{"missing data then single", "=ybegin line=128 size=5 name=f\r\n=yend size=5\r\n" + single, ErrDataCorruption, "a"},

		{"bad crc then empty", "=ybegin line=128 size=1 name=f\r\n\x8b\r\n=yend size=1 crc32=deadbeef\r\n" + emptyBody, ErrCrcMismatch, "a"},
		{"bad crc then two empty", "=ybegin line=128 size=1 name=f\r\n\x8b\r\n=yend size=1 crc32=deadbeef\r\n" + emptyBody + emptyBody, ErrCrcMismatch, "a"},
		{"empty then bad crc", emptyBody + "=ybegin line=128 size=1 name=f\r\n\x8b\r\n=yend size=1 crc32=deadbeef\r\n", ErrCrcMismatch, "a"},
		{"single then empty with bad crc", single + "=ybegin line=128 size=0 name=e\r\n=yend size=0 crc32=e8b7be43\r\n", ErrCrcMismatch, "a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire := "222 0 <s@x>\r\n" + tc.bodies + ".\r\n" + followUp
			readers := map[string]io.Reader{
				"whole":    strings.NewReader(wire),
				"one byte": iotest.OneByteReader(strings.NewReader(wire)),
			}
			for name, r := range readers {
				dec := NewDecoder(r)
				resp, err := dec.Next()
				require.ErrorIs(t, err, tc.want, name)
				require.Equal(t, tc.data, string(resp.Data), name)
				if tc.want == nil {
					require.Zero(t, resp.Metadata.Offset, name)
				}
				requireFollowUp(t, dec, name)
			}
		})
	}
}

// Metadata describes the part that Data starts with, or the last part if none has
// data, and nothing from another part.
func TestMetadataDescribesPartWithData(t *testing.T) {
	const (
		begin1 = "=ybegin part=1 total=2 line=128 size=9 name=one\r\n=ypart begin=3 end=3\r\n\x8b\r\n"
		part1  = begin1 + "=yend size=1 part=1 pcrc32=e8b7be43\r\n"
		part2  = "=ybegin part=2 total=2 line=128 size=9 name=two\r\n=ypart begin=5 end=5\r\n\x8c\r\n=yend size=1 part=2 pcrc32=71beeff9\r\n"
		single = "=ybegin line=128 size=1 name=single\r\n\x8b\r\n=yend size=1 crc32=e8b7be43\r\n"
		noCRC  = "=ybegin line=128 size=1 name=single\r\n\x8b\r\n=yend size=1\r\n"
		empty  = "=ybegin line=128 size=0 name=empty\r\n=yend size=0 crc32=00000001\r\n"
	)
	one := ResponseMeta{Meta: Meta{FileName: "one", FileSize: 9, PartNumber: 1, TotalParts: 2, Offset: 2, PartSize: 1}, EndSize: 1, ExpectedCRC: 0xe8b7be43}
	two := ResponseMeta{Meta: Meta{FileName: "two", FileSize: 9, PartNumber: 2, TotalParts: 2, Offset: 4, PartSize: 1}, EndSize: 1, ExpectedCRC: 0x71beeff9}
	alone := ResponseMeta{Meta: Meta{FileName: "single", FileSize: 1, PartSize: 1}, EndSize: 1, ExpectedCRC: 0xe8b7be43}
	aloneNoCRC := ResponseMeta{Meta: alone.Meta, EndSize: 1}
	oneCut := ResponseMeta{Meta: one.Meta}

	cases := []struct {
		name, wire string
		want       ResponseMeta
	}{
		{"part", part1 + ".\r\n", one},
		{"two parts", part1 + part2 + ".\r\n", one},
		{"part, empty", part1 + empty + ".\r\n", one},
		{"part, empty part", part1 + "=ybegin line=128 size=0 name=empty\r\n=ypart begin=1 end=0\r\n=yend size=0\r\n.\r\n", one},
		{"empty, part", empty + part2 + ".\r\n", two},
		{"empty, part, empty", empty + part2 + empty + ".\r\n", two},
		{"single, empty", single + empty + ".\r\n", alone},
		{"empty, single", empty + noCRC + ".\r\n", aloneNoCRC},
		{"two empty", empty + strings.Replace(empty, "name=empty", "name=last", 1) + ".\r\n", ResponseMeta{Meta: Meta{FileName: "last"}, ExpectedCRC: 1}},
		{"part, headers of a second", part1 + "=ybegin part=2 total=2 line=128 size=9 name=two\r\n.\r\n", one},
		{"part without =yend, second part", begin1 + part2 + ".\r\n", oneCut},
		{"part, second part cut short", part1 + strings.TrimSuffix(part2, "=yend size=1 part=2 pcrc32=71beeff9\r\n"), one},
		{"part cut short", begin1, oneCut},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire := "222 0 <s@x>\r\n" + tc.wire
			for name, r := range map[string]io.Reader{
				"whole":    strings.NewReader(wire),
				"one byte": iotest.OneByteReader(strings.NewReader(wire)),
			} {
				resp, _ := NewDecoder(r).Next()
				require.NotNil(t, resp, name)
				got := ResponseMeta{Meta: resp.Metadata.Meta, EndSize: resp.Metadata.EndSize, ExpectedCRC: resp.Metadata.ExpectedCRC}
				require.Equal(t, tc.want, got, name)
			}
		})
	}
}

// Data starts with room for 1024 bytes when there is no =ypart, so after 1023
// bytes the next line's "=" has room for one decoded byte.
func TestEscapeWithOneByteOfRoom(t *testing.T) {
	head := "222 0 <e@x>\r\n=ybegin line=128 size=%d name=e\r\n" + strings.Repeat("\x8b", 1023) + "\r\n"
	cases := []struct {
		name, article string
		want          []byte
	}{
		{"escape", fmt.Sprintf(head, 1124) + "=J" + strings.Repeat("\x8b", 100) + "\r\n=yend size=1124\r\n.\r\n",
			append(append(bytes.Repeat([]byte("a"), 1023), 0xe0), bytes.Repeat([]byte("a"), 100)...)},
		{"yend", fmt.Sprintf(head, 1023) + "=yend size=1023\r\n.\r\n", bytes.Repeat([]byte("a"), 1023)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			readers := map[string]io.Reader{
				"whole":    strings.NewReader(tc.article + followUp),
				"one byte": iotest.OneByteReader(strings.NewReader(tc.article + followUp)),
			}
			for name, r := range readers {
				dec := NewDecoder(r)
				resp, err := dec.Next()
				require.NoError(t, err, name)
				require.Equal(t, tc.want, resp.Data, name)
				requireFollowUp(t, dec, name)
			}
		})
	}
}
