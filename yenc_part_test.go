package rapidyenc

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func readPart(lines ...string) (part yencPart, bodyFollows bool) {
	for _, line := range lines {
		bodyFollows = part.read([]byte(line), "")
	}
	return part, bodyFollows
}

func TestYencPartFileRange(t *testing.T) {
	const multipart = "=ybegin part=2 total=3 line=128 size=1000 name=f"
	cases := []struct {
		name        string
		lines       []string
		bodyFollows bool
		want        bodyRange
	}{
		{"whole file", []string{"=ybegin line=128 size=1000 name=f"}, true, bodyRange{end: 1000}},
		{"whole file of unknown size", []string{"=ybegin line=128 size=-1 name=f"}, true, bodyRange{end: -1}},
		{"no size", []string{"=ybegin line=128 name=f"}, true, bodyRange{end: -1}},
		{"part before its =ypart", []string{multipart}, false, bodyRange{end: -1}},
		{"part", []string{multipart, "=ypart begin=501 end=600"}, true, bodyRange{start: 500, end: 600, dataSize: 100}},
		{"=ypart after =ybegin without part=", []string{"=ybegin line=128 size=1000 name=f", "=ypart begin=501 end=600"}, true, bodyRange{start: 500, end: 600, dataSize: 100}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			part, bodyFollows := readPart(tc.lines...)
			require.Equal(t, tc.bodyFollows, bodyFollows)
			require.Equal(t, tc.want, part.fileRange())
		})
	}

	invalid := map[string][]string{
		"begin below 1":     {multipart, "=ypart begin=0 end=100"},
		"end before begin":  {multipart, "=ypart begin=501 end=400"},
		"no begin":          {multipart, "=ypart end=100"},
		"no end":            {multipart, "=ypart begin=1"},
		"repeated =ybegin":  {multipart, multipart, "=ypart begin=1 end=100"},
		"repeated =ypart":   {multipart, "=ypart begin=1 end=100", "=ypart begin=1 end=100"},
		"corrected =ypart":  {multipart, "=ypart begin=0 end=100", "=ypart begin=1 end=100"},
		"=ybegin after all": {multipart, "=ypart begin=1 end=100", "=ybegin line=128 size=100 name=f"},
	}
	for name, lines := range invalid {
		t.Run(name, func(t *testing.T) {
			part, _ := readPart(lines...)
			require.NotEmpty(t, part.fileRange().invalid)
		})
	}
}

func TestYencPartCheck(t *testing.T) {
	const (
		file  = "=ybegin line=128 size=100 name=f"
		part  = "=ybegin part=1 line=128 size=1000 name=f\n=ypart begin=1 end=100"
		crc   = 0xe8b7be43
		other = 0x71beeff9
	)
	cases := []struct {
		name, lines string
		size        int64
		crc         uint32
		want        error
	}{
		{"file", file + "\n=yend size=100 crc32=e8b7be43", 100, crc, nil},
		{"part", part + "\n=yend size=100 pcrc32=e8b7be43", 100, crc, nil},
		{"part with the file's crc32 too", part + "\n=yend size=100 crc32=71beeff9 pcrc32=e8b7be43", 100, crc, nil},
		{"part with only crc32", part + "\n=yend size=100 crc32=e8b7be43", 100, crc, nil},
		{"no crc", file + "\n=yend size=100", 100, crc, nil},
		{"=yend size is not checked", file + "\n=yend size=7 crc32=e8b7be43", 100, crc, nil},
		{"unknown size", "=ybegin line=128 name=f\n=yend size=100", 55, crc, nil},
		{"last =yend counts", file + "\n=yend size=100 crc32=71beeff9\n=yend size=100 crc32=e8b7be43", 100, crc, nil},

		{"no =ybegin", "=ypart begin=1 end=100\n=yend size=100", 100, crc, ErrDataCorruption},
		{"no =yend", file, 100, crc, ErrDataCorruption},
		{"file too short", file + "\n=yend size=100", 99, crc, ErrDataCorruption},
		{"part as long as the file", part + "\n=yend size=100", 1000, crc, ErrDataCorruption},
		{"part before its =ypart", "=ybegin part=1 line=128 size=100 name=f\n=yend size=100", 0, 0, ErrDataCorruption},
		{"wrong crc", file + "\n=yend size=100 crc32=e8b7be43", 100, other, ErrCrcMismatch},
		{"wrong pcrc32", part + "\n=yend size=100 pcrc32=e8b7be43 crc32=71beeff9", 100, other, ErrCrcMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			part, _ := readPart(strings.Split(tc.lines, "\n")...)
			require.ErrorIs(t, part.check(tc.size, tc.crc), tc.want)
		})
	}
}
