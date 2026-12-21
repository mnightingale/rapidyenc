package rapidyenc

import "io"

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
	SinkError error
	sink      io.WriterAt // where the body goes instead of Data, if set
	sinkEnd   int64       // bound given to WithSinkEnd, 0 for none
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
