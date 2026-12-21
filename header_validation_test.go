package rapidyenc

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// yencResponse decodes a BODY response with the given yEnc header lines around a
// one byte body. The size and CRC checks fail for most headers, so the error is
// not checked.
func yencResponse(t *testing.T, begin, part string) *Response {
	t.Helper()
	wire := "222 0 <id@host>\r\n" + begin + "\r\n"
	if part != "" {
		wire += part + "\r\n"
	}
	wire += "\x8b\r\n=yend size=1\r\n.\r\n"
	response, _ := NewDecoder(strings.NewReader(wire)).Next()
	require.NotNil(t, response)
	return response
}

// =ypart begin is 1-based, so a value below 1 would place Offset before the
// start of the file. Callers use Offset to position the part in the output.
func TestYpartBounds(t *testing.T) {
	cases := []struct {
		line     string
		offset   int64
		partSize int64
	}{
		{"=ypart begin=1 end=100", 0, 100},
		{"=ypart begin=501 end=1000", 500, 500},
		{"=ypart begin=0 end=100", 0, 100},
		{"=ypart begin=-5 end=100", 0, 100},
		{"=ypart end=100", 0, 100},
		{"=ypart begin=100 end=1", 99, 0},
	}

	for _, tc := range cases {
		t.Run(tc.line, func(t *testing.T) {
			response := yencResponse(t, "=ybegin part=1 total=1 line=128 size=1000 name=x", tc.line)
			require.GreaterOrEqual(t, response.Metadata.Offset, int64(0), "offset must never be negative")
			require.Equal(t, tc.offset, response.Metadata.Offset)
			require.Equal(t, tc.partSize, response.Metadata.PartSize)
		})
	}
}

// A header size close to MaxInt64 must clamp rather than overflow the margin,
// and only the =ypart range sizes Data.
func TestExpectedSizeClamped(t *testing.T) {
	const multipart = "=ybegin part=1 total=1 line=128 size=1000 name=x"
	cases := []struct {
		begin string
		part  string
		want  int
	}{
		{multipart, "=ypart begin=1 end=100", yencMinBufferSize},
		{multipart, "=ypart begin=1 end=0", yencMinBufferSize},
		{multipart, "=ypart begin=1 end=1048576", 1<<20 + 64},
		{multipart, "=ypart begin=1 end=1099511627776", maxBodySize},
		{multipart, "=ypart begin=1 end=9223372036854775807", maxBodySize},
		{"=ybegin part=1 total=1 line=128 size=9223372036854775807 name=x", "=ypart begin=1 end=100", yencMinBufferSize},
		{"=ybegin line=128 size=1048576 name=x", "", yencMinBufferSize},
		{"=ybegin line=128 size=9223372036854775807 name=x", "", yencMinBufferSize},
	}

	for _, tc := range cases {
		t.Run(tc.begin+" "+tc.part, func(t *testing.T) {
			response := yencResponse(t, tc.begin, tc.part)
			require.Equal(t, tc.want, cap(response.Data))
		})
	}
}

// Headers routinely omit keys such as part= and pcrc32=, so a missing key must
// not allocate, and a file name the previous response also had is reused.
func TestYencHeaderParsingAllocations(t *testing.T) {
	begin := []byte("=ybegin line=128 size=-1 name=unknown.bin")
	end := []byte("=yend size=100 crc32=deadbeef")
	var response Response
	var settings decodeSettings
	var p responseParser
	allocs := testing.AllocsPerRun(1000, func() {
		p.reset(&response, &settings)
		p.processYencHeader(begin)
		p.processYencHeader(end)
	})
	require.Zero(t, allocs)
}

func TestYencHeaderFileNameChanges(t *testing.T) {
	var settings decodeSettings
	var p responseParser
	for _, name := range []string{"a.bin", "a.bin", "b.bin", "", "a.bin"} {
		var response Response
		p.reset(&response, &settings)
		p.processYencHeader([]byte("=ybegin line=128 size=1 name=" + name))
		require.Equal(t, name, response.Metadata.FileName)
	}

	var response Response
	p.reset(&response, &settings)
	p.processYencHeader([]byte("=ybegin line=128 size=1"))
	require.Empty(t, response.Metadata.FileName)
}

// =ybegin ends with name=<filename>, so attribute-like text inside the filename
// must not be parsed as part=, total=, or size=.
func TestYencBeginFilenameNotParsedAsAttributes(t *testing.T) {
	for _, name := range []string{"sample file", "sample part=1", "sample total=9 size=999 part=2"} {
		t.Run(name, func(t *testing.T) {
			wire := partArticle("=ybegin line=128 size=100 name="+name+"\r\n", 100)
			dec := NewDecoder(strings.NewReader(wire + followUp))
			resp, err := dec.Next()
			require.NoError(t, err)
			require.Equal(t, name, resp.Metadata.FileName)
			require.Zero(t, resp.Metadata.PartNumber)
			require.Zero(t, resp.Metadata.TotalParts)
			require.Equal(t, int64(100), resp.Metadata.FileSize)
			require.Len(t, resp.Data, 100)
			requireFollowUp(t, dec)
		})
	}
}
