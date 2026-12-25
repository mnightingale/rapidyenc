package rapidyenc

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeBody hands body to dest in pieces of at most size bytes, as a decoder does.
func writeBody(dest *bodyDestination, body []byte, size int) {
	for len(body) > 0 {
		out := dest.room(min(size, len(body)))
		n := copy(out, body[:min(size, len(body))])
		dest.keep(out[:n])
		body = body[n:]
	}
}

func TestBodyDestinationPlacement(t *testing.T) {
	part := bodyRange{start: 500, end: 600, dataSize: 100}
	unknown := bodyRange{end: -1}
	file := bodyRange{end: 1000}
	invalid := bodyRange{invalid: "no range"}

	type body struct {
		ranges []bodyRange
		size   int
	}
	cases := []struct {
		name     string
		sinkEnd  int64
		bodies   []body
		min, max int64
		refused  bool
	}{
		{"part", 1000, []body{{[]bodyRange{part}, 100}}, 500, 600, false},
		{"part that ends at the sink's end", 600, []body{{[]bodyRange{part}, 100}}, 500, 600, false},
		{"part that ends past the sink's end", 599, []body{{[]bodyRange{part}, 100}}, 0, 0, true},
		{"part that is empty and ends past the sink's end", 599, []body{{[]bodyRange{part}, 0}}, 0, 0, true},
		{"bytes past the part's end", 1000, []body{{[]bodyRange{part}, 150}}, 500, 600, false},
		{"bytes past the part's and the sink's end", 600, []body{{[]bodyRange{part}, 150}}, 500, 600, true},
		{"unknown end", 0, []body{{[]bodyRange{unknown}, 100}}, 0, 100, false},
		{"unknown end, bytes past the sink's end", 50, []body{{[]bodyRange{unknown}, 100}}, 0, 50, true},
		{"later headers move the body", 1000, []body{{[]bodyRange{unknown, part}, 100}}, 500, 600, false},
		{"only the last headers have to fit", 600, []body{{[]bodyRange{file, part}, 100}}, 500, 600, false},
		{"invalid", 0, []body{{[]bodyRange{invalid}, 100}}, 0, 0, true},
		{"invalid, then a part", 0, []body{{[]bodyRange{invalid, part}, 100}}, 0, 0, true},
		{"second body", 0, []body{{[]bodyRange{unknown}, 100}, {[]bodyRange{part}, 100}}, 0, 100, true},
		{"second body after an empty one", 0, []body{{[]bodyRange{unknown}, 0}, {[]bodyRange{part}, 100}}, 0, 0, true},
	}

	for _, tc := range cases {
		for _, size := range []int{1, 1024} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, size), func(t *testing.T) {
				sink := new(recordingWriterAt)
				dest := bodyDestination{settings: new(decodeSettings)}
				dest.useSink(sink, tc.sinkEnd)

				var all []byte
				for i, body := range tc.bodies {
					for _, r := range body.ranges {
						dest.place(r)
					}
					decoded := bytes.Repeat([]byte{byte('a' + i)}, body.size)
					writeBody(&dest, decoded, size)
					dest.endBody()
					all = append(all, decoded...)
				}

				var resp Response
				dest.fill(&resp)
				require.Equal(t, tc.refused, resp.SinkFailed)
				if tc.refused {
					require.ErrorIs(t, resp.SinkError, ErrNotPlaced)
				} else {
					require.NoError(t, resp.SinkError)
				}
				require.Equal(t, tc.min, sink.min)
				require.Equal(t, tc.max, sink.max)
				require.Nil(t, resp.Data)
				require.Equal(t, int64(len(all)), resp.Metadata.BytesProduced)
				require.Equal(t, crc32.ChecksumIEEE(all), resp.Metadata.CRC)
			})
		}
	}
}

// Headers can still move a body until it has bytes or ends, so a range past the
// sink's end is not refused before that.
func TestBodyDestinationRefusesRangeWhenBodyEnds(t *testing.T) {
	dest := bodyDestination{settings: new(decodeSettings)}
	dest.useSink(new(recordingWriterAt), 100)
	dest.place(bodyRange{end: 200})
	require.NoError(t, dest.sinkErr)
	dest.endBody()
	require.ErrorIs(t, dest.sinkErr, ErrNotPlaced)
}

func TestBodyDestinationWithoutOffsetIgnoresSink(t *testing.T) {
	sink := new(recordingWriterAt)
	dest := bodyDestination{settings: new(decodeSettings)}
	dest.useSink(sink, 10)
	dest.place(bodyRange{noOffset: true})
	writeBody(&dest, []byte("longer than the sink"), 7)
	dest.endBody()

	var resp Response
	dest.fill(&resp)
	require.Equal(t, "longer than the sink", string(resp.Data))
	require.False(t, resp.SinkFailed)
	require.Zero(t, sink.writes)
}

// However large the headers say the body is, data holds up to maxBodySize bytes
// and never has capacity for more, and one more byte discards the body.
func TestBodyDestinationDataLimit(t *testing.T) {
	body := bytes.Repeat([]byte("abcdefg"), maxBodySize/7+1)[:maxBodySize]
	for _, dataSize := range []int64{0, 100_000, maxBodySize, math.MaxInt64} {
		for _, size := range []int{4093, maxBodySize} {
			t.Run(fmt.Sprintf("%d/%d", dataSize, size), func(t *testing.T) {
				dest := bodyDestination{settings: new(decodeSettings)}
				dest.place(bodyRange{end: dataSize, dataSize: dataSize})
				writeBody(&dest, body, size)

				var resp Response
				dest.fill(&resp)
				require.True(t, bytes.Equal(body, resp.Data))
				require.Equal(t, maxBodySize, cap(resp.Data))
				require.Equal(t, int64(maxBodySize), resp.Metadata.BytesProduced)
				require.Equal(t, crc32.ChecksumIEEE(body), resp.Metadata.CRC)

				writeBody(&dest, []byte("x"), 1)
				writeBody(&dest, body, size)
				dest.fill(&resp)
				require.True(t, dest.oversized)
				require.Empty(t, resp.Data)
				require.Zero(t, resp.Metadata.BytesProduced)
				require.Zero(t, resp.Metadata.CRC)
			})
		}
	}
}
