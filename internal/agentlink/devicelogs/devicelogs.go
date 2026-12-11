// Package devicelogs carries the semantics of the link's log request arm:
// the shape of a request, the shape of one content chunk, and the validation
// both ends apply to them.
//
// It is separate from the envelope because they version separately. Adding an
// arm or changing what one of its members means is not an envelope change and
// involves no subprotocol bump; the envelope only has to carry the arm, and
// knows nothing about what is in it.
//
// The generated bindings decide the wire shape. What is left to this package
// is everything the schema cannot state: which combinations of members make a
// request answerable, the one accepted spelling of an instant, and the
// translation between the generated messages and the Go values the agent and
// the service work with. Like the envelope, the package is pure: no I/O, no
// goroutines, and shared verbatim by the agent, which reads requests and
// writes chunks, and the service, which does the reverse.
package devicelogs

import (
	"fmt"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"google.golang.org/protobuf/proto"
)

// Sources a request may name. They name the oneof arm a request sets rather
// than a member it carries: the schema has no source discriminator, because a
// request that set one could disagree with the arm it chose.
const (
	SourceJournal = "journal"
	SourceFile    = "file"
)

// MaxUnits bounds how many unit patterns one request may carry. The message
// bound already limits this; the explicit cap is so the refusal names the
// reason rather than arriving as an opaque oversized-message fault.
const MaxUnits = 128

// ResponseByteCeiling is the fixed maximum a single response may carry, in
// bytes of decoded log text.
//
// It is binary -- 104,857,600 and not a decimal 100,000,000 -- and it differs
// from the line cap in every respect that matters to a caller:
//
//   - It is not a truncation. A response that would exceed it ends with
//     ResponseTooLarge; Truncated is never set for it and the result never
//     carries OK.
//   - It is not a request parameter. There is no limitBytes, no maxBytes, and
//     no way for a caller to set, raise or lower it. Such a member is unknown
//     to the decoders in this package and is rejected like any other.
//   - It is per response. Not per link, not per device, and never summed
//     across requests.
//   - It counts only decoded log text: exactly the bytes in the Content
//     fields once JSON string decoding has been undone. Record envelopes,
//     member names, escaping syntax, the flags and the terminal status cost
//     nothing against it, so a caller predicts it from the logs they asked
//     for rather than from how the transport encodes them. Input that was
//     scanned and discarded is not counted either, because it is not
//     returned.
//   - Its boundary is exact and inclusive. Exactly the ceiling is within it;
//     only a response that would exceed it fails. No response is cut mid-rune
//     to land on it.
//
// Either end may reach it first and both report the same reason, so a caller
// cannot tell -- and does not need to tell -- which one counted.
const ResponseByteCeiling int64 = 104_857_600

// DefaultMaxLines is the line cap a deployment that configures none gets.
//
// The cap is service.deviceLogs.maxLines: a service setting, unlike every
// budget in protocol.limits, because it bounds what a caller is returned
// rather than how this implementation is sized internally.
const DefaultMaxLines int64 = 1000

// timestampLayout is the one accepted spelling of an instant on this wire: an
// RFC 3339 UTC instant with a literal Z offset and microsecond precision, the
// resolution journal timestamps actually have.
const timestampLayout = "2006-01-02T15:04:05.000000Z"

// Params is one decoded log request.
type Params struct {
	// Source is SourceJournal or SourceFile and names which of the two source
	// objects below is present.
	Source string
	// Journal is set when Source is SourceJournal, and nil otherwise.
	Journal *JournalParams
	// File is set when Source is SourceFile, and nil otherwise.
	File *FileParams
	// Follow requests a live stream rather than a finite snapshot.
	Follow bool
	// TailLines is the maximum number of rendered logical content lines to
	// return, counted from the end of the filtered result. Zero means absent;
	// the wire minimum is 1, so no present value collides with that.
	TailLines int64
	// LineOffset is an offset in rendered logical content lines: from the end
	// of the result when TailLines is set, from the head when it is not.
	//
	// It is a pointer rather than a plain int64 because zero is a legitimate
	// present value and presence is what the follow rule turns on: an explicit
	// zero offset alongside a follow is rejected, since there is no end of a
	// live stream to count back from.
	LineOffset *int64
	// MaxLines is the service's line cap for this response: the most rendered
	// logical content lines the responder may return before it stops, marks
	// its final content message Truncated and completes with OK. Zero means
	// absent, which is no cap at all.
	//
	// It is the one member the caller does not write. The service sets it from
	// service.deviceLogs.maxLines on every request it originates, which is why
	// it is carried rather than compiled in at both ends: a deployment may
	// change it without reaching the devices, and the responder is the only
	// place that can apply it without transferring the lines first.
	//
	// It bounds lines and never bytes. The schema defines no byte-denominated
	// member, so one cannot be sent; ResponseByteCeiling is fixed and is not
	// negotiated here.
	MaxLines int64
}

// JournalParams filters a journal read.
type JournalParams struct {
	// Units are unit names, or patterns using the '*' and '?' wildcards. The
	// charset is validated by the source, not here: this package decodes the
	// wire shape and the source decides what it can act on.
	Units []string
	// Priority selects that severity and every more severe one.
	Priority string
	// Boot selects the current or the previous boot.
	Boot string
	// SinceSeconds bounds the read to the last N seconds. Zero means absent.
	SinceSeconds int64
	// SinceTime is an inclusive lower bound.
	SinceTime *time.Time
	// UntilTime is an inclusive upper bound.
	UntilTime *time.Time
}

// FileParams names a file to read.
type FileParams struct {
	// Path is an absolute device path that must resolve within a permitted
	// root. The root is enforced by the source, not here.
	Path string
}

// Payload is one content chunk.
type Payload struct {
	// Content is log text. A chunk whose content does not end with a newline
	// is a continuation of the same logical line: chunk boundaries are
	// invisible to the reader and never change which lines a result has.
	Content string
	// BacklogComplete marks the backlog-to-live transition of a follow. It is
	// a position in the stream and never an outcome.
	BacklogComplete bool
	// Truncated reports that a line cap was reached, making this the final
	// content chunk.
	Truncated bool
	// Rotated reports the first content from a replacement file after
	// rotation. It is informational; the retrieval continues.
	Rotated bool
}

// DecodeRequest validates a log request and converts it.
//
// The structural exclusions the schema states -- one source arm, at most one
// since arm -- are already enforced on the encoded bytes before the decode, so
// what is left here is the combinations a oneof cannot express: a source arm
// must be present, and an offset may not be combined with a follow.
//
// Every failure is request-scoped: the caller answers one result and starts no
// source work.
func DecodeRequest(req *wirepb.LogRequest) (*Params, error) {
	if req == nil {
		return nil, fmt.Errorf("log request is absent")
	}

	out := &Params{Follow: req.GetFollow()}

	if req.TailLines != nil {
		if req.GetTailLines() < 1 {
			return nil, fmt.Errorf("member %q must be at least 1", "tail_lines")
		}
		out.TailLines = req.GetTailLines()
	}
	if req.MaxLines != nil {
		if req.GetMaxLines() < 1 {
			return nil, fmt.Errorf("member %q must be at least 1", "max_lines")
		}
		out.MaxLines = req.GetMaxLines()
	}
	if req.LineOffset != nil {
		if req.GetLineOffset() < 0 {
			return nil, fmt.Errorf("member %q may not be negative", "line_offset")
		}
		if out.Follow {
			// A live stream has no end to count back from and no fixed head to
			// skip forward from, so an offset into it is not a request that can
			// be answered rather than one with an obvious reading.
			return nil, fmt.Errorf("member %q may not be combined with %q", "line_offset", "follow")
		}
		offset := req.GetLineOffset()
		out.LineOffset = &offset
	}

	switch source := req.GetSource().(type) {
	case *wirepb.LogRequest_Journal:
		journal, err := decodeJournalParams(source.Journal)
		if err != nil {
			return nil, err
		}
		out.Source, out.Journal = SourceJournal, journal
	case *wirepb.LogRequest_File:
		file, err := decodeFileParams(source.File)
		if err != nil {
			return nil, err
		}
		out.Source, out.File = SourceFile, file
	default:
		return nil, fmt.Errorf("the request names no log source")
	}

	return out, nil
}

func decodeJournalParams(in *wirepb.JournalParams) (*JournalParams, error) {
	if in == nil {
		return nil, fmt.Errorf("journal parameters are absent")
	}
	if len(in.GetUnits()) > MaxUnits {
		return nil, fmt.Errorf("member %q carries more than %d patterns", "units", MaxUnits)
	}

	out := &JournalParams{
		Units:    in.GetUnits(),
		Priority: in.GetPriority(),
		Boot:     in.GetBoot(),
	}

	switch since := in.GetSince().(type) {
	case *wirepb.JournalParams_SinceSeconds:
		if since.SinceSeconds < 1 {
			return nil, fmt.Errorf("member %q must be at least 1", "since_seconds")
		}
		out.SinceSeconds = since.SinceSeconds
	case *wirepb.JournalParams_SinceTime:
		parsed, err := parseTimestamp(since.SinceTime, "since_time")
		if err != nil {
			return nil, err
		}
		out.SinceTime = parsed
	case nil:
		// The since arm is optional: a read with no lower bound is a request
		// for everything the journal still holds.
	}

	if in.UntilTime != nil {
		parsed, err := parseTimestamp(in.GetUntilTime(), "until_time")
		if err != nil {
			return nil, err
		}
		out.UntilTime = parsed
	}

	return out, nil
}

func decodeFileParams(in *wirepb.FileParams) (*FileParams, error) {
	if in == nil {
		return nil, fmt.Errorf("file parameters are absent")
	}
	if in.GetPath() == "" {
		return nil, fmt.Errorf("member %q is required", "path")
	}
	return &FileParams{Path: in.GetPath()}, nil
}

// parseTimestamp reads an instant.
//
// Exactly one spelling is accepted. An offset other than Z is rejected rather
// than converted, because a caller that wrote one is reasoning in a timezone
// the device does not share; and sub-microsecond digits are rejected rather
// than rounded, because the bound would then not be the bound that was asked
// for and the rounding direction would be invisible.
func parseTimestamp(raw, name string) (*time.Time, error) {
	parsed, err := time.Parse(timestampLayout, raw)
	if err != nil {
		return nil, fmt.Errorf("member %q is not an RFC 3339 UTC instant with microsecond precision and a Z offset: %q",
			name, trim(raw))
	}
	utc := parsed.UTC()
	return &utc, nil
}

// EncodeRequest builds the request arm for a log retrieval. It is the
// requester's half of the same schema DecodeRequest enforces, so a request
// this function builds is one that function accepts.
func EncodeRequest(p *Params) (*wirepb.LogRequest, error) {
	if p == nil {
		return nil, fmt.Errorf("log parameters are required")
	}
	if p.LineOffset != nil && p.Follow {
		return nil, fmt.Errorf("member %q may not be combined with %q", "line_offset", "follow")
	}

	out := &wirepb.LogRequest{Follow: p.Follow}
	if p.TailLines > 0 {
		out.TailLines = proto.Int64(p.TailLines)
	}
	if p.MaxLines > 0 {
		out.MaxLines = proto.Int64(p.MaxLines)
	}
	if p.LineOffset != nil {
		out.LineOffset = proto.Int64(*p.LineOffset)
	}

	switch p.Source {
	case SourceJournal:
		if p.Journal == nil {
			return nil, fmt.Errorf("source %q requires journal parameters", SourceJournal)
		}
		if len(p.Journal.Units) > MaxUnits {
			return nil, fmt.Errorf("member %q carries more than %d patterns", "units", MaxUnits)
		}
		if p.Journal.SinceSeconds > 0 && p.Journal.SinceTime != nil {
			return nil, fmt.Errorf("a journal read states at most one lower bound")
		}
		journal := &wirepb.JournalParams{
			Units:    p.Journal.Units,
			Priority: p.Journal.Priority,
			Boot:     p.Journal.Boot,
		}
		switch {
		case p.Journal.SinceSeconds > 0:
			journal.Since = &wirepb.JournalParams_SinceSeconds{SinceSeconds: p.Journal.SinceSeconds}
		case p.Journal.SinceTime != nil:
			journal.Since = &wirepb.JournalParams_SinceTime{SinceTime: FormatTimestamp(*p.Journal.SinceTime)}
		}
		if p.Journal.UntilTime != nil {
			journal.UntilTime = proto.String(FormatTimestamp(*p.Journal.UntilTime))
		}
		out.Source = &wirepb.LogRequest_Journal{Journal: journal}
	case SourceFile:
		if p.File == nil {
			return nil, fmt.Errorf("source %q requires file parameters", SourceFile)
		}
		if p.File.Path == "" {
			return nil, fmt.Errorf("member %q is required", "path")
		}
		out.Source = &wirepb.LogRequest_File{File: &wirepb.FileParams{Path: p.File.Path}}
	default:
		return nil, fmt.Errorf("unknown source %q", trim(p.Source))
	}

	return out, nil
}

// FormatTimestamp renders an instant in the one spelling the wire accepts.
// Sub-microsecond digits are truncated here rather than rejected, because this
// is the requester stating a bound it has already chosen.
func FormatTimestamp(t time.Time) string {
	return t.UTC().Truncate(time.Microsecond).Format(timestampLayout)
}

// EncodeResponse builds one content chunk.
//
// Content is always written, including when it is empty: a flag-only chunk
// carries an empty string, and the reader must be able to tell that from a
// chunk whose content member never arrived.
func EncodeResponse(p Payload) *wirepb.Response {
	return &wirepb.Response{Kind: &wirepb.Response_Log{Log: &wirepb.LogResponse{
		Content:         proto.String(p.Content),
		BacklogComplete: p.BacklogComplete,
		Truncated:       p.Truncated,
		Rotated:         p.Rotated,
	}}}
}

// DecodeResponse validates one content chunk and converts it.
func DecodeResponse(resp *wirepb.LogResponse) (*Payload, error) {
	if resp == nil {
		return nil, fmt.Errorf("log response is absent")
	}
	if resp.Content == nil {
		// The empty string is a legitimate content value -- a flag-only chunk
		// carries one -- so absence cannot be read as empty.
		return nil, fmt.Errorf("member %q is required", "content")
	}
	return &Payload{
		Content:         resp.GetContent(),
		BacklogComplete: resp.GetBacklogComplete(),
		Truncated:       resp.GetTruncated(),
		Rotated:         resp.GetRotated(),
	}, nil
}

// trim bounds peer input placed in a diagnostic, so a refusal never echoes an
// unbounded string back onto the wire.
func trim(s string) string {
	const max = 64
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + "..."
}
