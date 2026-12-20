package rapidyenc

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDetectFormatZeroLengthUULine(t *testing.T) {
	for name, first := range map[string]string{
		"backtick": "`abc",
		"space":    " abc",
	} {
		t.Run(name, func(t *testing.T) {
			body := "222 Body follows\r\n" + first + "\r\nhello\r\n.\r\n"
			require.NotPanics(t, func() {
				_, _ = NewDecoder(strings.NewReader(body)).Next()
			})
		})
	}
}
