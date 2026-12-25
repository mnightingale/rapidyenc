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
// status line, headers and body, decides where the body goes, and checks the
// response once it ends.
type responseParser struct {
	r            *Response
	settings     *decodeSettings
	sinkPlaced   bool  // sinkBase and sinkLimit are set for this body
	sinkBase     int64 // sink position of the body's first byte
	sinkLimit    int64 // sink position no write reaches, -1 for none
	bodyStart    int64 // BytesProduced when the current yEnc body started
	bodyErr      error // what was wrong with an earlier yEnc body
	laterBody    bool  // an earlier yEnc body has ended; stays set
	yenc         bodyDecoder
	eof          bool
	body         bool
	hasPart      bool
	partValid    bool // =ypart had begin >= 1 and end >= begin
	hasBegin     bool
	hasEnd       bool
	hasCrc       bool
	hasEmptyLine bool   // for article requests has the empty line separating headers and body been seen
	oversized    bool   // the body outgrew maxBodySize and was discarded
	fileName     string // the last =ybegin name, kept across responses
}

// reset starts parsing a new response into r.
func (p *responseParser) reset(r *Response, settings *decodeSettings) {
	*p = responseParser{r: r, settings: settings, fileName: p.fileName}
}

// feed consumes raw NNTP protocol bytes from buf, writing any decoded payload bytes to p.r.Data.
func (p *responseParser) feed(buf []byte) (consumed int, done bool, err error) {
	n, err := p.decode(buf)
	p.r.Metadata.BytesConsumed += int64(n)

	if err != nil {
		return n, false, err
	}
	if p.eof {
		return n, true, p.metaError()
	}
	return n, false, nil
}

func (p *responseParser) metaError() error {
	if p.oversized {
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
	size := p.r.Metadata.BytesProduced - p.bodyStart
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
		crc = p.r.Metadata.CRC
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
	if !p.hasEnd && p.r.Metadata.BytesProduced == p.bodyStart {
		return
	}
	if p.bodyErr == nil {
		p.bodyErr = p.checkBody()
	}
	p.laterBody = true
	p.bodyStart = p.r.Metadata.BytesProduced
	p.hasEnd = false
	p.hasCrc = false
	if p.bodyStart == 0 {
		// An empty body leaves nothing behind. Once there is data, where it
		// goes stays as it is.
		p.hasPart, p.partValid = false, false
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

const (
	maxBodySize       = 10 * 1024 * 1024 // 10 MiB
	yencMinBufferSize = 1024
)

// computeExpectedSize sizes the output buffer from the =ypart range. The
// =ybegin size is not used, so a body without =ypart starts at
// yencMinBufferSize and grows as it is decoded.
func (p *responseParser) computeExpectedSize() int {
	var base int64
	if p.hasPart {
		base = p.r.Metadata.PartSize
	}
	// Clamp before the margin is added; a header size near MaxInt64 would
	// overflow, and int(base) would truncate on a 32-bit platform
	base = min(base, maxBodySize)
	expected := int(base) + 64 // small margin to see the end of yEnc data

	expected = max(expected, yencMinBufferSize)
	expected = min(expected, maxBodySize)

	return expected
}

// ensureData sizes p.r.Data from the yEnc header metadata on first use.
//
// p.r.Data is handed to the caller and keeps its capacity for the lifetime of
// the response, so any growth beyond the decoded length is overhead the caller
// cannot reclaim. Decoding never produces more bytes than it consumes, so
// decodeYenc feeds the decoder no more input than its output has room for.
func (p *responseParser) ensureData() {
	if p.r.Data != nil {
		return
	}
	expected := p.computeExpectedSize()
	if p.settings.dataFunc != nil {
		p.r.Data = p.settings.dataFunc()[:0]
	}
	if cap(p.r.Data) < expected {
		p.r.Data = make([]byte, 0, expected)
	}
}

// makeRoom gives a full p.r.Data more capacity, up to maxBodySize.
func (p *responseParser) makeRoom() {
	newData := make([]byte, len(p.r.Data), min(2*cap(p.r.Data), maxBodySize))
	copy(newData, p.r.Data)
	p.r.Data = newData
}

// discardBody drops a body that has outgrown maxBodySize. The rest of it is
// still decoded, to stay in step, but not kept.
func (p *responseParser) discardBody() {
	p.oversized = true
	p.r.Data = p.r.Data[:0]
	p.r.Metadata.BytesProduced = 0
	p.r.Metadata.CRC = 0
}

// hasSink is whether the body goes to a sink rather than into p.r.Data.
func (p *responseParser) hasSink() bool {
	return p.r.sink != nil
}

// rejectSink stops the body reaching the sink because the headers give it no
// safe place there.
func (p *responseParser) rejectSink(reason string) {
	if p.hasSink() && !p.r.SinkFailed {
		p.r.SinkFailed = true
		p.r.SinkError = fmt.Errorf("[rapidyenc] %s: %w", reason, ErrNotPlaced)
	}
}

// placeSink decides where in the sink the body goes and how far it may run, from
// the headers seen before the body starts. A =ybegin without part= places the body
// at the start of the sink; if a =ypart follows before any body bytes, the second
// call moves the body to that range. Later calls are for a second body, which is
// rejected.
func (p *responseParser) placeSink() {
	if !p.hasSink() {
		return
	}
	if p.sinkPlaced && p.laterBody {
		p.rejectSink("a second body in one response")
		return
	}
	p.sinkPlaced = true
	p.sinkLimit = -1

	end := int64(-1)
	switch {
	case p.hasPart && !p.partValid:
		p.rejectSink("=ypart without a valid begin and end")
		return
	case p.hasPart:
		p.sinkBase = p.r.Metadata.Offset
		end = p.r.Metadata.Offset + p.r.Metadata.PartSize
	case p.r.Metadata.FileSize > 0:
		end = p.r.Metadata.FileSize
	}
	if p.r.sinkEnd > 0 && end > p.r.sinkEnd {
		p.rejectSink(fmt.Sprintf("part ends at %d, past the end of the sink at %d", end, p.r.sinkEnd))
		return
	}
	p.sinkLimit = end
	if p.r.sinkEnd > 0 && end < 0 {
		p.sinkLimit = p.r.sinkEnd
	}
}

// writeSink hands decoded bytes to the sink, up to the body's limit there.
//
// A failure is recorded rather than returned. Returning it would abandon the decoder
// mid-response, leaving the rest of the article to be read as the start of the next
// one, so one failed write would cost the whole connection instead of one article.
// The response is read to its end with the body discarded instead.
func (p *responseParser) writeSink(decoded []byte) {
	if p.r.SinkFailed {
		return
	}

	// Bytes past a part's declared end are dropped and reported by the size check;
	// running past the end of the sink fails the write
	pastEnd := false
	if p.sinkLimit >= 0 {
		maxBytes := p.sinkLimit - p.sinkBase
		allowed := max(0, maxBytes-p.r.Metadata.BytesProduced)
		if int64(len(decoded)) > allowed {
			decoded = decoded[:allowed]
			pastEnd = p.sinkLimit == p.r.sinkEnd
		}
	}

	var err error
	if len(decoded) > 0 {
		pos := p.sinkBase + p.r.Metadata.BytesProduced
		_, err = p.r.sink.WriteAt(decoded, pos)
	}
	if err != nil {
		p.r.SinkFailed = true
		p.r.SinkError = err
	} else if pastEnd {
		p.r.SinkFailed = true
		p.r.SinkError = fmt.Errorf("[rapidyenc] body runs past the end of the sink at %d: %w", p.r.sinkEnd, ErrNotPlaced)
	}
}

// keep records decoded bytes, in the sink or in p.r.Data unless the body has
// outgrown maxBodySize and is being discarded. A sink is bounded by the
// =ypart range and WithSinkEnd instead.
func (p *responseParser) keep(decoded []byte) {
	if p.oversized {
		return
	}
	if p.hasSink() {
		p.writeSink(decoded)
	} else {
		if len(p.r.Data)+len(decoded) > maxBodySize {
			p.discardBody()
			return
		}
		p.r.Data = p.r.Data[:len(p.r.Data)+len(decoded)]
	}
	p.r.Metadata.CRC = crcUpdate(p.r.Metadata.CRC, decoded)
	p.r.Metadata.BytesProduced += int64(len(decoded))
}

// decodeYenc decodes body data from buf into p.r.Data, or the sink, until buf
// runs out or the body ends, in chunks that fit p.r.Data. Once p.r.Data holds
// maxBodySize bytes, or the body was discarded, it decodes into scratch.
func (p *responseParser) decodeYenc(buf []byte) (consumed int, err error) {
	if len(buf) == 0 {
		return 0, nil
	}

	if !p.hasSink() {
		p.ensureData()
	}

	end := endNone
	for consumed < len(buf) && end == endNone {
		src := buf[consumed:]
		var out []byte
		if p.hasSink() || p.oversized || len(p.r.Data) >= maxBodySize {
			out = p.settings.decodeScratch(len(src))
		} else {
			if len(p.r.Data) == cap(p.r.Data) {
				p.makeRoom()
			}
			out = p.r.Data[len(p.r.Data):min(cap(p.r.Data), maxBodySize)]
		}

		var n int
		var decoded []byte
		n, decoded, end, err = p.yenc.decode(out, src)
		if err != nil {
			return consumed, err
		}
		consumed += n
		if len(decoded) > 0 {
			p.keep(decoded)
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
		p.r.Metadata.FileSize = p.r.Metadata.BytesProduced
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
		decoded := make([]byte, 0, effLen)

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

		if !p.oversized && len(p.r.Data)+len(decoded) > maxBodySize {
			p.discardBody()
		}
		if len(decoded) > 0 && !p.oversized {
			p.r.Data = append(p.r.Data, decoded...)
			p.r.Metadata.BytesProduced += int64(len(decoded))
			p.r.Metadata.CRC = crcUpdate(p.r.Metadata.CRC, decoded)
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
		if p.hasBegin {
			p.rejectSink("a second =ybegin in one response")
		}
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
		if p.body {
			p.placeSink()
		}
	} else if bytes.HasPrefix(line, []byte("=ypart ")) {
		// =ypart signals start of body data in multi-part files
		p.finishBody()
		if p.hasPart {
			p.rejectSink("a second =ypart in one response")
		}
		p.hasPart = true
		p.startYencBody()
		line = line[len("=ypart"):]
		var begin int64
		// Convert from 1-based to 0-based indexing, ignoring a begin below 1
		// which would put Offset before the start of the file
		if b, err := extractInt(line, []byte(" begin=")); err == nil && b >= 1 {
			begin = b
			p.r.Metadata.Offset = begin - 1
		}
		if end, err := extractInt(line, []byte(" end=")); err == nil && end >= begin {
			p.r.Metadata.PartSize = end - p.r.Metadata.Offset
			p.partValid = begin >= 1
		}
		p.placeSink()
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
