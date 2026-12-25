package rapidyenc

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"unicode"
)

// responseParser turns the bytes of one response into a Response: it follows the
// status line, headers and body, gives the body destination the range in the
// headers, and checks the response once it ends.
type responseParser struct {
	r            *Response
	settings     *decodeSettings
	dest         bodyDestination
	bodyStart    int64 // dest.produced when the current yEnc body started
	bodyErr      error // what was wrong with an earlier yEnc body
	yenc         bodyDecoder
	eof          bool
	body         bool
	hasPart      bool
	hasBegin     bool
	hasEnd       bool
	hasCrc       bool
	hasEmptyLine bool   // for article requests has the empty line separating headers and body been seen
	fileName     string // the last =ybegin name, kept across responses
}

// reset starts parsing a new response into r.
func (p *responseParser) reset(r *Response, settings *decodeSettings) {
	*p = responseParser{r: r, settings: settings, dest: bodyDestination{settings: settings}, fileName: p.fileName}
}

// feed consumes raw NNTP protocol bytes from buf, giving any decoded payload bytes to p.dest.
func (p *responseParser) feed(buf []byte) (consumed int, done bool, err error) {
	n, err := p.decode(buf)
	p.r.Metadata.BytesConsumed += int64(n)

	if err != nil {
		return n, false, err
	}
	if p.eof {
		p.dest.endBody()
		return n, true, p.metaError()
	}
	return n, false, nil
}

func (p *responseParser) metaError() error {
	if p.dest.oversized {
		return fmt.Errorf("[rapidyenc] body larger than %d bytes discarded: %w", maxBodySize, ErrBodyTooLarge)
	}
	if p.r.Metadata.Format == FormatYenc {
		if p.bodyErr != nil {
			return p.bodyErr
		}
		return p.checkBody()
	}
	return nil
}

// checkBody checks the current yEnc body against its own headers and trailer.
func (p *responseParser) checkBody() error {
	if !p.hasBegin {
		return fmt.Errorf("[rapidyenc] end of article without finding \"=ybegin\" header: %w", ErrDataMissing)
	}
	if !p.hasEnd {
		return fmt.Errorf("[rapidyenc] yEnc body without a \"=yend\" trailer: %w", ErrDataCorruption)
	}
	size := p.dest.produced - p.bodyStart
	if p.bodyStart > 0 && (size > 0 || p.hasPart) {
		// Data may hold only one body, and Offset and PartSize have to stay its own
		return fmt.Errorf("[rapidyenc] a second body in one response: %w", ErrDataCorruption)
	}
	if (!p.hasPart && p.r.Metadata.FileSize > 0 && p.r.Metadata.FileSize != size) || (p.hasPart && p.r.Metadata.PartSize != size) {
		return fmt.Errorf("[rapidyenc] expected size %d but got %d: %w", p.r.Metadata.PartSize, size, ErrDataCorruption)
	}
	// Only one body can have data here, so its CRC is that of the response
	var crc uint32
	if size > 0 {
		crc = p.dest.crc
	}
	if p.hasCrc && p.r.Metadata.ExpectedCRC != crc {
		return fmt.Errorf("[rapidyenc] expected decoded data to have CRC32 hash %#08x but got %#08x: %w", p.r.Metadata.ExpectedCRC, crc, ErrCrcMismatch)
	}
	return nil
}

// finishBody is called before a =ybegin or =ypart line is read. A body that had
// data or a =yend ends there: it is checked while its metadata is still there,
// and the trailer state is reset for the next one. Without either, the line adds
// to the headers of the same body, like a =ypart after its =ybegin.
func (p *responseParser) finishBody() {
	if !p.hasEnd && p.dest.produced == p.bodyStart {
		return
	}
	if p.bodyErr == nil {
		p.bodyErr = p.checkBody()
	}
	p.dest.endBody()
	p.bodyStart = p.dest.produced
	p.hasEnd = false
	p.hasCrc = false
	if p.bodyStart == 0 {
		// An empty body leaves nothing behind. Once there is data, where it
		// goes stays as it is.
		p.hasPart = false
		p.r.Metadata.Offset, p.r.Metadata.PartSize = 0, 0
	}
}

func (p *responseParser) decode(buf []byte) (read int, err error) {
	if p.body && p.r.Metadata.Format == FormatYenc {
		n, err := p.decodeYenc(buf)
		if err != nil {
			return int(n), err
		}
		read += int(n)
		buf = buf[n:]
		if p.body || p.eof {
			return int(n), err
		}
	}

	// Line by line processing; a uuencoded body is decoded a line at a time too
	var line []byte
	var found bool
	for {
		if line, buf, found = bytes.Cut(buf, []byte("\r\n")); !found {
			break
		}
		read += len(line) + 2

		if bytes.Equal(line, []byte(".")) {
			p.eof = true
			break
		}

		if p.r.Metadata.Format == FormatUnknown {
			if !p.settings.statusLineConsumed && p.r.Metadata.StatusCode == 0 && len(line) >= 3 {
				p.r.Metadata.Message = string(line)
				p.r.Metadata.StatusCode, err = strconv.Atoi(string(line[:3]))
				if err != nil || !isMultiline(p.r.Metadata.StatusCode) {
					p.eof = true
					break
				}
				continue
			}
			p.detectFormat(line)
			if p.r.Metadata.Format == FormatUU {
				p.dest.place(bodyRange{noOffset: true})
			}
		}

		switch p.r.Metadata.Format {
		case FormatUnknown:
			p.r.Metadata.Lines = append(p.r.Metadata.Lines, string(line))
		case FormatYenc:
			p.processYencHeader(line)
			if p.body {
				n, err := p.decodeYenc(buf)
				read += int(n)
				buf = buf[n:]
				if err != nil {
					return read, err
				}
				if p.body || p.eof {
					// Still decoding (need more data), or the article ended
					return read, nil
				}
				// =ypart was encountered, switch to body decoding
			}
		case FormatUU:
			err := p.decodeUU(line)
			if err != nil {
				return read, err
			}
		}
	}

	return read, nil
}

func (p *responseParser) maybeBinaryData() bool {
	code := p.r.Metadata.StatusCode
	return code == nntpBody ||
		code == nntpArticle ||
		code == nntpOver || // XZVER may be yEnc encoded
		code == nntpHead // XZHDR may be yEnc encoded
}

func (p *responseParser) detectFormat(line []byte) {
	if !p.settings.statusLineConsumed && !p.maybeBinaryData() {
		return
	}

	if len(line) == 0 {
		p.hasEmptyLine = true
		return
	}

	// YEnc detection
	if bytes.HasPrefix(line, []byte("=ybegin ")) {
		p.r.Metadata.Format = FormatYenc
		return
	}

	// Only attempt UU detection in body lines; HEAD/OVER responses carry no UU
	// body and ARTICLE headers (e.g. a 60- or 61-byte Message-ID) must not be
	// mistaken for uuencoded data.
	if !p.settings.statusLineConsumed && !(p.r.Metadata.StatusCode == nntpBody || (p.r.Metadata.StatusCode == nntpArticle && p.hasEmptyLine)) {
		return
	}

	// UUEncode detection: 60 or 61 chars, starts with 'M'
	if (len(line) == 60 || len(line) == 61) && line[0] == 'M' {
		p.r.Metadata.Format = FormatUU
		return
	}

	// UUEncode alternative header form: "begin "
	if bytes.HasPrefix(line, []byte("begin ")) {
		// Skip leading spaces
		line = bytes.TrimLeft(line[6:], " ")

		// Extract the next token (permission part)
		perms, _, found := bytes.Cut(line, []byte(" "))
		if !found || len(perms) == 0 {
			return
		}

		// Check all characters are between '0' and '7'
		valid := true
		for _, c := range perms {
			if c < '0' || c > '7' {
				valid = false
				break
			}
		}

		if valid {
			p.r.Metadata.Format = FormatUU
		}
		return
	}

	// Remove dot stuffing
	if bytes.HasPrefix(line, []byte("..")) {
		line = line[1:]
	}

	// Multipart UU with a short final part
	if len(line) <= 1 {
		return
	}

	first := line[0]
	n := len(line)

	for _, length := range []int{
		decodeUUCharWorkaround(first),
		decodeUUChar(first),
	} {
		if length < 1 || n < length {
			continue
		}

		body := line[1:length]
		padding := line[length:]

		if !allInASCIIRange(body, 32, 96) || !onlySpaceOrBacktick(padding) {
			continue
		}

		// Probably UU
		p.r.Metadata.Format = FormatUU
		p.body = true
		return
	}
}

func allInASCIIRange(b []byte, lo, hi byte) bool {
	for _, c := range b {
		if c < lo || c > hi {
			return false
		}
	}
	return true
}

func onlySpaceOrBacktick(b []byte) bool {
	for _, c := range b {
		if c != ' ' && c != '`' {
			return false
		}
	}
	return true
}

func decodeUUCharWorkaround(c byte) int {
	return int(((int(c)-32)&63)*4+5) / 3
}

func decodeUUChar(c byte) int {
	if c == '`' {
		return 0
	}
	return int((c - ' ') & 0x3F)
}

func isMultiline(code int) bool {
	// Does not include 211 because GROUP is 211 single-line but LISTGROUP is 211 multi-line
	return code == nntpHelp ||
		code == nntpCapabilities ||
		code == nntpList ||
		code == nntpArticle ||
		code == nntpHead ||
		code == nntpBody ||
		code == nntpOver ||
		code == nntpHDR ||
		code == nntpNewsgroups
}

// decodeYenc decodes body data from buf into p.dest, until buf runs out or the
// body ends, in chunks that fit the room p.dest has.
func (p *responseParser) decodeYenc(buf []byte) (consumed int, err error) {
	if len(buf) == 0 {
		return 0, nil
	}

	end := endNone
	for consumed < len(buf) && end == endNone {
		src := buf[consumed:]
		out := p.dest.room(len(src))

		var n int
		var decoded []byte
		n, decoded, end, err = p.yenc.decode(out, src)
		if err != nil {
			return consumed, err
		}
		consumed += n
		if len(decoded) > 0 {
			p.dest.keep(decoded)
		}
		if n == 0 {
			break
		}
	}

	switch end {
	case endControl:
		p.body = false
	case endArticle:
		p.body = false
		p.eof = true
	}

	return consumed, nil
}

// maxUULineSize is the largest size a uuencoded line's length byte can declare,
// as read by decodeUUCharWorkaround.
const maxUULineSize = (63*4 + 5) / 3

func (p *responseParser) decodeUU(line []byte) error {
	// Detect 'begin' line and extract filename
	if !p.body {
		if bytes.HasPrefix(line, []byte("begin ")) {
			line = line[6:]
			line = bytes.TrimLeft(line, " ")                 // skip leading spaces
			line = bytes.TrimLeftFunc(line, unicode.IsDigit) // skip permissions
			line = bytes.TrimLeft(line, " ")                 // skip spaces after permissions

			// The rest of the line is the filename
			p.r.Metadata.FileName = string(line)

			p.body = true
			return nil
		}

		// Begin missing but looks like UUEncode: 60 or 61 chars, starts with 'M'
		if (len(line) == 60 || len(line) == 61) && line[0] == 'M' {
			p.body = true
		}
	}

	// Detect 'end' line
	if p.body && (bytes.Equal(line, []byte("`")) || bytes.Equal(line, []byte("end"))) {
		p.body = false
		p.r.Metadata.FileSize = p.dest.produced
		return nil
	}

	// Decode body lines
	if p.body {
		// Ignore junk
		if len(line) == 0 || bytes.Equal(line, []byte("-- ")) || bytes.HasPrefix(line, []byte("Posted via ")) {
			return nil
		}

		// Remove dot stuffing
		if bytes.HasPrefix(line, []byte("..")) {
			line = line[1:]
		}

		effLen := decodeUUChar(line[0])
		if effLen > len(line)-1 {
			// Workaround for broken uuencoders by Fredrik Lundh
			effLen = decodeUUCharWorkaround(line[0])
			if effLen > len(line)-1 {
				// Bad line
				p.r.Metadata.BadData = true
				return nil
			}
		}

		line = line[1:] // skip length byte
		var buf [maxUULineSize]byte
		decoded := buf[:0]

		// Each group of 4 characters encodes 3 bytes; a final group of 2 or 3
		// characters, without padding, encodes 1 or 2.
		for effLen > 0 && len(line) >= 2 {
			chunk := min(effLen, 3, len(line)-1)
			var c [4]byte
			for i := range chunk + 1 {
				c[i] = byte(decodeUUChar(line[i]))
			}
			decoded = append(decoded, c[0]<<2|c[1]>>4)
			if chunk > 1 {
				decoded = append(decoded, c[1]<<4|c[2]>>2)
			}
			if chunk > 2 {
				decoded = append(decoded, c[2]<<6|c[3])
			}
			line = line[min(4, len(line)):]
			effLen -= chunk
		}

		if effLen > 0 {
			// the line ran out before the declared length was decoded
			p.r.Metadata.BadData = true
		}

		for len(decoded) > 0 {
			out := p.dest.room(len(decoded))
			n := copy(out, decoded)
			p.dest.keep(out[:n])
			decoded = decoded[n:]
		}
	}

	return nil
}

// startYencBody starts decoding a yEnc body.
func (p *responseParser) startYencBody() {
	p.body = true
	p.yenc.start()
}

func (p *responseParser) processYencHeader(line []byte) {
	var err error
	if bytes.HasPrefix(line, []byte("=ybegin ")) {
		p.finishBody()
		repeated := p.hasBegin
		p.hasBegin = true
		line = line[len("=ybegin"):]
		// name= is the last key, so text that looks like a key inside it isn't one
		attrs, _, _ := bytes.Cut(line, []byte(" name="))
		if name, err := extractBytes(line, []byte(" name=")); err == nil {
			// Parts of one file arrive in sequence, so the name rarely changes.
			if string(name) != p.fileName {
				p.fileName = string(name)
			}
			p.r.Metadata.FileName = p.fileName
		}
		p.r.Metadata.FileSize, _ = extractInt(attrs, []byte(" size="))
		if p.r.Metadata.PartNumber, err = extractInt(attrs, []byte(" part=")); err != nil {
			// Not multi-part, so body starts immediately after =ybegin
			p.startYencBody()
			p.r.Metadata.PartSize = p.r.Metadata.FileSize
		}
		p.r.Metadata.TotalParts, _ = extractInt(attrs, []byte(" total="))
		if repeated {
			p.dest.place(bodyRange{invalid: "a second =ybegin in one response"})
		} else if p.body {
			end := p.r.Metadata.FileSize
			if end <= 0 {
				end = -1
			}
			p.dest.place(bodyRange{end: end})
		}
	} else if bytes.HasPrefix(line, []byte("=ypart ")) {
		// =ypart signals start of body data in multi-part files
		p.finishBody()
		repeated := p.hasPart
		p.hasPart = true
		p.startYencBody()
		line = line[len("=ypart"):]
		var begin int64
		valid := false
		// Convert from 1-based to 0-based indexing, ignoring a begin below 1
		// which would put Offset before the start of the file
		if b, err := extractInt(line, []byte(" begin=")); err == nil && b >= 1 {
			begin = b
			p.r.Metadata.Offset = begin - 1
		}
		if end, err := extractInt(line, []byte(" end=")); err == nil && end >= begin {
			p.r.Metadata.PartSize = end - p.r.Metadata.Offset
			valid = begin >= 1
		}
		part := bodyRange{
			start:    p.r.Metadata.Offset,
			end:      p.r.Metadata.Offset + p.r.Metadata.PartSize,
			dataSize: p.r.Metadata.PartSize,
		}
		if repeated {
			part.invalid = "a second =ypart in one response"
		} else if !valid {
			part.invalid = "=ypart without a valid begin and end"
		}
		p.dest.place(part)
	} else if bytes.HasPrefix(line, []byte("=yend ")) {
		p.hasEnd = true
		line = line[len("=yend"):]
		if crc, err := extractCRC(line, []byte(" pcrc32=")); err == nil {
			p.r.Metadata.ExpectedCRC = crc
			p.hasCrc = true
		} else if crc, err := extractCRC(line, []byte(" crc32=")); err == nil {
			p.r.Metadata.ExpectedCRC = crc
			p.hasCrc = true
		}
		p.r.Metadata.EndSize, _ = extractInt(line, []byte(" size="))
	}
}

func extractString(data, substr []byte) (string, error) {
	b, err := extractBytes(data, substr)
	return string(b), err
}

func extractBytes(data, substr []byte) ([]byte, error) {
	start := bytes.Index(data, substr)
	if start == -1 {
		return nil, errKeyNotFound
	}

	data = data[start+len(substr):]
	if end := bytes.IndexAny(data, "\x00\r\n"); end != -1 {
		return data[:end], nil
	}

	return data, nil
}

func extractInt(data, substr []byte) (int64, error) {
	start := bytes.Index(data, substr)
	if start == -1 {
		return 0, errKeyNotFound
	}

	data = data[start+len(substr):]
	if end := bytes.IndexAny(data, "\x00\x20\r\n"); end != -1 {
		return strconv.ParseInt(string(data[:end]), 10, 64)
	}

	return strconv.ParseInt(string(data), 10, 64)
}

var (
	errKeyNotFound = errors.New("key not found")
	errCrcNotfound = errors.New("crc not found")
)

// extractCRC converts a hexadecimal representation of a crc32 hash
func extractCRC(data, substr []byte) (uint32, error) {
	start := bytes.Index(data, substr)
	if start == -1 {
		return 0, errCrcNotfound
	}

	data = data[start+len(substr):]
	end := bytes.IndexAny(data, "\x00\x20\r\n")
	if end != -1 {
		data = data[:end]
	}

	// Take up to the last 8 characters
	parsed := data[len(data)-min(8, len(data)):]

	// Left pad unexpected length with 0
	if len(parsed) != 8 {
		padded := []byte("00000000")
		copy(padded[8-len(parsed):], parsed)
		parsed = padded
	}

	_, err := hex.Decode(parsed, parsed)
	return binary.BigEndian.Uint32(parsed), err
}
