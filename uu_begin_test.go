package rapidyenc

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A "begin <mode> <name>" header identifies uu and carries the filename. The
// format is also recognised from the data lines alone, so a broken header only
// costs the filename - which is what made this easy to miss.
func TestUUBeginHeader(t *testing.T) {
	const dataLine = "M86%A86%A86%A86%A86%A86%A86%A86%A86%A86%A86%A86%A86%A86%A86%A"

	cases := []struct {
		header   string
		fileName string
	}{
		{"begin 644 test.bin", "test.bin"},
		{"begin 755 with space.bin", "with space.bin"},
		{"begin  644  extra spaces.bin", "extra spaces.bin"},
		{"begin 644", ""},            // no filename
		{"begin xyz bad.bin", ""},    // mode is not octal
		{"begin 899 bad.bin", ""},    // digits outside 0-7
		{"begin  ", ""},              // nothing after begin
		{"beginning of a story", ""}, // not a header at all
	}

	for _, tc := range cases {
		t.Run(tc.header, func(t *testing.T) {
			body := "222 Body follows\r\n" + tc.header + "\r\n" + dataLine + "\r\n`\r\nend\r\n.\r\n"
			dec := NewDecoder(strings.NewReader(body))
			response, err := dec.Next()
			require.NoError(t, err)
			require.Equal(t, FormatUU, response.Metadata.Format)
			require.Equal(t, tc.fileName, response.Metadata.FileName)
			require.Equal(t, bytes.Repeat([]byte("a"), 45), response.Data)
		})
	}
}

func TestUUBeginHeaderFromFile(t *testing.T) {
	f, err := os.Open("testdata/logo_full.uu")
	require.NoError(t, err)
	defer f.Close()

	w := new(bytes.Buffer)
	_, err = io.Copy(w, f)
	require.NoError(t, err)
	w.WriteString(".\r\n")

	dec := NewDecoder(w, WithStatusLineAlreadyRead())
	response, err := dec.Next()
	require.NoError(t, err)
	require.Equal(t, FormatUU, response.Metadata.Format)
	require.NotEmpty(t, response.Metadata.FileName)
}

// A 60- or 61-byte header starting with 'M' (such as Message-ID) in ARTICLE or
// HEAD responses must not be mistaken for uuencoded body data.
func TestUUDetectionIgnoresArticleAndHeadHeaders(t *testing.T) {
	for _, code := range []int{220, 221} {
		for n := 33; n <= 36; n++ {
			h := "Message-ID: <" + strings.Repeat("a", n) + "@example.net>"
			t.Run(fmt.Sprintf("%d/len=%d", code, len(h)), func(t *testing.T) {
				wire := fmt.Sprintf("%d response follows\r\n%s\r\n", code, h)
				if code == 220 {
					wire += "\r\n=ybegin line=128 size=1 name=f\r\n\x8b\r\n=yend size=1\r\n"
				}
				dec := NewDecoder(strings.NewReader(wire + ".\r\n" + followUp))
				var out bytes.Buffer
				dec.Expect("article", Sequential(&out))

				resp, err := dec.Next()
				require.NoError(t, err)
				if code == 220 {
					require.Equal(t, FormatYenc, resp.Metadata.Format)
					require.Equal(t, "a", out.String())
					require.Equal(t, []string{h, ""}, resp.Metadata.Lines)
				} else {
					require.Equal(t, FormatUnknown, resp.Metadata.Format)
					require.Empty(t, resp.Data)
					require.Equal(t, []string{h}, resp.Metadata.Lines)
				}
				requireFollowUp(t, dec)
			})
		}
	}
}
