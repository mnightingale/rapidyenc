package rapidyenc

import (
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"sync"
)

type Encoder struct {
	w        io.Writer
	m        Meta
	hWritten bool

	crc        uint32
	lineLength int
	raw        bool // Encode without yenc headers
	column     int
	processed  int64

	buf     []byte
	readBuf []byte
	endByte []byte

	writeMu sync.Mutex
}

type EncoderOption func(*Encoder)

// NewEncoder returns a new [Encoder].
// Writes to the returned writer are yEnc encoded and written to w.
//
// It is the caller's responsibility to call Close on the [Encoder] when done.
func NewEncoder(w io.Writer, m Meta, opts ...EncoderOption) (e *Encoder, err error) {
	e = &Encoder{
		lineLength: 128,
		endByte:    make([]byte, 0, 1),
	}

	for _, opt := range opts {
		opt(e)
	}

	if err := e.Reset(w, m); err != nil {
		return nil, err
	}

	return
}

// WithLineLength configures the encoded line length, 128 by default. NewEncoder
// returns an error unless it is between 1 and [math.MaxInt32].
func WithLineLength(lineLength int) EncoderOption {
	return func(e *Encoder) {
		e.lineLength = lineLength
	}
}

// WithRaw option encodes without writing yenc headers
func WithRaw() EncoderOption {
	return func(e *Encoder) {
		e.raw = true
	}
}

// Reset discards the [Encoder] e's state and makes it equivalent to the
// result of its original state from [NewEncoder], but writing to w instead.
// This permits reusing a [Encoder] rather than allocating a new one.
func (e *Encoder) Reset(w io.Writer, meta Meta) error {
	if e.lineLength < 1 || e.lineLength > math.MaxInt32 {
		return errLineLength
	}
	if !e.raw {
		if err := meta.validate(); err != nil {
			return err
		}
	}

	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	e.w = w
	e.m = meta
	e.hWritten = false
	e.crc = 0
	e.endByte = e.endByte[:0]
	e.column = 0
	e.processed = 0

	return nil
}

var (
	errWriterNil  = errors.New("writer is nil")
	errLineLength = errors.New("line length is not between 1 and 2147483647")
)

// Write writes a yEnc encoded form of p to the underlying [io.Writer]. The
// encoded bytes are not necessarily flushed until the [Encoder] is closed.
func (e *Encoder) Write(p []byte) (n int, err error) {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	return e.write(p)
}

const readFromSize = 32 * 1024

// ReadFrom reads from r until EOF or error, encoding the data as [Encoder.Write]
// would, using a buffer the [Encoder] keeps across calls and resets. It
// implements [io.ReaderFrom], so [io.Copy] does not allocate its own buffer.
// Writes and Close block until ReadFrom returns.
func (e *Encoder) ReadFrom(r io.Reader) (n int64, err error) {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	if e.w == nil {
		return 0, errWriterNil
	}

	if e.readBuf == nil {
		e.readBuf = make([]byte, readFromSize)
	}

	for {
		nr, rerr := r.Read(e.readBuf)
		if nr > 0 {
			n += int64(nr)
			if _, err := e.write(e.readBuf[:nr]); err != nil {
				return n, err
			}
		}
		if rerr == io.EOF {
			return n, nil
		}
		if rerr != nil {
			return n, rerr
		}
	}
}

func (e *Encoder) write(p []byte) (n int, err error) {
	if e.w == nil {
		return 0, errWriterNil
	}

	n = len(p)

	e.crc = crcUpdate(e.crc, p)

	if !e.raw {
		if _, err := e.writeHeader(); err != nil {
			return 0, err
		}
	}

	if len(p) > 0 {
		// Previous Write ended with a space or tab, so we need to include it (without escaping)
		if len(e.endByte) > 0 {
			if _, err := e.w.Write(e.endByte); err != nil {
				return 0, err
			}
			e.endByte = e.endByte[:0]
		}

		e.processed += int64(len(p))

		if grow := maxLength(len(p), e.lineLength) - len(e.buf); grow > 0 {
			e.buf = append(e.buf, make([]byte, grow)...)
		}

		buf := e.buf

		encoded := encodeIncremental(e.lineLength, &e.column, p, buf, false)

		length := len(encoded)

		if length > 0 {
			// If the last character is '\t' or ' ' then if this is the last write it will need escaping.
			// Therefore, save the byte for the next call to Write or Close.
			if encoded[length-1] == '\t' || encoded[length-1] == ' ' {
				e.endByte = append(e.endByte, encoded[length-1])
				buf = encoded[:length-1]
			} else {
				buf = encoded[:length]
			}

			if len(buf) > 0 {
				if _, err = e.w.Write(buf); err != nil {
					return 0, err
				}
			}
		}
	}

	return
}

// Close flushes any pending output from the encoder and writes the trailing header.
// It is an error to call Write after calling Close.
func (e *Encoder) Close() error {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()

	if e.w == nil {
		return errWriterNil
	}
	defer func() { e.w = nil }()

	b := e.buf[:0]
	if len(e.endByte) > 0 {
		b = append(b, '=', e.endByte[0]+64)
	}
	if !e.raw {
		b = append(b, "\r\n=yend size="...)
		b = strconv.AppendInt(b, e.m.PartSize, 10)
		b = append(b, " part="...)
		b = strconv.AppendInt(b, e.m.PartNumber, 10)
		b = append(b, " pcrc32="...)
		b = appendHex32(b, e.crc)
		b = append(b, "\r\n"...)
	}
	e.keepBuf(b)

	if len(b) > 0 {
		if _, err := e.w.Write(b); err != nil {
			return err
		}
	}

	if !e.raw {
		if e.processed != e.m.PartSize {
			return fmt.Errorf(
				"[rapidyenc] encode header has part size %d but actually encoded %d bytes",
				e.m.PartSize, e.processed,
			)
		}
	}

	return nil
}

func (e *Encoder) writeHeader() (int, error) {
	if e.hWritten {
		return 0, nil
	}

	e.hWritten = true

	b := append(e.buf[:0], "=ybegin part="...)
	b = strconv.AppendInt(b, e.m.PartNumber, 10)
	b = append(b, " total="...)
	b = strconv.AppendInt(b, e.m.TotalParts, 10)
	b = append(b, " line="...)
	b = strconv.AppendInt(b, int64(e.lineLength), 10)
	b = append(b, " size="...)
	b = strconv.AppendInt(b, e.m.FileSize, 10)
	b = append(b, " name="...)
	b = append(b, e.m.FileName...)
	b = append(b, "\r\n=ypart begin="...)
	b = strconv.AppendInt(b, e.m.Begin(), 10)
	b = append(b, " end="...)
	b = strconv.AppendInt(b, e.m.End(), 10)
	b = append(b, "\r\n"...)
	e.keepBuf(b)

	return e.w.Write(b)
}

// keepBuf keeps b's backing array as e.buf when appending to e.buf grew it.
func (e *Encoder) keepBuf(b []byte) {
	if cap(b) > cap(e.buf) {
		e.buf = b[:cap(b)]
	}
}

func appendHex32(b []byte, v uint32) []byte {
	const digits = "0123456789abcdef"
	for shift := 28; shift >= 0; shift -= 4 {
		b = append(b, digits[v>>shift&0xf])
	}
	return b
}

// maxLength returns the maximum possible length of yEnc encoded output given the length of the unencoded data and line length.
// maxLength also includes additional padding needed by the rapidyenc implementation.
func maxLength(length, lineLength int) int {
	ret := length * 2 // all characters escaped
	ret += 2          // allocation for offset and that a newline may occur early
	ret += 64         // allocation for YMM overflowing

	// add newlines, considering the possibility of all chars escaped
	if lineLength == 128 {
		// optimize common case
		return ret + 2*(length>>6)
	}
	return ret + 2*((length*2)/lineLength)
}
