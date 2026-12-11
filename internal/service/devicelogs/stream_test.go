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
			func() { closed = true }, testBudget)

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
			func() {}, testBudget)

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
			func() {}, testBudget)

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
			func() {}, testBudget)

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
			recorded(resultRecord(protocol.CodeOK, "")), func() {}, testBudget)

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
			func() {}, testBudget)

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
			func() {}, testBudget)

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
		stream, status := openStream(context.Background(), recorded(), func() {}, testBudget)
		assert.Nil(t, stream)
		assert.Equal(t, int32(http.StatusBadGateway), status.Code)
		assert.Equal(t, ReasonRetrievalFailed, status.Reason)
	})

	t.Run("When the channel closes after content with no result it should end with a terminal failure", func(t *testing.T) {
		// Ending the body silently here would present a truncated snapshot as
		// a complete one, which is the one thing a log reader must not be told.
		stream, status := openStream(context.Background(),
			recorded(dataRecord(t, wire.Payload{Content: "partial\n"})), func() {}, testBudget)

		require.Equal(t, int32(http.StatusOK), status.Code)
		records := drain(t, stream)
		require.Len(t, records, 2)
		require.True(t, records[1].Terminal())
		assert.Equal(t, ReasonRetrievalFailed, records[1].Status.Reason)
	})

	t.Run("When the first payload cannot be decoded it should be a pre-header failure", func(t *testing.T) {
		stream, status := openStream(context.Background(),
			recorded(agentlink.Record{Kind: agentlink.RecordData, Payload: json.RawMessage(`{"nope":1}`)}),
			func() {}, testBudget)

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
			func() {}, testBudget)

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
		stream, status := openStream(context.Background(), silent, func() { closed = true }, 50*time.Millisecond)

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

		stream, status := openStream(ctx, make(chan agentlink.Record), func() { closed = true }, testBudget)
		assert.Nil(t, stream)
		assert.Equal(t, int32(statusCodeClientClosedRequest), status.Code)
		assert.True(t, closed)
	})

	t.Run("When the caller goes away mid-stream it should stop without inventing an outcome", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		records := make(chan agentlink.Record, 1)
		records <- dataRecord(t, wire.Payload{Content: "first\n"})

		stream, status := openStream(ctx, records, func() {}, testBudget)
		require.Equal(t, int32(http.StatusOK), status.Code)

		first, ok := stream.Next(ctx)
		require.True(t, ok)
		assert.Equal(t, "first\n", first.Content)

		cancel()
		_, ok = stream.Next(ctx)
		assert.False(t, ok, "a caller that left is told nothing further")
	})
}
