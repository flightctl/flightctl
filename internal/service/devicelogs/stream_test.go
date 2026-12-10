package devicelogs

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink"
	wire "github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testBudget = 2 * time.Second

// testCeiling stands in for wire.ResponseByteCeiling where a test is not
// about the ceiling. It is large enough that nothing here reaches it.
const testCeiling = 1 << 20

func dataRecord(t *testing.T, payload wire.Payload) agentlink.Record {
	t.Helper()
	raw, err := agentlink.EncodeLinkResponse(wire.EncodeResponse(payload))
	require.NoError(t, err)
	return agentlink.Record{Kind: agentlink.RecordData, Payload: raw}
}

func resultRecord(code protocol.Code, message string) agentlink.Record {
	return agentlink.Record{Kind: agentlink.RecordResult, Status: agentlink.NewStatus(code, message)}
}

// recorded feeds a closed channel of records, which is what every retrieval
// that has already finished looks like from the stream's side.
func recorded(records ...agentlink.Record) <-chan agentlink.Record {
	ch := make(chan agentlink.Record, len(records))
	for _, record := range records {
		ch <- record
	}
	close(ch)
	return ch
}

// drain reads a stream to its end.
func drain(t *testing.T, stream *Stream) []Record {
	t.Helper()
	var out []Record
	for {
		record, ok := stream.Next(context.Background())
		if !ok {
			return out
		}
		out = append(out, record)
		require.Less(t, len(out), 100, "the stream did not end")
	}
}

func TestOpenStreamErrorTiming(t *testing.T) {
	t.Run("When the first message is a failure it should be reported before the header and open no stream", func(t *testing.T) {
		closed := false
		stream, status := openStream(context.Background(),
			recorded(resultRecord(protocol.CodeSourceNotFound, "no such unit")),
			func() { closed = true }, testBudget, testCeiling)

		assert.Nil(t, stream, "a pre-header failure must not commit the response to 200")
		assert.Equal(t, int32(http.StatusNotFound), status.Code)
		assert.Equal(t, ReasonSourceNotFound, status.Reason)
		assert.True(t, closed, "a request that produced nothing must still be released")
	})

	t.Run("When content arrives first it should open a stream and commit the status", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "first line\n"}),
				resultRecord(protocol.CodeOK, ""),
			),
			func() {}, testBudget, testCeiling)

		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, stream)
		records := drain(t, stream)
		require.Len(t, records, 1)
		assert.Equal(t, "first line\n", records[0].Content)
		assert.False(t, records[0].Terminal())
	})

	t.Run("When a failure follows content it should arrive in band and leave the status at 200", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "partial\n"}),
				resultRecord(protocol.CodeRetrievalFailed, "journalctl exited with signal 9"),
			),
			func() {}, testBudget, testCeiling)

		require.Equal(t, int32(http.StatusOK), status.Code, "the header was already sent, so it cannot be rewritten")
		records := drain(t, stream)
		require.Len(t, records, 2)
		assert.Equal(t, "partial\n", records[0].Content)

		require.True(t, records[1].Terminal())
		assert.Equal(t, int32(http.StatusBadGateway), records[1].Status.Code)
		assert.Equal(t, ReasonRetrievalFailed, records[1].Status.Reason)
		assert.False(t, records[1].Truncated, "a failure is never a truncation")
		assert.Empty(t, records[1].Content)
	})

	t.Run("When the byte ceiling is reported after content it should carry 413 in band and keep HTTP 200", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "a lot of text\n"}),
				resultRecord(protocol.CodeResponseTooLarge, "the response would exceed the ceiling"),
			),
			func() {}, testBudget, testCeiling)

		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 2)
		assert.Equal(t, int32(http.StatusRequestEntityTooLarge), records[1].Status.Code)
		assert.Equal(t, ReasonResponseTooLarge, records[1].Status.Reason)
		assert.False(t, records[1].Truncated)
	})
}

func TestOpenStreamEmptySuccess(t *testing.T) {
	t.Run("When a valid source has no matching content it should be one empty record and no error", func(t *testing.T) {
		// The agent sends no data message for an empty selection, just OK.
		// That is a success, so it must not present as 204 or as a 404 that a
		// caller could not tell from a missing source.
		stream, status := openStream(context.Background(),
			recorded(resultRecord(protocol.CodeOK, "")), func() {}, testBudget, testCeiling)

		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, stream)

		records := drain(t, stream)
		require.Len(t, records, 1)
		assert.Equal(t, "", records[0].Content)
		assert.False(t, records[0].Terminal(), "an empty success carries no error reason")
	})

	t.Run("When a retrieval succeeds it should end with no terminal record", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "one\n"}),
				dataRecord(t, wire.Payload{Content: "two\n"}),
				resultRecord(protocol.CodeOK, ""),
			),
			func() {}, testBudget, testCeiling)

		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 2)
		for _, record := range records {
			assert.False(t, record.Terminal(), "success is content records alone")
		}
	})
}

func TestOpenStreamFlags(t *testing.T) {
	t.Run("When the agent sets the content flags they should reach the caller unchanged", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "", BacklogComplete: true}),
				dataRecord(t, wire.Payload{Content: "live\n", Rotated: true}),
				dataRecord(t, wire.Payload{Content: "last\n", Truncated: true}),
				resultRecord(protocol.CodeOK, ""),
			),
			func() {}, testBudget, testCeiling)

		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 3)
		assert.True(t, records[0].BacklogComplete)
		assert.True(t, records[1].Rotated)
		assert.True(t, records[2].Truncated)
	})
}

func TestOpenStreamFaults(t *testing.T) {
	t.Run("When the channel closes with no record at all it should be a pre-header failure", func(t *testing.T) {
		stream, status := openStream(context.Background(), recorded(), func() {}, testBudget, testCeiling)
		assert.Nil(t, stream)
		assert.Equal(t, int32(http.StatusBadGateway), status.Code)
		assert.Equal(t, ReasonRetrievalFailed, status.Reason)
	})

	t.Run("When the channel closes after content with no result it should end with a terminal failure", func(t *testing.T) {
		// Ending the body silently here would present a truncated snapshot as
		// a complete one, which is the one thing a log reader must not be told.
		stream, status := openStream(context.Background(),
			recorded(dataRecord(t, wire.Payload{Content: "partial\n"})), func() {}, testBudget, testCeiling)

		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 2)
		require.True(t, records[1].Terminal())
		assert.Equal(t, ReasonRetrievalFailed, records[1].Status.Reason)
	})

	t.Run("When the first payload cannot be decoded it should be a pre-header failure", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(agentlink.Record{Kind: agentlink.RecordData, Payload: json.RawMessage(`{"nope":1}`)}),
			func() {}, testBudget, testCeiling)

		assert.Nil(t, stream)
		assert.Equal(t, int32(http.StatusBadGateway), status.Code)
		assert.Equal(t, ReasonRetrievalFailed, status.Reason)
	})

	t.Run("When a later payload cannot be decoded it should end the stream in band", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "good\n"}),
				agentlink.Record{Kind: agentlink.RecordData, Payload: json.RawMessage(`not json`)},
			),
			func() {}, testBudget, testCeiling)

		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 2)
		require.True(t, records[1].Terminal())
		assert.Equal(t, ReasonRetrievalFailed, records[1].Status.Reason)
	})

	t.Run("When the first message does not arrive within the budget it should be 504 DeviceTimeout", func(t *testing.T) {
		closed := false
		silent := make(chan agentlink.Record)
		start := time.Now()
		stream, status := openStream(context.Background(), silent, func() { closed = true }, 50*time.Millisecond, testCeiling)

		assert.Nil(t, stream)
		assert.Equal(t, int32(http.StatusGatewayTimeout), status.Code)
		assert.Equal(t, ReasonDeviceTimeout, status.Reason)
		assert.True(t, closed, "a request abandoned on the budget must be cancelled on the link")
		assert.Less(t, time.Since(start), testBudget)
	})

	t.Run("When the caller goes away before the first message it should produce a status that is never written", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		closed := false

		stream, status := openStream(ctx, make(chan agentlink.Record), func() { closed = true }, testBudget, testCeiling)
		assert.Nil(t, stream)
		assert.Equal(t, int32(statusCodeClientClosedRequest), status.Code)
		assert.True(t, closed)
	})

	t.Run("When the caller goes away mid-stream it should stop without inventing an outcome", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		records := make(chan agentlink.Record, 1)
		records <- dataRecord(t, wire.Payload{Content: "first\n"})

		stream, status := openStream(ctx, records, func() {}, testBudget, testCeiling)
		require.Equal(t, int32(http.StatusOK), status.Code)

		first, ok := stream.Next(ctx)
		require.True(t, ok)
		assert.Equal(t, "first\n", first.Content)

		cancel()
		_, ok = stream.Next(ctx)
		assert.False(t, ok, "a caller that left is told nothing further")
	})
}

func TestStreamByteCeiling(t *testing.T) {
	t.Run("When the content is exactly the ceiling it should succeed", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "12345"}),
				dataRecord(t, wire.Payload{Content: "67890"}),
				resultRecord(protocol.CodeOK, ""),
			),
			func() {}, testBudget, 10)

		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 2)
		assert.False(t, records[1].Terminal())
	})

	t.Run("When one byte more arrives it should fail in band", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "12345"}),
				dataRecord(t, wire.Payload{Content: "678901"}),
				resultRecord(protocol.CodeOK, ""),
			),
			func() {}, testBudget, 10)

		// The header is already committed, so the ceiling can only be
		// reported as the stream's last record.
		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 2)
		assert.Equal(t, "12345", records[0].Content)
		require.True(t, records[1].Terminal())
		assert.Equal(t, ReasonResponseTooLarge, records[1].Status.Reason)
		assert.Equal(t, int32(http.StatusRequestEntityTooLarge), records[1].Status.Code)
	})

	t.Run("When the record that crosses the ceiling arrives it should not be delivered in part", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "1234567890ab"}),
				resultRecord(protocol.CodeOK, ""),
			),
			func() {}, testBudget, 10)

		// Nothing has been written yet, so this one is still pre-header.
		assert.Nil(t, stream)
		assert.Equal(t, int32(http.StatusRequestEntityTooLarge), status.Code)
		assert.Equal(t, ReasonResponseTooLarge, status.Reason)
	})

	t.Run("When the ceiling is crossed it should not be reported as a truncation", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "12345"}),
				dataRecord(t, wire.Payload{Content: "678901"}),
			),
			func() {}, testBudget, 10)

		require.Equal(t, int32(http.StatusOK), status.Code)
		for _, record := range drain(t, stream) {
			assert.False(t, record.Truncated,
				"truncated marks a successful line cap and never a ceiling failure")
		}
	})

	t.Run("When a line cap truncation arrives under the ceiling it should stay a success", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "12345", Truncated: true}),
				resultRecord(protocol.CodeOK, ""),
			),
			func() {}, testBudget, 10)

		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 1)
		assert.True(t, records[0].Truncated)
		assert.False(t, records[0].Terminal(), "a truncated response carries no terminal record")
	})
}

func TestStreamByteCeilingCountsDecodedTextOnly(t *testing.T) {
	// Six bytes of decoded content, carried in a message that is larger than
	// them once the envelope's own members are counted. The ceiling admits
	// them, because it is charged for the text and not for how the transport
	// frames it.
	content := "a\tb\x01c\n"
	require.Len(t, content, 6)

	encoded, err := protocol.EncodeResponse("req-1", wire.EncodeResponse(wire.Payload{Content: content}))
	require.NoError(t, err)
	require.Greater(t, len(encoded), len(content),
		"the framed message must be larger than the text for this to test anything")

	stream, status := openStream(context.Background(),
		recorded(
			dataRecord(t, wire.Payload{Content: content}),
			resultRecord(protocol.CodeOK, ""),
		),
		func() {}, testBudget, 6)

	require.Equal(t, int32(http.StatusOK), status.Code)
	records := drain(t, stream)
	require.Len(t, records, 1)
	assert.Equal(t, content, records[0].Content)
}

func TestStreamByteCeilingIsPerResponseAndNotCumulative(t *testing.T) {
	// Separate requests each get the whole ceiling; nothing is summed across
	// them. Two streams built the same way behave identically.
	for i := 0; i < 2; i++ {
		stream, status := openStream(context.Background(),
			recorded(
				dataRecord(t, wire.Payload{Content: "1234567890"}),
				resultRecord(protocol.CodeOK, ""),
			),
			func() {}, testBudget, 10)

		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 1)
		assert.False(t, records[0].Terminal())
	}
}

// TestFileSourceOutcomesReachTheCaller walks every outcome only a file
// retrieval produces from the agent's result to the caller's status, in both
// forms the error-timing rule allows.
//
// Each outcome keeps its own caller-facing name, which is the whole point of
// naming them: a single numeric HTTP status could not tell a caller that the
// path was forbidden rather than absent, or that the file was a directory
// rather than binary, and the remedy differs for each.
func TestFileSourceOutcomesReachTheCaller(t *testing.T) {
	testCases := []struct {
		linkCode   protocol.Code
		reason     string
		httpStatus int32
	}{
		{protocol.CodeSourceNotFound, ReasonSourceNotFound, http.StatusNotFound},
		{protocol.CodeSourceNotPermitted, ReasonSourceNotPermitted, http.StatusBadRequest},
		{protocol.CodeSourceNotRegularFile, ReasonSourceNotRegularFile, http.StatusUnprocessableEntity},
		{protocol.CodeSourceNotTextEncoded, ReasonSourceNotTextEncoded, http.StatusUnprocessableEntity},
		{protocol.CodeSourceNotReadable, ReasonSourceNotReadable, http.StatusUnprocessableEntity},
	}

	for _, tc := range testCases {
		t.Run("When "+tc.reason+" arrives before any content it should be the HTTP status", func(t *testing.T) {
			stream, status := openStream(context.Background(),
				recorded(resultRecord(tc.linkCode, "")), func() {}, testBudget, testCeiling)

			assert.Nil(t, stream, "a pre-header failure must not commit the response to 200")
			assert.Equal(t, tc.httpStatus, status.Code)
			assert.Equal(t, tc.reason, status.Reason)
			assert.NotEmpty(t, status.Message, "an outcome that arrived without a message still has to say something")
		})

		t.Run("When "+tc.reason+" arrives after content it should be the terminal record", func(t *testing.T) {
			stream, status := openStream(context.Background(),
				recorded(dataRecord(t, wire.Payload{Content: "alpha\n"}), resultRecord(tc.linkCode, "late")),
				func() {}, testBudget, testCeiling)

			require.Equal(t, int32(http.StatusOK), status.Code)
			require.NotNil(t, stream)
			records := drain(t, stream)
			require.Len(t, records, 2)
			assert.Equal(t, "alpha\n", records[0].Content)
			require.True(t, records[1].Terminal())
			assert.Equal(t, tc.reason, records[1].Status.Reason)
			assert.Equal(t, tc.httpStatus, records[1].Status.Code,
				"the in-band form carries the status the pre-header form would have had")
		})
	}
}

// TestEmptyFileIsASuccess pins the answer for a valid source with no content:
// one record whose content is empty and no terminal status at all. A 204 or a
// 404 would be indistinguishable from a source that is not there.
func TestEmptyFileIsASuccess(t *testing.T) {
	stream, status := openStream(context.Background(),
		recorded(resultRecord(protocol.CodeOK, "")), func() {}, testBudget, testCeiling)

	require.Equal(t, int32(http.StatusOK), status.Code)
	require.NotNil(t, stream)

	records := drain(t, stream)
	require.Len(t, records, 1)
	assert.Equal(t, "", records[0].Content)
	assert.False(t, records[0].Terminal(), "a successful retrieval carries no status record")
	assert.False(t, records[0].Truncated)
	assert.False(t, records[0].Rotated)
	assert.False(t, records[0].BacklogComplete)
}

// TestFollowRecordsReachTheCaller pins the shapes only a follow produces: the
// backlog-to-live transition, and the marker on the first content read from a
// replacement file.
//
// Neither ends the response. A reader that treated either as terminal would
// stop at the first rotation, which is the one thing following a rotated log
// exists to avoid.
func TestFollowRecordsReachTheCaller(t *testing.T) {
	stream, status := openStream(context.Background(), recorded(
		dataRecord(t, wire.Payload{Content: "backlog\n"}),
		dataRecord(t, wire.Payload{BacklogComplete: true}),
		dataRecord(t, wire.Payload{Content: "live\n"}),
		dataRecord(t, wire.Payload{Content: "rotated\n", Rotated: true}),
		dataRecord(t, wire.Payload{Content: "after\n"}),
		resultRecord(protocol.CodeOK, ""),
	), func() {}, testBudget, testCeiling)

	require.Equal(t, int32(http.StatusOK), status.Code)
	require.NotNil(t, stream)

	records := drain(t, stream)
	require.Len(t, records, 5)
	for i, record := range records {
		assert.False(t, record.Terminal(), "record %d must not end the response", i)
	}

	assert.Equal(t, "backlog\n", records[0].Content)

	assert.True(t, records[1].BacklogComplete)
	assert.Empty(t, records[1].Content, "the transition carries no content")

	assert.Equal(t, "live\n", records[2].Content)
	assert.False(t, records[2].BacklogComplete)

	assert.True(t, records[3].Rotated, "the first content from a replacement says so")
	assert.Equal(t, "rotated\n", records[3].Content)
	assert.False(t, records[3].Truncated)

	assert.False(t, records[4].Rotated, "the marker is informational and is not sticky")
}

// TestFollowFailureAfterRotationIsInBand pins the error timing for a session
// that has already produced content: a replacement the device refuses ends the
// stream as its last record, with the status it would have carried had it been
// found before the header was sent.
func TestFollowFailureAfterRotationIsInBand(t *testing.T) {
	stream, status := openStream(context.Background(), recorded(
		dataRecord(t, wire.Payload{Content: "before\n"}),
		dataRecord(t, wire.Payload{BacklogComplete: true}),
		resultRecord(protocol.CodeSourceNotPermitted, "the replacement left the permitted root"),
	), func() {}, testBudget, testCeiling)

	require.Equal(t, int32(http.StatusOK), status.Code,
		"a failure after content is committed to 200 and reported in band")
	require.NotNil(t, stream)

	records := drain(t, stream)
	require.Len(t, records, 3)
	require.True(t, records[2].Terminal())
	assert.Equal(t, ReasonSourceNotPermitted, records[2].Status.Reason)
	assert.Equal(t, int32(http.StatusBadRequest), records[2].Status.Code)
}
