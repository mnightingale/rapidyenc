package rapidyenc

import (
	"errors"
	"fmt"
	"io"
	"sync"
)

type Decoder struct {
	r        io.Reader
	rb       readBuffer
	settings decodeSettings
	parser   responseParser

	// Guards the request queue, which is the only state a second goroutine
	// touches: a sender calling Expect, a monitor calling Pending, a supervisor
	// calling ClearExpected. It is not held across decoding.
	mu             sync.Mutex
	pending        []pendingRequest // requests sent, responses not yet decoded
	inFlight       any              // request whose response is being decoded now, or was cut short
	hasInFlight    bool             // inFlight is set; a request may itself be nil
	inFlightFailed bool             // a stream error cut the in-flight response short

	readErr   error // error returned alongside buffered bytes, surfaced once they run out
	streamErr error // returned by every Next after a stream error
}

// A request that has been sent and whose response has not been decoded yet.
//
// Held in the Decoder so a response cannot be paired with the wrong request. A queue
// kept alongside by the caller can fall out of step, and the damage that does is
// silent: one article's bytes written into another article's file at a plausible
// offset.
type pendingRequest struct {
	request any
	sink    io.WriterAt // written at the offset the headers declare
	sinkEnd int64       // nothing is written at or past this position when above 0
}

// ExpectOption configures a request recorded with Expect.
type ExpectOption struct {
	sinkEnd int64
}

// WithSinkEnd bounds the sink to end bytes, the size of the file an io.WriterAt is
// writing, so a header cannot direct writes past it. A body whose =ypart range ends
// past end is not written at all, and no write reaches end or beyond.
func WithSinkEnd(end int64) ExpectOption {
	return ExpectOption{sinkEnd: end}
}

// decodeSettings are what a Response needs from its connection while it decodes.
type decodeSettings struct {
	statusLineConsumed bool // Has the caller already consumed the status line; if so trust that it is a multiline response
	dataFunc           func() []byte
	scratch            []byte // decode target for output that does not go straight into Response.Data
}

// decodeScratch returns a reusable buffer of exactly n bytes to decode into.
func (s *decodeSettings) decodeScratch(n int) []byte {
	if cap(s.scratch) < n {
		s.scratch = make([]byte, n)
	}
	return s.scratch[:n]
}

type DecoderOption func(d *Decoder)

func NewDecoder(r io.Reader, opts ...DecoderOption) *Decoder {
	d := &Decoder{r: r}

	for _, opt := range opts {
		opt(d)
	}

	return d
}

// WithStatusLineAlreadyRead the decoder assumes the stream is positioned at the start of a multiline response body and
// the caller has already consumed the first line of the response
func WithStatusLineAlreadyRead() DecoderOption {
	return func(d *Decoder) {
		d.settings.statusLineConsumed = true
	}
}

// WithBufferSize allows the caller to customise the size of the internal buffer used by the decoder
func WithBufferSize(size int) DecoderOption {
	return func(d *Decoder) {
		d.rb = readBuffer{buf: make([]byte, max(1024, size))}
	}
}

// WithDataFunc allows a function to be called when responses need a []byte, for example from a sync.Pool to
// reduce GC pressure. A buffer larger than 10 MiB does not raise the limit on Response.Data, see ErrBodyTooLarge.
func WithDataFunc(dataFunc func() []byte) DecoderOption {
	return func(d *Decoder) {
		d.settings.dataFunc = dataFunc
	}
}

// Expect records that a request has been sent so its response can be paired with it.
// Calls must be in the order the requests were sent; the response is paired with the
// oldest unanswered request and returned as Response.Request.
//
// sink is where the decoded body goes, or nil to collect it into Response.Data as
// usual. The body is written at the offset the yEnc headers declare, so parts fetched
// out of order on separate connections each land in the right place, and
// Response.Data is left nil. Sequential adapts an io.Writer for a body with no
// meaningful offset.
//
// Bodies larger than the read buffer are written in pieces. A failed write does not
// abort the response: the rest of it still has to be read or the connection is left
// mid-article, so the body is discarded and the failure reported as
// Response.SinkFailed and Response.SinkError once the response completes.
//
// A body is not written when the headers give it no safe place in the sink: an
// =ypart without a valid range, a range that ends past WithSinkEnd, or a second body
// in the same response. That is reported as a failed write, with a SinkError that
// wraps ErrNotPlaced.
//
// uuencoded responses carry no offset for a part to be placed at, so a sink is
// ignored for those and Response.Data is populated as usual.
func (d *Decoder) Expect(request any, sink io.WriterAt, opts ...ExpectOption) {
	pending := pendingRequest{request: request, sink: sink}
	for _, opt := range opts {
		if opt.sinkEnd != 0 {
			pending.sinkEnd = opt.sinkEnd
		}
	}

	d.mu.Lock()
	d.pending = append(d.pending, pending)
	d.mu.Unlock()
}

// Sequential adapts w to a sink for Expect, for a body with no meaningful offset
// such as an XZVER or XZHDR response, or a destination that cannot seek. Writes must
// start at 0 and each continue where the last ended; any other offset fails with
// ErrNotSequential and nothing reaches w. Use one per request.
func Sequential(w io.Writer) io.WriterAt {
	return &sequential{w: w}
}

type sequential struct {
	w    io.Writer
	next int64
}

func (s *sequential) WriteAt(p []byte, off int64) (int, error) {
	if off != s.next {
		return 0, fmt.Errorf("[rapidyenc] write at %d, expected %d: %w", off, s.next, ErrNotSequential)
	}
	n, err := s.w.Write(p)
	s.next += int64(n)
	return n, err
}

// ClearExpected forgets every request still awaiting a response, for a connection
// being reset, including one whose response a stream error cut short. A response
// already being decoded keeps the request and sink it was paired with.
func (d *Decoder) ClearExpected() {
	d.mu.Lock()
	clear(d.pending)
	d.pending = d.pending[:0]
	if d.inFlightFailed {
		d.inFlight = nil
		d.hasInFlight = false
		d.inFlightFailed = false
	}
	d.mu.Unlock()
}

// Expected is how many requests recorded with Expect have not been answered yet,
// including the one whose response is arriving now. Counting only unpaired requests
// would report a pipelined connection as idle while it is still receiving, because
// the request is paired as soon as the first byte of its response shows up.
func (d *Decoder) Expected() int {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.hasInFlight {
		return len(d.pending) + 1
	}

	return len(d.pending)
}

// Pending is the requests still awaiting a response, oldest first, including the one
// whose response is arriving now. A caller needs these to say what a connection is
// fetching and to hand the outstanding articles back to its own queue when a
// connection is reset.
func (d *Decoder) Pending() []any {
	d.mu.Lock()
	defer d.mu.Unlock()

	requests := make([]any, 0, len(d.pending)+1)
	if d.hasInFlight {
		requests = append(requests, d.inFlight)
	}
	for _, pending := range d.pending {
		requests = append(requests, pending.request)
	}

	return requests
}

var (
	ErrDataMissing    = errors.New("no binary data")
	ErrDataCorruption = errors.New("data corruption detected") // io.EOF or ".\r\n" reached before =yend
	ErrCrcMismatch    = errors.New("crc32 mismatch")
	// ErrBodyTooLarge is returned, wrapped, for a body larger than 10 MiB
	// decoded into Response.Data. A yEnc body streamed to a sink is not limited.
	// The body is discarded and the response is read to its end, so the next
	// response can still be decoded.
	ErrBodyTooLarge = fmt.Errorf("body too large: %w", ErrDataCorruption)
	// ErrNotPlaced is wrapped by Response.SinkError when the headers give a body no
	// safe place in the sink, so none of it was written.
	ErrNotPlaced = errors.New("body has no safe place in the sink")
	// ErrNotSequential is wrapped by Response.SinkError when a sink made by
	// Sequential is given a body that does not start at 0 and run in order.
	ErrNotSequential = errors.New("sequential sink written out of order")
)

// pair gives response the oldest unanswered request. Responses come back in the
// order the requests went out, so that request is the one it answers.
func (d *Decoder) pair(response *Response) {
	d.mu.Lock()
	if len(d.pending) > 0 {
		pending := d.pending[0]
		// Shifted down so the backing array is reused; the queue is only as
		// deep as the pipeline
		n := copy(d.pending, d.pending[1:])
		d.pending[n] = pendingRequest{} // the backing array outlives the entry
		d.pending = d.pending[:n]
		d.inFlight = pending.request
		d.hasInFlight = true
		response.Request = pending.request
		d.parser.dest.useSink(pending.sink, pending.sinkEnd)
	}
	d.mu.Unlock()
}

// Next reads from r until a complete response is decoded.
// If r is a net.Conn, the caller is responsible for settings deadlines.
//
// An error about the content of a finished response, such as a CRC mismatch, is
// returned with the response, and the next call goes on to the next response.
// Any other error leaves the connection out of step: it is returned, with the
// response so far when one had started, and every later call returns it again
// without reading. The request that response answers stays in Pending until
// ClearExpected. A reader that ends between responses gives io.EOF, and one that
// ends inside a response gives io.ErrUnexpectedEOF.
func (d *Decoder) Next() (*Response, error) {
	if d.streamErr != nil {
		return nil, d.streamErr
	}

	response := &Response{}
	started, err := d.readResponse(response)
	finished := d.parser.eof
	d.parser.dest.fill(response)
	d.parser.reset(nil, nil)

	if finished {
		d.mu.Lock()
		d.inFlight = nil
		d.hasInFlight = false
		d.mu.Unlock()
		return response, err
	}

	if !started {
		response = nil
	} else {
		d.mu.Lock()
		d.inFlightFailed = d.hasInFlight
		d.mu.Unlock()
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
	}
	d.streamErr = err

	return response, err
}

type Format int

const (
	FormatUnknown Format = iota
	FormatYenc
	FormatUU
)

// decodeState is where a body decoder is in the stream: the values refer to the
// previously seen characters, which influence how some sequences need to be handled.
//
// The shorthands represent:
// CR (\r), LF (\n), EQ (=), DT (.)
type decodeState int

const (
	stateCRLF decodeState = iota
	stateEQ
	stateCR
	stateNone
	stateCRLFDT
	stateCRLFDTCR
	stateCRLFEQ // may actually be "\r\n.=" in raw Decoder
)

// decodeEnd is whether incremental decoding reached the end of the yEnc data
type decodeEnd int

const (
	endNone    decodeEnd = iota // end not reached
	endControl                  // \r\n=y sequence found, src points to byte after 'y'
	endArticle                  // \r\n.\r\n sequence found, src points to byte after last '\n'
)

var (
	errDestinationTooSmall = errors.New("destination must be at least the length of source")
)

// maxEmptyReads is how many reads in a row may return no data and no error before
// the reader is taken to be stuck, as in bufio.
const maxEmptyReads = 100

// readResponse reads from d.r and feeds response until it is complete. Bytes a
// read returns are always fed before the error that came with them is acted on.
// The response is paired with its request when its first byte is available;
// started reports whether that happened.
func (d *Decoder) readResponse(response *Response) (started bool, err error) {
	rb := &d.rb
	rb.init()
	d.parser.reset(response, &d.settings)

	empty := 0
	for {
		if rb.start < rb.end {
			if !started {
				started = true
				d.pair(response)
			}
			consumed, done, err := d.parser.feed(rb.window())
			rb.advance(consumed)
			if err != nil {
				return started, err
			}
			if done {
				return started, nil
			}
			if consumed > 0 && rb.start < rb.end {
				continue
			}
			// Keep what is left of a partial line at the front so the next read
			// appends to it.
			rb.compact()
		}

		if d.readErr != nil {
			return started, d.readErr
		}

		var n int
		n, d.readErr = rb.readMore(d.r)
		if n == 0 && d.readErr == nil {
			empty++
			if empty == maxEmptyReads {
				return started, io.ErrNoProgress
			}
			continue
		}
		empty = 0
	}
}
