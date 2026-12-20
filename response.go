package rapidyenc

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"unicode"
)

type Response struct {
	Metadata ResponseMeta
	// Data holds the decoded payload. It stays nil when the response was streamed
	// to a sink given to Decoder.Expect instead.
	Data []byte
	// Request is the value passed to Decoder.Expect for the request this answers,
	// or nil when Expect was not used.
	Request any
	// SinkFailed reports that a write to the sink failed, so the body was decoded
	// but not kept. The response was still read to its end, so the connection is
	// usable; the article has to be fetched again.
	SinkFailed bool
	// SinkError is the error the failed write returned, held rather than returned
	// from Next so the response could be read to its end first.
	SinkError    error
	sink         io.WriterAt // where the body goes instead of Data, if set
	sinkEnd      int64       // bound given to WithSinkEnd, 0 for none
	sinkPlaced   bool        // sinkBase and sinkLimit are set for this body
	sinkBase     int64       // sink position of the body's first byte
	sinkLimit    int64       // sink position no write reaches, -1 for none
	state        State
	eof          bool
	body         bool
	hasPart      bool
	partValid    bool // =ypart had begin >= 1 and end >= begin
	hasBegin     bool
	hasEnd       bool
	hasCrc       bool
	hasEmptyLine bool // for article requests has the empty line separating headers and body been seen
	oversized    bool // the body outgrew yencMaxPartSize and was discarded
}

const nntpHelp = 100
const nntpCapabilities = 101
const nntpList = 215
const nntpArticle = 220
const nntpHead = 221
const nntpBody = 222
const nntpOver = 224
const nntpHDR = 225
const nntpNewsgroups = 231

// feed consumes raw NNTP protocol bytes from buf, writing any decoded payload bytes to r.Data.
func (r *Response) feed(decoder *Decoder, buf []byte) (consumed int, done bool, err error) {
	n, err := r.decode(decoder, buf)
	r.Metadata.BytesConsumed += int64(n)

	if err != nil {
		return n, false, err
	}
	if r.eof {
		return n, true, r.metaError()
	}
	return n, false, nil
}

func (r *Response) metaError() error {
	if r.Metadata.Format == FormatUU {
		return nil
	}
	if r.Metadata.Format == FormatYenc {
		if !r.hasBegin {
			return fmt.Errorf("[rapidyenc] end of article without finding \"=ybegin\" header: %w", ErrDataMissing)
		}
		if r.oversized {
			return fmt.Errorf("[rapidyenc] body larger than %d bytes discarded: %w", yencMaxPartSize, ErrBodyTooLarge)
		}
		if !r.hasEnd {
			return fmt.Errorf("[rapidyenc] end of article without finding \"=yend\" trailer: %w", ErrDataCorruption)
		}
		if (!r.hasPart && r.Metadata.FileSize > 0 && r.Metadata.FileSize != r.Metadata.BytesProduced) || (r.hasPart && r.Metadata.PartSize != r.Metadata.BytesProduced) {
			return fmt.Errorf("[rapidyenc] expected size %d but got %d: %w", r.Metadata.PartSize, r.Metadata.BytesProduced, ErrDataCorruption)
		}
		if r.hasCrc && r.Metadata.ExpectedCRC != r.Metadata.CRC {
			return fmt.Errorf("[rapidyenc] expected decoded data to have CRC32 hash %#08x but got %#08x: %w", r.Metadata.ExpectedCRC, r.Metadata.CRC, ErrCrcMismatch)
		}
	}
	return nil
}

func (r *Response) decode(decoder *Decoder, buf []byte) (read int, err error) {
	if r.body && r.Metadata.Format == FormatYenc {
		n, err := r.decodeYenc(decoder, buf)
		if err != nil {
			return int(n), err
		}
		read += int(n)
		buf = buf[n:]
		if r.body || r.eof {
			return int(n), err
		}
	}

	// Line by line processing
	if !r.body {
		var line []byte
		var found bool
		for {
			if line, buf, found = bytes.Cut(buf, []byte("\r\n")); !found {
				break
			}
			read += len(line) + 2

			if bytes.Equal(line, []byte(".")) {
				r.eof = true
				break
			}

			if r.Metadata.Format == FormatUnknown {
				if !decoder.statusLineConsumed && r.Metadata.StatusCode == 0 && len(line) >= 3 {
					r.Metadata.Message = string(line)
					r.Metadata.StatusCode, err = strconv.Atoi(string(line[:3]))
					if err != nil || !isMultiline(r.Metadata.StatusCode) {
						r.eof = true
						break
					}
					continue
				}
				r.detectFormat(decoder, line)
			}

			switch r.Metadata.Format {
			case FormatUnknown:
				r.Metadata.Lines = append(r.Metadata.Lines, string(line))
			case FormatYenc:
				r.processYencHeader(line)
				if r.body {
					n, err := r.decodeYenc(decoder, buf)
					read += int(n)
					buf = buf[n:]
					if err != nil {
						return read, err
					}
					if r.body || r.eof {
						// Still decoding (need more data), or the article ended
						return read, nil
					}
					// =ypart was encountered, switch to body decoding
				}
			case FormatUU:
				err := r.decodeUU(line)
				if err != nil {
					return read, err
				}
			}
		}
	}

	return read, nil
}

func (r *Response) maybeBinaryData() bool {
	code := r.Metadata.StatusCode
	return code == nntpBody ||
		code == nntpArticle ||
		code == nntpOver || // XZVER may be yEnc encoded
		code == nntpHead // XZHDR may be yEnc encoded
}

func (r *Response) detectFormat(decoder *Decoder, line []byte) {
	if !decoder.statusLineConsumed && !r.maybeBinaryData() {
		return
	}

	if len(line) == 0 {
		r.hasEmptyLine = true
		return
	}

	// YEnc detection
	if bytes.HasPrefix(line, []byte("=ybegin ")) {
		r.Metadata.Format = FormatYenc
		return
	}

	// UUEncode detection: 60 or 61 chars, starts with 'M'
	if (len(line) == 60 || len(line) == 61) && line[0] == 'M' {
		r.Metadata.Format = FormatUU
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
			r.Metadata.Format = FormatUU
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

	// For Article responses only consider after the headers
	if !decoder.statusLineConsumed && !(r.Metadata.StatusCode == nntpBody || (r.Metadata.StatusCode == nntpArticle && r.hasEmptyLine)) {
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
		r.Metadata.Format = FormatUU
		r.body = true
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
	yencMaxPartSize   = 10 * 1024 * 1024 // 10 MiB
	yencMinBufferSize = 1024
)

// computeExpectedSize sizes the output buffer from the =ypart range. The
// =ybegin size is not used, so a body without =ypart starts at
// yencMinBufferSize and grows as it is decoded.
func (r *Response) computeExpectedSize() int {
	var base int64
	if r.hasPart {
		base = r.Metadata.PartSize
	}
	// Clamp before the margin is added; a header size near MaxInt64 would
	// overflow, and int(base) would truncate on a 32-bit platform
	base = min(base, yencMaxPartSize)
	expected := int(base) + 64 // small margin to see the end of yEnc data

	expected = max(expected, yencMinBufferSize)
	expected = min(expected, yencMaxPartSize)

	return expected
}

// ensureData sizes r.Data from the yEnc header metadata on first use.
//
// r.Data is handed to the caller and keeps its capacity for the lifetime of
// the response, so any growth beyond the decoded length is overhead the caller
// cannot reclaim. Decoding never produces more bytes than it consumes, so
// decodeYenc feeds the decoder no more input than r.Data has room for.
func (r *Response) ensureData(decoder *Decoder) {
	if r.Data != nil {
		return
	}
	expected := r.computeExpectedSize()
	if decoder.dataFunc != nil {
		r.Data = decoder.dataFunc()[:0]
	}
	if cap(r.Data) < expected {
		r.Data = make([]byte, 0, expected)
	}
}

// makeRoom gives a full r.Data more capacity, up to yencMaxPartSize. A body
// that would outgrow that is discarded: r.Data is emptied and later output
// overwrites it, so the rest of the body is still decoded to stay in step.
func (r *Response) makeRoom() {
	if cap(r.Data) >= yencMaxPartSize {
		r.oversized = true
		r.Data = r.Data[:0]
		r.Metadata.BytesProduced = 0
		r.Metadata.CRC = 0
		return
	}
	newData := make([]byte, len(r.Data), min(2*cap(r.Data), yencMaxPartSize))
	copy(newData, r.Data)
	r.Data = newData
}

// hasSink is whether the body goes to a sink rather than into r.Data.
func (r *Response) hasSink() bool {
	return r.sink != nil
}

// rejectSink stops the body reaching the sink because the headers give it no
// safe place there.
func (r *Response) rejectSink(reason string) {
	if r.hasSink() && !r.SinkFailed {
		r.SinkFailed = true
		r.SinkError = fmt.Errorf("[rapidyenc] %s: %w", reason, ErrNotPlaced)
	}
}

// placeSink decides, once per response, where in the sink the body goes and how
// far it may run, from the headers seen before its first byte.
func (r *Response) placeSink() {
	r.sinkPlaced = true
	r.sinkLimit = -1

	end := int64(-1)
	switch {
	case r.hasPart && !r.partValid:
		r.rejectSink("=ypart without a valid begin and end")
		return
	case r.hasPart:
		r.sinkBase = r.Metadata.Offset
		end = r.Metadata.Offset + r.Metadata.PartSize
	case r.Metadata.FileSize > 0:
		end = r.Metadata.FileSize
	}
	if r.sinkEnd > 0 && end > r.sinkEnd {
		r.rejectSink(fmt.Sprintf("part ends at %d, past the end of the sink at %d", end, r.sinkEnd))
		return
	}
	r.sinkLimit = end
	if r.sinkEnd > 0 && end < 0 {
		r.sinkLimit = r.sinkEnd
	}
}

// writeSink hands decoded bytes to the sink, up to the body's limit there.
//
// A failure is recorded rather than returned. Returning it would abandon the decoder
// mid-response, leaving the rest of the article to be read as the start of the next
// one, so one failed write would cost the whole connection instead of one article.
// The response is read to its end with the body discarded instead.
func (r *Response) writeSink(decoded []byte) {
	if !r.sinkPlaced {
		r.placeSink()
	}
	if r.SinkFailed {
		return
	}

	// Bytes past a part's declared end are dropped and reported by the size check;
	// running past the end of the sink fails the write
	pos := r.sinkBase + r.Metadata.BytesProduced
	pastEnd := false
	if r.sinkLimit >= 0 && pos+int64(len(decoded)) > r.sinkLimit {
		decoded = decoded[:max(0, r.sinkLimit-pos)]
		pastEnd = r.sinkLimit == r.sinkEnd
	}

	var err error
	if len(decoded) > 0 {
		_, err = r.sink.WriteAt(decoded, pos)
	}
	if err != nil {
		r.SinkFailed = true
		r.SinkError = err
	} else if pastEnd {
		r.SinkFailed = true
		r.SinkError = fmt.Errorf("[rapidyenc] body runs past the end of the sink at %d: %w", r.sinkEnd, ErrNotPlaced)
	}
}

// keep records decoded bytes, in the sink or in r.Data unless the body has
// outgrown yencMaxPartSize and is being discarded. A sink is bounded by the
// =ypart range and WithSinkEnd instead.
func (r *Response) keep(decoded []byte) {
	if r.oversized {
		return
	}
	if r.hasSink() {
		r.writeSink(decoded)
	} else {
		r.Data = r.Data[:len(r.Data)+len(decoded)]
	}
	r.Metadata.CRC = crcUpdate(r.Metadata.CRC, decoded)
	r.Metadata.BytesProduced += int64(len(decoded))
}

// decodeYenc decodes body data from buf into r.Data, or the sink, until buf runs out or
// the body ends, in chunks that fit r.Data. Only the end of buf is the end
// of the input, so the decoder state carries from one chunk to the next and
// the adjustments for a partial "\r\n=y" are made once, after the last chunk.
func (r *Response) decodeYenc(decoder *Decoder, buf []byte) (consumed int, err error) {
	if len(buf) == 0 {
		return 0, nil
	}

	if !r.hasSink() {
		r.ensureData(decoder)
	}

	end := EndNone
	for consumed < len(buf) && end == EndNone {
		chunk := buf[consumed:]
		var out []byte
		if r.hasSink() {
			out = decoder.decodeScratch(len(chunk))
		} else {
			if len(r.Data) == cap(r.Data) {
				r.makeRoom()
			}
			offset := len(r.Data)
			chunk = chunk[:min(len(chunk), cap(r.Data)-offset)]
			out = r.Data[offset : offset+len(chunk)]
		}

		var n int
		var decoded []byte
		n, decoded, r.state, end, err = decodeIncremental(out, chunk, r.state)
		if err != nil {
			return consumed, err
		}
		consumed += n
		if len(decoded) > 0 {
			r.keep(decoded)
		}
		if n == 0 {
			break
		}
	}

	switch end {
	case EndNone:
		if r.state == StateCRLFEQ {
			// Found "\r\n=" at the end of buf - might be start of =yend
			r.state = StateCRLF
			consumed -= 1 // Back up to allow =yend detection
		}
	case EndControl:
		// Found "\r\n=y" - likely =yend line, exit body mode
		r.body = false
		consumed -= 2 // Back up to include "=y" for header processing
	case EndArticle:
		// Consumed "\r\n.\r\n" - NNTP article terminator, the response ends here
		r.body = false
		r.eof = true
	}

	return consumed, nil
}

func (r *Response) decodeUU(line []byte) error {
	// Detect 'begin' line and extract filename
	if !r.body {
		if bytes.HasPrefix(line, []byte("begin ")) {
			line = line[6:]
			line = bytes.TrimLeft(line, " ")                 // skip leading spaces
			line = bytes.TrimLeftFunc(line, unicode.IsDigit) // skip permissions
			line = bytes.TrimLeft(line, " ")                 // skip spaces after permissions

			// The rest of the line is the filename
			r.Metadata.FileName = string(line)

			r.body = true
			return nil
		}

		// Begin missing but looks like UUEncode: 60 or 61 chars, starts with 'M'
		if (len(line) == 60 || len(line) == 61) && line[0] == 'M' {
			r.body = true
		}
	}

	// Detect 'end' line
	if r.body && (bytes.Equal(line, []byte("`")) || bytes.Equal(line, []byte("end"))) {
		r.body = false
		r.Metadata.FileSize = r.Metadata.BytesProduced
		return nil
	}

	// Decode body lines
	if r.body {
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
				r.Metadata.BadData = true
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
			r.Metadata.BadData = true
		}

		if len(decoded) > 0 {
			r.Data = append(r.Data, decoded...)
			r.Metadata.BytesProduced += int64(len(decoded))
			r.Metadata.CRC = crcUpdate(r.Metadata.CRC, decoded)
		}
	}

	return nil
}

func (r *Response) processYencHeader(line []byte) {
	var err error
	if bytes.HasPrefix(line, []byte("=ybegin ")) {
		if r.hasBegin {
			r.rejectSink("a second =ybegin in one response")
		}
		r.hasBegin = true
		line = line[len("=ybegin"):]
		r.Metadata.FileSize, _ = extractInt(line, []byte(" size="))
		r.Metadata.FileName, _ = extractString(line, []byte(" name="))
		if r.Metadata.PartNumber, err = extractInt(line, []byte(" part=")); err != nil {
			// Not multi-part, so body starts immediately after =ybegin
			r.body = true
			r.Metadata.PartSize = r.Metadata.FileSize
		}
		r.Metadata.TotalParts, _ = extractInt(line, []byte(" total="))
	} else if bytes.HasPrefix(line, []byte("=ypart ")) {
		// =ypart signals start of body data in multi-part files
		if r.hasPart {
			r.rejectSink("a second =ypart in one response")
		}
		r.hasPart = true
		r.body = true
		line = line[len("=ypart"):]
		var begin int64
		// Convert from 1-based to 0-based indexing, ignoring a begin below 1
		// which would put Offset before the start of the file
		if b, err := extractInt(line, []byte(" begin=")); err == nil && b >= 1 {
			begin = b
			r.Metadata.Offset = begin - 1
		}
		if end, err := extractInt(line, []byte(" end=")); err == nil && end >= begin {
			r.Metadata.PartSize = end - r.Metadata.Offset
			r.partValid = begin >= 1
		}
	} else if bytes.HasPrefix(line, []byte("=yend ")) {
		r.hasEnd = true
		line = line[len("=yend"):]
		if crc, err := extractCRC(line, []byte(" pcrc32=")); err == nil {
			r.Metadata.ExpectedCRC = crc
			r.hasCrc = true
		} else if crc, err := extractCRC(line, []byte(" crc32=")); err == nil {
			r.Metadata.ExpectedCRC = crc
			r.hasCrc = true
		}
		r.Metadata.EndSize, _ = extractInt(line, []byte(" size="))
	}
}

func extractString(data, substr []byte) (string, error) {
	start := bytes.Index(data, substr)
	if start == -1 {
		return "", fmt.Errorf("substr not found: %s", substr)
	}

	data = data[start+len(substr):]
	if end := bytes.IndexAny(data, "\x00\r\n"); end != -1 {
		return string(data[:end]), nil
	}

	return string(data), nil
}

func extractInt(data, substr []byte) (int64, error) {
	start := bytes.Index(data, substr)
	if start == -1 {
		return 0, fmt.Errorf("substr not found: %s", substr)
	}

	data = data[start+len(substr):]
	if end := bytes.IndexAny(data, "\x00\x20\r\n"); end != -1 {
		return strconv.ParseInt(string(data[:end]), 10, 64)
	}

	return strconv.ParseInt(string(data), 10, 64)
}

var (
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
