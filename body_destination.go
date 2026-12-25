package rapidyenc

import (
	"fmt"
	"io"
)

// bodyDestination is where the decoded body of one response goes: into data, or
// to the sink its request was given. It bounds the body there and keeps the size
// and CRC of what was decoded.
//
// Decoded bytes are handed over in two steps: room gives somewhere to decode to,
// and keep takes what was decoded there.
type bodyDestination struct {
	settings  *decodeSettings
	sink      io.WriterAt // where the body goes instead of data, if set
	sinkEnd   int64       // bound given to WithSinkEnd, 0 for none
	sinkErr   error       // why the body did not reach the sink
	placed    bodyRange   // the range of the latest headers
	sinkLimit int64       // sink position no write reaches, -1 for none
	hasRange  bool        // place was given a range the sink could take
	settled   bool        // placed can no longer change
	data      []byte
	produced  int64 // bytes decoded
	crc       uint32
	oversized bool // the body outgrew maxBodySize and was discarded
}

// bodyRange is the part of a file that a body's headers say it holds.
type bodyRange struct {
	start    int64
	end      int64  // -1 when the headers do not say
	dataSize int64  // size to make room for in data, 0 when unknown
	noOffset bool   // the format has no offsets, so the body always goes to data
	invalid  string // why the headers give the body no safe place in a sink, if they don't
}

const (
	maxBodySize       = 10 * 1024 * 1024 // 10 MiB
	yencMinBufferSize = 1024
)

// useSink sends the body to sink, if it is not nil, instead of data.
func (b *bodyDestination) useSink(sink io.WriterAt, end int64) {
	b.sink, b.sinkEnd = sink, end
}

// place gives the range from the headers of the next body. Headers that follow
// others before the body has bytes or ends move the body. Only the first body of a
// response is written to a sink.
func (b *bodyDestination) place(r bodyRange) {
	b.placed = r
	if r.noOffset {
		b.sink = nil
	}
	if b.sink == nil {
		return
	}
	switch {
	case r.invalid != "":
		b.refuse(r.invalid)
	case b.settled:
		b.refuse("a second body in one response")
	default:
		b.hasRange = true
	}
}

// settle fixes where in the sink the body goes and how far it may run.
func (b *bodyDestination) settle() {
	if b.sink == nil || !b.hasRange || b.settled {
		return
	}
	b.settled = true
	b.sinkLimit = b.placed.end
	if b.sinkEnd > 0 {
		if b.placed.end > b.sinkEnd {
			b.refuse(fmt.Sprintf("part ends at %d, past the end of the sink at %d", b.placed.end, b.sinkEnd))
		} else if b.placed.end < 0 {
			b.sinkLimit = b.sinkEnd
		}
	}
}

// refuse stops the body reaching the sink because the headers give it no safe
// place there.
func (b *bodyDestination) refuse(reason string) {
	if b.sinkErr == nil {
		b.sinkErr = fmt.Errorf("[rapidyenc] %s: %w", reason, ErrNotPlaced)
	}
}

// endBody ends the body that was placed last, which may have been empty.
func (b *bodyDestination) endBody() {
	b.settle()
}

// room returns space to decode up to n more bytes into. It holds at least one
// byte, but may hold fewer than n. It is the end of data, or scratch for a sink,
// once data holds maxBodySize bytes, or once the body was discarded.
func (b *bodyDestination) room(n int) []byte {
	if b.sink != nil || b.oversized || len(b.data) >= maxBodySize {
		return b.settings.decodeScratch(n)
	}
	b.ensureData()
	if len(b.data) == cap(b.data) {
		b.growData()
	}
	return b.data[len(b.data):min(cap(b.data), maxBodySize)]
}

// keep takes the bytes decoded at the start of what room returned, unless the
// body has outgrown maxBodySize and is being discarded. A sink is bounded by the
// =ypart range and WithSinkEnd instead.
func (b *bodyDestination) keep(decoded []byte) {
	if b.oversized {
		return
	}
	if b.sink != nil {
		b.writeSink(decoded)
	} else {
		if len(b.data)+len(decoded) > maxBodySize {
			b.discard()
			return
		}
		b.data = b.data[:len(b.data)+len(decoded)]
	}
	b.crc = crcUpdate(b.crc, decoded)
	b.produced += int64(len(decoded))
}

// writeSink hands decoded bytes to the sink, up to the body's limit there.
//
// A failure is recorded rather than returned. Returning it would abandon the decoder
// mid-response, leaving the rest of the article to be read as the start of the next
// one, so one failed write would cost the whole connection instead of one article.
// The response is read to its end with the body discarded instead.
func (b *bodyDestination) writeSink(decoded []byte) {
	b.settle()
	if b.sinkErr != nil {
		return
	}

	// Bytes past a part's declared end are dropped and reported by the size check;
	// running past the end of the sink fails the write
	pastEnd := false
	if b.sinkLimit >= 0 {
		maxBytes := b.sinkLimit - b.placed.start
		allowed := max(0, maxBytes-b.produced)
		if int64(len(decoded)) > allowed {
			decoded = decoded[:allowed]
			pastEnd = b.sinkLimit == b.sinkEnd
		}
	}

	if len(decoded) > 0 {
		_, b.sinkErr = b.sink.WriteAt(decoded, b.placed.start+b.produced)
	}
	if b.sinkErr == nil && pastEnd {
		b.refuse(fmt.Sprintf("body runs past the end of the sink at %d", b.sinkEnd))
	}
}

// ensureData allocates data on first use, sized from the =ypart range. The
// =ybegin size is not used, so a body without =ypart starts at yencMinBufferSize
// and grows as it is decoded.
//
// data is handed to the caller and keeps its capacity for the lifetime of the
// response, so any growth beyond the decoded length is overhead the caller cannot
// reclaim.
func (b *bodyDestination) ensureData() {
	if b.data != nil {
		return
	}
	// Clamp before the margin is added; a header size near MaxInt64 would
	// overflow, and int() would truncate on a 32-bit platform
	size := int(min(b.placed.dataSize, maxBodySize)) + 64 // small margin to see the end of yEnc data
	size = min(max(size, yencMinBufferSize), maxBodySize)

	if b.settings.dataFunc != nil && !b.placed.noOffset {
		b.data = b.settings.dataFunc()[:0]
	}
	if cap(b.data) < size {
		b.data = make([]byte, 0, size)
	}
}

// growData gives full data more capacity, up to maxBodySize.
func (b *bodyDestination) growData() {
	grown := make([]byte, len(b.data), min(2*cap(b.data), maxBodySize))
	copy(grown, b.data)
	b.data = grown
}

// discard drops a body that has outgrown maxBodySize. The rest of it is still
// decoded, to stay in step, but not kept.
func (b *bodyDestination) discard() {
	b.oversized = true
	b.data = b.data[:0]
	b.produced = 0
	b.crc = 0
}

// fill puts the body, or how it reached the sink, into r.
func (b *bodyDestination) fill(r *Response) {
	r.Data = b.data
	r.SinkFailed = b.sinkErr != nil
	r.SinkError = b.sinkErr
	r.Metadata.BytesProduced = b.produced
	r.Metadata.CRC = b.crc
}
