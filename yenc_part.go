package rapidyenc

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
)

// yencPart is one yEnc part as its =ybegin, =ypart and =yend lines describe it.
type yencPart struct {
	Meta
	endSize     int64
	expectedCRC uint32
	invalid     string // why the headers give the body no safe place in the file, if they don't
	hasBegin    bool
	hasRange    bool // =ypart was read
	hasEnd      bool
	hasCRC      bool
}

// read takes in a header or trailer line and ignores any other. It reports whether
// the body follows the line. lastName is reused if the file name is the same.
func (p *yencPart) read(line []byte, lastName string) (bodyFollows bool) {
	switch {
	case bytes.HasPrefix(line, []byte("=ybegin ")):
		return p.readBegin(line[len("=ybegin"):], lastName)
	case bytes.HasPrefix(line, []byte("=ypart ")):
		p.readRange(line[len("=ypart"):])
		return true
	case bytes.HasPrefix(line, []byte("=yend ")):
		p.readEnd(line[len("=yend"):])
	}
	return false
}

func (p *yencPart) readBegin(line []byte, lastName string) (bodyFollows bool) {
	if p.hasBegin {
		p.setInvalid("a second =ybegin in one response")
	}
	p.hasBegin = true
	// name= is the last key, so text that looks like a key inside it isn't one
	attrs, _, _ := bytes.Cut(line, []byte(" name="))
	if name, err := extractBytes(line, []byte(" name=")); err == nil {
		// Parts of one file arrive in sequence, so the name rarely changes.
		if string(name) != lastName {
			lastName = string(name)
		}
		p.FileName = lastName
	}
	p.FileSize, _ = extractInt(attrs, []byte(" size="))
	p.TotalParts, _ = extractInt(attrs, []byte(" total="))
	var err error
	if p.PartNumber, err = extractInt(attrs, []byte(" part=")); err != nil {
		// Not multi-part, so the body is the whole file
		p.PartSize = p.FileSize
		return true
	}
	return false
}

func (p *yencPart) readRange(line []byte) {
	repeated := p.hasRange
	p.hasRange = true
	var begin int64
	valid := false
	// Convert from 1-based to 0-based indexing, ignoring a begin below 1
	// which would put Offset before the start of the file
	if b, err := extractInt(line, []byte(" begin=")); err == nil && b >= 1 {
		begin = b
		p.Offset = begin - 1
	}
	if end, err := extractInt(line, []byte(" end=")); err == nil && end >= begin {
		p.PartSize = end - p.Offset
		valid = begin >= 1
	}
	if repeated {
		p.setInvalid("a second =ypart in one response")
	} else if !valid {
		p.setInvalid("=ypart without a valid begin and end")
	}
}

func (p *yencPart) readEnd(line []byte) {
	p.hasEnd = true
	crc, err := extractCRC(line, []byte(" pcrc32="))
	if err != nil {
		crc, err = extractCRC(line, []byte(" crc32="))
	}
	if err == nil {
		p.expectedCRC = crc
		p.hasCRC = true
	}
	p.endSize, _ = extractInt(line, []byte(" size="))
}

func (p *yencPart) setInvalid(reason string) {
	if p.invalid == "" {
		p.invalid = reason
	}
}

// fileRange is where in the file the headers place the body.
func (p *yencPart) fileRange() bodyRange {
	r := bodyRange{end: -1, invalid: p.invalid}
	if p.PartSize > 0 {
		r.start, r.end = p.Offset, p.End()
	}
	if p.hasRange {
		r.dataSize = p.PartSize
	}
	return r
}

// check compares the size and CRC of the decoded body with the headers and
// trailer.
func (p *yencPart) check(size int64, crc uint32) error {
	if !p.hasBegin {
		return fmt.Errorf("[rapidyenc] end of article without finding \"=ybegin\" header: %w", ErrDataMissing)
	}
	if !p.hasEnd {
		return fmt.Errorf("[rapidyenc] yEnc body without a \"=yend\" trailer: %w", ErrDataCorruption)
	}
	if (!p.hasRange && p.FileSize > 0 && p.FileSize != size) || (p.hasRange && p.PartSize != size) {
		return fmt.Errorf("[rapidyenc] expected size %d but got %d: %w", p.PartSize, size, ErrDataCorruption)
	}
	if p.hasCRC && p.expectedCRC != crc {
		return fmt.Errorf("[rapidyenc] expected decoded data to have CRC32 hash %#08x but got %#08x: %w", p.expectedCRC, crc, ErrCrcMismatch)
	}
	return nil
}

// describe puts what the headers and trailer say into m.
func (p *yencPart) describe(m *ResponseMeta) {
	m.Meta = p.Meta
	m.EndSize = p.endSize
	m.ExpectedCRC = p.expectedCRC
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
