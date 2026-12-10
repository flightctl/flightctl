package devicelogs

import (
	"context"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	wire "github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ptr[T any](v T) *T { return &v }

func journalRequest() Request { return Request{Source: wire.SourceJournal} }

func TestValidateRejections(t *testing.T) {
	tests := []struct {
		name string
		req  Request
		// reason is the Status.reason the refusal must carry.
		reason string
		// names is the text the message must mention, so that a caller is
		// told which parameter to fix and not merely that something is wrong.
		names []string
	}{
		{
			name:   "When source is absent it should be rejected naming source",
			req:    Request{},
			reason: ReasonInvalidParameters,
			names:  []string{"source"},
		},
		{
			name:   "When source is neither journal nor file it should be rejected naming source",
			req:    Request{Source: "syslog"},
			reason: ReasonInvalidParameters,
			names:  []string{"source", "syslog"},
		},
		{
			name:   "When a journal request carries path it should be rejected naming path",
			req:    Request{Source: wire.SourceJournal, Path: ptr("/var/log/messages")},
			reason: ReasonInvalidParameters,
			names:  []string{"path", "journal"},
		},
		{
			name:   "When a file request carries units it should be rejected naming units",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages"), Units: []string{"a.service"}},
			reason: ReasonInvalidParameters,
			names:  []string{"units", "file"},
		},
		{
			name:   "When a file request carries priority it should be rejected naming priority",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages"), Priority: ptr("error")},
			reason: ReasonInvalidParameters,
			names:  []string{"priority", "file"},
		},
		{
			name:   "When a file request carries boot it should be rejected naming boot",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages"), Boot: ptr("current")},
			reason: ReasonInvalidParameters,
			names:  []string{"boot", "file"},
		},
		{
			name:   "When a file request carries sinceSeconds it should be rejected naming sinceSeconds",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages"), SinceSeconds: ptr(int64(30))},
			reason: ReasonInvalidParameters,
			names:  []string{"sinceSeconds", "file"},
		},
		{
			name:   "When a file request carries sinceTime it should be rejected naming sinceTime",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages"), SinceTime: ptr("2026-11-30T00:00:00Z")},
			reason: ReasonInvalidParameters,
			names:  []string{"sinceTime", "file"},
		},
		{
			name:   "When a file request carries untilTime it should be rejected naming untilTime",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages"), UntilTime: ptr("2026-11-30T00:00:00Z")},
			reason: ReasonInvalidParameters,
			names:  []string{"untilTime", "file"},
		},
		{
			name:   "When a file request omits path it should be rejected naming path",
			req:    Request{Source: wire.SourceFile},
			reason: ReasonInvalidParameters,
			names:  []string{"path"},
		},
		{
			name:   "When sinceSeconds and sinceTime are both present it should be rejected rather than resolved by precedence",
			req:    Request{Source: wire.SourceJournal, SinceSeconds: ptr(int64(30)), SinceTime: ptr("2026-11-30T00:00:00Z")},
			reason: ReasonInvalidParameters,
			names:  []string{"sinceSeconds", "sinceTime"},
		},
		{
			name:   "When sinceSeconds is zero it should be rejected naming sinceSeconds",
			req:    Request{Source: wire.SourceJournal, SinceSeconds: ptr(int64(0))},
			reason: ReasonInvalidParameters,
			names:  []string{"sinceSeconds"},
		},
		{
			name:   "When lineOffset accompanies follow it should be rejected naming both",
			req:    Request{Source: wire.SourceJournal, Follow: true, LineOffset: ptr(int64(0))},
			reason: ReasonInvalidParameters,
			names:  []string{"lineOffset", "follow"},
		},
		{
			name:   "When lineOffset is negative it should be rejected naming lineOffset",
			req:    Request{Source: wire.SourceJournal, LineOffset: ptr(int64(-1))},
			reason: ReasonInvalidParameters,
			names:  []string{"lineOffset"},
		},
		{
			name:   "When tailLines is zero it should be rejected naming tailLines",
			req:    Request{Source: wire.SourceJournal, TailLines: ptr(int64(0))},
			reason: ReasonInvalidParameters,
			names:  []string{"tailLines"},
		},
		{
			name:   "When tailLines and lineOffset sum past int64 it should be rejected rather than wrapped",
			req:    Request{Source: wire.SourceJournal, TailLines: ptr(int64(2)), LineOffset: ptr(int64(math.MaxInt64 - 1))},
			reason: ReasonInvalidParameters,
			names:  []string{"tailLines", "lineOffset"},
		},
		{
			name:   "When a unit pattern uses a character class it should be rejected rather than matched literally",
			req:    Request{Source: wire.SourceJournal, Units: []string{"fctl-[ab]*.service"}},
			reason: ReasonInvalidParameters,
			names:  []string{"units"},
		},
		{
			name:   "When a unit pattern carries a shell metacharacter it should be rejected naming units",
			req:    Request{Source: wire.SourceJournal, Units: []string{"a.service; touch /tmp/x"}},
			reason: ReasonInvalidParameters,
			names:  []string{"units"},
		},
		{
			name:   "When a unit pattern is empty it should be rejected naming units",
			req:    Request{Source: wire.SourceJournal, Units: []string{""}},
			reason: ReasonInvalidParameters,
			names:  []string{"units"},
		},
		{
			name:   "When a unit pattern is longer than the maximum it should be rejected naming units",
			req:    Request{Source: wire.SourceJournal, Units: []string{strings.Repeat("a", wire.MaxUnitLength+1)}},
			reason: ReasonInvalidParameters,
			names:  []string{"units"},
		},
		{
			name:   "When more unit patterns than the maximum are supplied it should be rejected naming units",
			req:    Request{Source: wire.SourceJournal, Units: make([]string, wire.MaxUnits+1)},
			reason: ReasonInvalidParameters,
			names:  []string{"units"},
		},
		{
			name:   "When priority is not one this API names it should be rejected naming priority",
			req:    Request{Source: wire.SourceJournal, Priority: ptr("err")},
			reason: ReasonInvalidParameters,
			names:  []string{"priority", "err"},
		},
		{
			name:   "When boot is not one this API names it should be rejected naming boot",
			req:    Request{Source: wire.SourceJournal, Boot: ptr("0")},
			reason: ReasonInvalidParameters,
			names:  []string{"boot"},
		},
		{
			name:   "When sinceTime is not an RFC 3339 instant it should be rejected naming sinceTime",
			req:    Request{Source: wire.SourceJournal, SinceTime: ptr("yesterday")},
			reason: ReasonInvalidParameters,
			names:  []string{"sinceTime", "yesterday"},
		},
		{
			name:   "When untilTime is not an RFC 3339 instant it should be rejected naming untilTime",
			req:    Request{Source: wire.SourceJournal, UntilTime: ptr("2026-13-01T00:00:00Z")},
			reason: ReasonInvalidParameters,
			names:  []string{"untilTime"},
		},
		{
			name:   "When path is not absolute it should be refused as not permitted",
			req:    Request{Source: wire.SourceFile, Path: ptr("messages")},
			reason: ReasonSourceNotPermitted,
			names:  []string{"path"},
		},
		{
			name:   "When path resolves outside the permitted root it should be refused as not permitted",
			req:    Request{Source: wire.SourceFile, Path: ptr("/etc/shadow")},
			reason: ReasonSourceNotPermitted,
			names:  []string{"path", PermittedFileRoot},
		},
		{
			name:   "When path contains a parent segment it should be refused even though cleaning would resolve it inside the root",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/../log/messages")},
			reason: ReasonSourceNotPermitted,
			names:  []string{"path", ".."},
		},
		{
			name:   "When path escapes the root through a parent segment it should be refused as not permitted",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/../../etc/shadow")},
			reason: ReasonSourceNotPermitted,
			names:  []string{"path"},
		},
		{
			name:   "When path ends with a separator it should be refused as not permitted",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/")},
			reason: ReasonSourceNotPermitted,
			names:  []string{"path"},
		},
		{
			name:   "When path is longer than the maximum it should be refused as not permitted",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/" + strings.Repeat("a", wire.MaxPathLength))},
			reason: ReasonSourceNotPermitted,
			names:  []string{"path"},
		},
		{
			name:   "When path carries a NUL byte it should be refused as not permitted",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/mess\x00ages")},
			reason: ReasonSourceNotPermitted,
			names:  []string{"path"},
		},
		{
			name:   "When path is exactly at the maximum length it should still be admitted to the root check",
			req:    Request{Source: wire.SourceFile, Path: ptr("/etc/" + strings.Repeat("a", wire.MaxPathLength-len("/etc/")))},
			reason: ReasonSourceNotPermitted,
			names:  []string{PermittedFileRoot},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, status := validate(tt.req)
			assert.Nil(t, params, "a rejected request must produce no link parameters")
			assert.Equal(t, int32(http.StatusBadRequest), status.Code)
			assert.Equal(t, tt.reason, status.Reason)
			for _, name := range tt.names {
				assert.Contains(t, status.Message, name, "the refusal must name what is at fault")
			}
		})
	}
}

func TestValidateAcceptance(t *testing.T) {
	t.Run("When a journal request carries every filter it should produce matching link parameters", func(t *testing.T) {
		req := Request{
			Source:       wire.SourceJournal,
			Units:        []string{"flightctl-agent.service", "sshd@*.service"},
			Priority:     ptr(wire.PriorityWarning),
			Boot:         ptr(wire.BootPrevious),
			TailLines:    ptr(int64(100)),
			LineOffset:   ptr(int64(50)),
			SinceSeconds: ptr(int64(600)),
			UntilTime:    ptr("2026-11-30T12:00:00Z"),
		}

		params, status := validate(req)
		require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
		require.NotNil(t, params)
		require.NotNil(t, params.Journal)

		assert.Equal(t, wire.SourceJournal, params.Source)
		assert.Nil(t, params.File)
		assert.Equal(t, req.Units, params.Journal.Units)
		assert.Equal(t, wire.PriorityWarning, params.Journal.Priority)
		assert.Equal(t, wire.BootPrevious, params.Journal.Boot)
		assert.Equal(t, int64(600), params.Journal.SinceSeconds)
		assert.Equal(t, int64(100), params.TailLines)
		require.NotNil(t, params.LineOffset)
		assert.Equal(t, int64(50), *params.LineOffset)
		require.NotNil(t, params.Journal.UntilTime)
		assert.Equal(t, "2026-11-30T12:00:00Z", params.Journal.UntilTime.Format(time.RFC3339))
	})

	t.Run("When a file request names a path inside the root it should produce file parameters", func(t *testing.T) {
		params, status := validate(Request{Source: wire.SourceFile, Path: ptr("/var/log/messages")})
		require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
		require.NotNil(t, params.File)
		assert.Nil(t, params.Journal)
		assert.Equal(t, "/var/log/messages", params.File.Path)
	})

	t.Run("When lineOffset is zero it should be carried as present rather than dropped", func(t *testing.T) {
		// Zero is a legitimate value and absence is a different request: the
		// follow rule turns on presence, so dropping it would make an
		// explicit zero legal alongside follow.
		params, status := validate(Request{Source: wire.SourceJournal, LineOffset: ptr(int64(0))})
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, params.LineOffset)
		assert.Equal(t, int64(0), *params.LineOffset)
	})

	t.Run("When follow is requested without an offset it should be accepted", func(t *testing.T) {
		params, status := validate(Request{Source: wire.SourceJournal, Follow: true})
		require.Equal(t, int32(http.StatusOK), status.Code)
		assert.True(t, params.Follow)
	})

	t.Run("When every named priority is supplied it should be accepted", func(t *testing.T) {
		for _, priority := range wire.Priorities() {
			_, status := validate(Request{Source: wire.SourceJournal, Priority: &priority})
			assert.Equal(t, int32(http.StatusOK), status.Code, "priority %q", priority)
		}
	})

	t.Run("When every named boot selector is supplied it should be accepted", func(t *testing.T) {
		for _, boot := range wire.Boots() {
			_, status := validate(Request{Source: wire.SourceJournal, Boot: &boot})
			assert.Equal(t, int32(http.StatusOK), status.Code, "boot %q", boot)
		}
	})

	t.Run("When accepted parameters are encoded they should satisfy the link decoder", func(t *testing.T) {
		// The two halves of one schema. A request this service builds has to
		// be one the agent accepts, or every rejection moves from here to a
		// device-side RetrievalFailed the caller cannot act on.
		params, status := validate(Request{
			Source:     wire.SourceJournal,
			Units:      []string{"flightctl-agent.service"},
			Priority:   ptr(wire.PriorityInfo),
			Boot:       ptr(wire.BootCurrent),
			TailLines:  ptr(int64(10)),
			LineOffset: ptr(int64(0)),
			SinceTime:  ptr("2026-11-30T12:00:00Z"),
			UntilTime:  ptr("2026-11-30T13:00:00Z"),
		})
		require.Equal(t, int32(http.StatusOK), status.Code)

		encoded, err := wire.EncodeRequest(params)
		require.NoError(t, err)
		assert.NotNil(t, encoded.GetJournal())
	})
}

func TestValidateTimeBoundRounding(t *testing.T) {
	// Both bounds are inclusive and the wire resolution is the microsecond, so
	// they round in opposite directions: rounding both the same way would
	// admit entries outside the interval that was asked for.
	tests := []struct {
		name  string
		field string
		given string
		want  string
	}{
		{
			name:  "When sinceTime is finer than a microsecond it should round up to the next tick",
			field: "since",
			given: "2026-11-30T12:00:00.000000500Z",
			want:  "2026-11-30T12:00:00.000001Z",
		},
		{
			name:  "When untilTime is finer than a microsecond it should round down to the preceding tick",
			field: "until",
			given: "2026-11-30T12:00:00.000000500Z",
			want:  "2026-11-30T12:00:00Z",
		},
		{
			name:  "When sinceTime already lands on a tick it should be unchanged",
			field: "since",
			given: "2026-11-30T12:00:00.000001Z",
			want:  "2026-11-30T12:00:00.000001Z",
		},
		{
			name:  "When a bound carries a non-UTC offset it should be normalized to UTC",
			field: "since",
			given: "2026-11-30T07:00:00-05:00",
			want:  "2026-11-30T12:00:00Z",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := journalRequest()
			if tt.field == "since" {
				req.SinceTime = ptr(tt.given)
			} else {
				req.UntilTime = ptr(tt.given)
			}

			params, status := validate(req)
			require.Equal(t, int32(http.StatusOK), status.Code, status.Message)

			got := params.Journal.SinceTime
			if tt.field == "until" {
				got = params.Journal.UntilTime
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got.Format("2006-01-02T15:04:05.999999Z"))
		})
	}
}

// TestValidateParameterPresence pins the rule the mutual exclusions are
// decided on: a parameter written with an empty value was still written.
//
// A query string can say "?priority=", and the typed binding at the HTTP edge
// represents that as a present pointer to the empty string. Reading presence
// as "non-empty" would quietly accept a journal filter on a file request --
// exactly the combination these rules exist to refuse -- and the caller would
// learn of it only from the answer being the wrong shape.
func TestValidateParameterPresence(t *testing.T) {
	tests := []struct {
		name   string
		req    Request
		reason string
		names  []string
	}{
		{
			name:   "When a file request carries an explicitly empty priority it should be rejected naming priority",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages"), Priority: ptr("")},
			reason: ReasonInvalidParameters,
			names:  []string{"priority", "file"},
		},
		{
			name:   "When a file request carries an explicitly empty boot it should be rejected naming boot",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages"), Boot: ptr("")},
			reason: ReasonInvalidParameters,
			names:  []string{"boot", "file"},
		},
		{
			name:   "When a file request carries an explicitly empty units value it should be rejected naming units",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages"), Units: []string{""}},
			reason: ReasonInvalidParameters,
			names:  []string{"units", "file"},
		},
		{
			name:   "When a journal request carries an explicitly empty path it should be rejected naming path",
			req:    Request{Source: wire.SourceJournal, Path: ptr("")},
			reason: ReasonInvalidParameters,
			names:  []string{"path", "journal"},
		},
		{
			name:   "When a journal request carries an explicitly empty priority it should be rejected naming priority",
			req:    Request{Source: wire.SourceJournal, Priority: ptr("")},
			reason: ReasonInvalidParameters,
			names:  []string{"priority"},
		},
		{
			name:   "When a journal request carries an explicitly empty boot it should be rejected naming boot",
			req:    Request{Source: wire.SourceJournal, Boot: ptr("")},
			reason: ReasonInvalidParameters,
			names:  []string{"boot"},
		},
		{
			// Absent and empty are the same failure: neither names a path.
			name:   "When a file request omits path it should be rejected as an incomplete request",
			req:    Request{Source: wire.SourceFile},
			reason: ReasonInvalidParameters,
			names:  []string{"path", "required"},
		},
		{
			// An empty value names no path, so it is the same incomplete
			// request as leaving the parameter out rather than a refusal to
			// read somewhere.
			name:   "When a file request carries an explicitly empty path it should be an incomplete request",
			req:    Request{Source: wire.SourceFile, Path: ptr("")},
			reason: ReasonInvalidParameters,
			names:  []string{"path", "required"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			params, status := validate(tc.req)
			require.Nil(t, params, "a refused request must build no link parameters")
			assert.Equal(t, int32(http.StatusBadRequest), status.Code)
			assert.Equal(t, tc.reason, status.Reason)
			for _, name := range tc.names {
				assert.Contains(t, status.Message, name)
			}
		})
	}
}

// TestValidateRefusesBeforeDispatch proves that a request the rules refuse
// never reaches a device. The stand-in service has no dispatch layer at all
// and answers every legal request with 503, so a 400 can only have come from
// validation running first.
func TestValidateRefusesBeforeDispatch(t *testing.T) {
	svc := NewUnavailableServiceHandler()

	tests := []struct {
		name   string
		req    Request
		code   int32
		reason string
	}{
		{
			name:   "When the path escapes the permitted root it should be refused without dispatch",
			req:    Request{Source: wire.SourceFile, Path: ptr("/etc/shadow")},
			code:   http.StatusBadRequest,
			reason: ReasonSourceNotPermitted,
		},
		{
			name:   "When the path carries a parent segment it should be refused without dispatch",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/../../etc/shadow")},
			code:   http.StatusBadRequest,
			reason: ReasonSourceNotPermitted,
		},
		{
			name:   "When the path is missing it should be refused without dispatch",
			req:    Request{Source: wire.SourceFile},
			code:   http.StatusBadRequest,
			reason: ReasonInvalidParameters,
		},
		{
			name:   "When the request is legal it should reach dispatch and find none",
			req:    Request{Source: wire.SourceFile, Path: ptr("/var/log/messages")},
			code:   http.StatusServiceUnavailable,
			reason: ReasonDeviceUnreachable,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stream, status := svc.GetDeviceLogs(context.Background(), uuid.New(), "dev-01", tc.req)
			require.Nil(t, stream)
			assert.Equal(t, tc.code, status.Code)
			assert.Equal(t, tc.reason, status.Reason)
		})
	}
}

// TestValidateBuildsFileLinkParameters pins the parameters a legal file
// request puts on the wire, including that no journal object travels with it.
func TestValidateBuildsFileLinkParameters(t *testing.T) {
	params, status := validate(Request{
		Source:     wire.SourceFile,
		Path:       ptr("/var/log/pods/app/0.log"),
		TailLines:  ptr(int64(20)),
		LineOffset: ptr(int64(5)),
	})
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.NotNil(t, params.File)
	assert.Nil(t, params.Journal, "a file request carries no journal object")
	assert.Equal(t, wire.SourceFile, params.Source)
	assert.Equal(t, "/var/log/pods/app/0.log", params.File.Path)
	assert.Equal(t, int64(20), params.TailLines)
	require.NotNil(t, params.LineOffset)
	assert.Equal(t, int64(5), *params.LineOffset)
}
