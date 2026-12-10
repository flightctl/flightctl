package link

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/logs"
	"github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/flightctl/flightctl/internal/agentlink/link"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/pkg/log"
)

// ContentChunkBytes bounds how much log text rides in one response.
//
// It is an implementation-owned constant inside the agent: not negotiated, not
// configurable, and not a result limit. It never shortens, caps or terminates
// a result -- a snapshot larger than one chunk is sent as several responses
// and is the same snapshot.
//
// A protobuf string is length-delimited UTF-8, so content costs its own bytes
// plus a tag and a length varint and nothing expands under escaping. This
// constant therefore sits an order of magnitude below the 256 KiB composing
// bound, which leaves the envelope's own members room many times over: a
// legitimate chunk can never be refused before the write and can never
// approach the peer's read limit.
const ContentChunkBytes = 32 << 10

// MaxConcurrentSnapshots bounds how many log requests may hold a log source
// open on this device at once.
//
// The link starts one worker per accepted request, and each admitted worker
// holds its own source -- a journalctl invocation and the rendered candidate
// set for the journal, an open descriptor and the retained window for a file --
// until its last chunk has been handed to the link. The per-request budgets in
// the logs package bound one request; this bounds the device, which runs
// unattended on constrained hardware where a burst of otherwise valid requests
// would start one source per request.
//
// Like ContentChunkBytes it is implementation-owned: compiled in, not
// negotiated, not configurable, and not a result limit. It never shortens or
// truncates an admitted retrieval -- a request is either admitted whole or
// refused before any source is opened. A follow holds its slot for the life
// of the session, because that is how long it holds a source.
const MaxConcurrentSnapshots = 4

// Handlers returns the closed, compiled-in allowlist of request arms the agent
// implements in the responder role.
//
// The allowlist supplies only half the restriction; the link supplies the
// other half. A handler runs only for a request the peer originated, and the
// agent's peer is the service, so every request reaching a handler here is
// service-originated by construction. There is no path by which the agent is
// asked to take the requester role for one of these arms.
func Handlers(journal *logs.Journal, file *logs.File, logger *log.PrefixLogger) map[protocol.Arm]link.Handler {
	return map[protocol.Arm]link.Handler{
		protocol.ArmLog: deviceLogsHandler(journal, file, logger, devicelogs.ResponseByteCeiling),
	}
}

// NewFileSource returns the file log source this package serves file requests
// from, sized by the transport constants above.
//
// The sizing lives here rather than at the composition root because both
// numbers are facts about this wire: the chunk has to fit inside the link's
// composing bound once framed, and the ceiling is the profile's. Choosing
// them anywhere else is how the source and the transport drift apart.
func NewFileSource(logger *log.PrefixLogger) *logs.File {
	return logs.NewFile(logger,
		logs.WithChunkBytes(ContentChunkBytes),
		logs.WithMaxContentBytes(devicelogs.ResponseByteCeiling))
}

// NewJournalSource returns the journal log source this package serves journal
// requests from, sized by the transport constants above.
//
// It is sized here for the same reason the file source is: a followed journal
// emits chunks that have to fit inside this wire's composing bound once
// framed, and the ceiling it counts them against is this profile's.
//
// Any further options are applied after the sizing, which is how a caller
// shortens a budget without having to restate the two numbers that belong to
// this wire.
func NewJournalSource(logger *log.PrefixLogger, journalctl *client.Journalctl, opts ...logs.JournalOption) *logs.Journal {
	sized := append([]logs.JournalOption{
		logs.WithJournalChunkBytes(ContentChunkBytes),
		logs.WithJournalMaxContentBytes(devicelogs.ResponseByteCeiling),
	}, opts...)
	return logs.NewJournal(logger, journalctl, sized...)
}

// deviceLogsHandler runs one log request to a terminal result.
//
// It owns its request and nothing else: it never touches the link, never
// observes a sibling, and returns when its context is cancelled. The one thing
// it shares with its siblings is the admission gate below, which is a count of
// them and not a view into any one.
//
// ceiling is a parameter rather than a reference to the constant so that the
// behaviour at the boundary can be exercised without composing a hundred
// mebibytes of log text to do it. There is exactly one production caller and
// it passes devicelogs.ResponseByteCeiling: the ceiling remains fixed, and
// nothing outside this package can choose another. It bounds the journal
// source, which assembles its page here; the file source carries the same
// ceiling internally because it counts what it emits as it emits it.
func deviceLogsHandler(journal *logs.Journal, file *logs.File, logger *log.PrefixLogger, ceiling int64) link.Handler {
	// One gate per handler, which is one gate per agent: the manager builds
	// this allowlist once and shares it unchanged across every link it opens,
	// so the device's snapshot concurrency is bounded over the agent's life
	// rather than reset to zero by each reconnect.
	snapshots := make(chan struct{}, MaxConcurrentSnapshots)

	return func(ctx context.Context, req *link.Request, out link.Responder) {
		params, err := devicelogs.DecodeRequest(req.Msg.GetLog())
		if err != nil {
			// A parameter fault is request-scoped and starts no source work.
			logger.Debugf("Agent link: rejecting %s request %s: %v", req.Arm, req.ID, err)
			respond(out, logger, protocol.CodeRetrievalFailed, err.Error())
			return
		}

		// A file request whose shape the source refuses opens nothing, so it
		// is refused before the admission gate below rather than after it.
		// The rule is the source's own -- the same method Retrieve calls, and
		// one that performs no syscall -- so running it early duplicates no
		// policy and leaves the boundary in one place.
		var fileReq logs.FileRequest
		if params.Source == devicelogs.SourceFile {
			fileReq = fileRequest(params)
			if err := fileReq.Validate(); err != nil {
				code := codeFor(ctx, err)
				logger.Debugf("Agent link: rejecting %s request %s with %s: %v",
					req.Arm, req.ID, protocol.CodeName(code), err)
				respond(out, logger, code, err.Error())
				return
			}
		}

		// Nothing above opens a source, so a request refused up to here never
		// occupied a slot. An already-cancelled request does not take one
		// either: the originator has fixed this outcome already, and spending
		// a slot to discover that would let a cancelled burst crowd out live
		// requests.
		if ctx.Err() != nil {
			respond(out, logger, protocol.CodeCancelled, ctx.Err().Error())
			return
		}

		// Admission is deliberately non-queueing. Waiting for a slot would
		// turn a burst into a backlog of requests the originator may already
		// have abandoned, each still holding its worker; refusing at once
		// fails exactly this request, opens no source, and leaves the link and
		// every sibling untouched.
		select {
		case snapshots <- struct{}{}:
			// Released on every path out from here -- the source failing, the
			// link failing mid-emission, cancellation, and panic. It is held
			// across emission rather than released at the end of the scan,
			// because the assembled page stays resident until its last chunk
			// has left.
			defer func() { <-snapshots }()
		default:
			logger.Debugf("Agent link: refusing %s request %s: %d journal snapshots are already in flight",
				req.Arm, req.ID, MaxConcurrentSnapshots)
			respond(out, logger, protocol.CodeRetrievalFailed,
				fmt.Sprintf("device is already serving %d concurrent log snapshots", MaxConcurrentSnapshots))
			return
		}

		if params.Source == devicelogs.SourceFile {
			serveStream(ctx, out, logger, req.ID, func(sink logs.Sink) error {
				return file.Retrieve(ctx, fileReq, sink)
			})
			return
		}

		journalReq := journalRequest(params)
		if journalReq.Follow {
			// A followed journal streams: it chunks its own content and counts
			// it against the ceiling as it goes, so there is no assembled page
			// to measure here.
			serveStream(ctx, out, logger, req.ID, func(sink logs.Sink) error {
				return journal.Follow(ctx, journalReq, sink)
			})
			return
		}

		snapshot, err := journal.Snapshot(ctx, journalReq)
		if err != nil {
			code := codeFor(ctx, err)
			logger.Debugf("Agent link: %s request %s failed with %s: %v",
				req.Arm, req.ID, protocol.CodeName(code), err)
			respond(out, logger, code, err.Error())
			return
		}

		// The byte ceiling is evaluated on what is about to be returned, and
		// only on that: the candidate entries the scan read and discarded,
		// the lines dropped by lineOffset and the lines the cap removed were
		// never part of this response and are not charged to it. Because the
		// page is assembled before the first byte goes out, the ceiling is
		// always reached before any content is sent, and the caller gets an
		// HTTP status rather than a prefix of a response it must not read as
		// a success.
		if total := contentBytes(snapshot.Lines); total > ceiling {
			logger.Debugf("Agent link: %s request %s exceeds the byte ceiling at %d bytes", req.Arm, req.ID, total)
			respond(out, logger, protocol.CodeResponseTooLarge,
				fmt.Sprintf("the response would carry %d bytes of log text, and the maximum is %d",
					total, ceiling))
			return
		}

		// The page is assembled before the first byte is sent, so a failure
		// above is always a pre-content failure and arrives as a result with
		// no data in front of it. Delivery from here is best effort and
		// carries no such guarantee: chunks already handed to the link have
		// been seen, so only the OK below says the page was delivered whole.
		if err := emitContent(out, snapshot.Lines, snapshot.Truncated); err != nil {
			// The link could not carry the content. Try to say so for this one
			// request; if that write fails too the link is ending, and the
			// originator fixes this request's outcome on its own side rather
			// than hearing it from here.
			logger.Warnf("Agent link: could not send log content for %s: %v", req.ID, err)
			respond(out, logger, protocol.CodeRetrievalFailed, "sending log content failed")
			return
		}

		respond(out, logger, protocol.CodeOK, "")
	}
}

// errSendFailed marks a failure to hand content to the link, as opposed to a
// failure of the source.
//
// The two are reported to the originator the same way but they are not the
// same event, and collapsing them would attribute a dying connection to the
// device's files. The file source returns whatever its sink returned
// unchanged, which is what makes the distinction recoverable here.
var errSendFailed = stderrors.New("sending log content failed")

// serveStream runs one streaming retrieval to a terminal result.
//
// A streaming source splits its own content into chunks and counts them
// against the ceiling as it emits them, so there is no assembled page to
// measure here. A finite read still assembles its window before the first
// chunk leaves, so a source fault on one is a pre-content failure exactly as
// it is for a journal snapshot.
func serveStream(ctx context.Context, out link.Responder, logger *log.PrefixLogger, id string,
	retrieve func(logs.Sink) error) {
	sink := func(chunk logs.Chunk) error {
		resp := devicelogs.EncodeResponse(devicelogs.Payload{
			Content:         chunk.Content,
			BacklogComplete: chunk.BacklogComplete,
			Truncated:       chunk.Truncated,
			Rotated:         chunk.Rotated,
		})
		if err := out.Data(resp); err != nil {
			return fmt.Errorf("%w: %w", errSendFailed, err)
		}
		return nil
	}

	if err := retrieve(sink); err != nil {
		if stderrors.Is(err, errSendFailed) {
			// The link could not carry the content. Try to say so for this one
			// request; if that write fails too the link is ending, and the
			// originator fixes this request's outcome on its own side.
			logger.Warnf("Agent link: could not send log content for %s: %v", id, err)
			respond(out, logger, protocol.CodeRetrievalFailed, "sending log content failed")
			return
		}
		code := codeFor(ctx, err)
		logger.Debugf("Agent link: %s request %s failed with %s: %v",
			protocol.ArmLog, id, protocol.CodeName(code), err)
		respond(out, logger, code, err.Error())
		return
	}
	respond(out, logger, protocol.CodeOK, "")
}

// fileRequest maps the decoded wire parameters onto a file request.
//
// It translates and does not validate. The path's shape and its containment
// are the source's rules, enforced there against the file it actually opens;
// re-deciding them here would be a second copy of a security boundary, which
// is how the two come to disagree.
func fileRequest(p *devicelogs.Params) logs.FileRequest {
	req := logs.FileRequest{
		Path:      p.File.Path,
		Follow:    p.Follow,
		TailLines: p.TailLines,
		MaxLines:  p.MaxLines,
	}
	if p.LineOffset != nil {
		req.LineOffset = *p.LineOffset
	}
	return req
}

// journalRequest maps the decoded wire parameters onto a journal request.
//
// It translates and does not validate: the charset of a unit pattern, the
// spelling of a priority and the mutual exclusions are the source's rules, and
// checking them twice in two places is how the two copies drift apart.
func journalRequest(p *devicelogs.Params) logs.JournalRequest {
	req := logs.JournalRequest{
		Units:        p.Journal.Units,
		Priority:     client.JournalPriority(p.Journal.Priority),
		Boot:         client.JournalBoot(p.Journal.Boot),
		SinceSeconds: p.Journal.SinceSeconds,
		SinceTime:    p.Journal.SinceTime,
		UntilTime:    p.Journal.UntilTime,
		Follow:       p.Follow,
		TailLines:    p.TailLines,
		MaxLines:     p.MaxLines,
	}
	if p.LineOffset != nil {
		req.LineOffset = *p.LineOffset
	}
	return req
}

// codeFor maps a retrieval failure onto the outcome code the requester sees.
// Anything unrecognised is the generic failure: a code is a contract with the
// REST layer above, so a new device-side error must be mapped deliberately
// rather than guessed at from its text.
func codeFor(ctx context.Context, err error) protocol.Code {
	// Checked first, and from the context rather than the error: cancellation
	// means the requester already fixed this request's outcome, so whatever
	// the source reported on its way out is a consequence and not the cause.
	if ctx.Err() != nil {
		return protocol.CodeCancelled
	}

	switch {
	case stderrors.Is(err, errors.ErrLogInvalidParameters):
		return protocol.CodeRetrievalFailed
	case stderrors.Is(err, errors.ErrLogBootUnavailable):
		return protocol.CodeBootUnavailable
	case stderrors.Is(err, errors.ErrLogBufferExceeded):
		return protocol.CodeResponseTooLarge
	case stderrors.Is(err, errors.ErrLogScanIncomplete):
		// Both ways the scan can run out of room -- the wall-clock budget and
		// the entry budget -- arrive here. They are one code to the caller
		// because the remedy is the same, a narrower filter or a smaller page;
		// the result message is what separates them for an operator.
		return protocol.CodeDeviceTimeout
	case stderrors.Is(err, errors.ErrNotFound):
		return protocol.CodeSourceNotFound
	case stderrors.Is(err, errors.ErrLogSourceNotPermitted):
		return protocol.CodeSourceNotPermitted
	case stderrors.Is(err, errors.ErrLogSourceNotRegularFile):
		return protocol.CodeSourceNotRegularFile
	case stderrors.Is(err, errors.ErrLogSourceNotTextEncoded):
		return protocol.CodeSourceNotTextEncoded
	case stderrors.Is(err, errors.ErrLogSourceNotReadable):
		return protocol.CodeSourceNotReadable
	case stderrors.Is(err, errors.ErrLogCursorLost):
		// The device had no usable position to resume a live read from. It is
		// a retrieval failure and not a source verdict: the source is there
		// and readable, and the same request may well succeed next time. The
		// message names the resume position, which is what tells an operator
		// this one apart from any other retrieval failure. It covers only the
		// missing or refused case; a position accepted and then found stale is
		// not reported at all.
		return protocol.CodeRetrievalFailed
	default:
		return protocol.CodeRetrievalFailed
	}
}

// respond fixes the request's outcome. A failure here means the link is
// ending; the endpoint fails every request still on it, so there is nothing
// further this handler can usefully do.
func respond(out link.Responder, logger *log.PrefixLogger, code protocol.Code, message string) {
	if err := out.Result(code, message); err != nil {
		logger.Debugf("Agent link: could not send %s result: %v", protocol.CodeName(code), err)
	}
}

// emitContent sends the snapshot as one or more responses.
//
// Each line is written with its terminator, so every chunk ends on a newline
// boundary and no reader has to buffer waiting for one. A single logical line
// longer than one chunk is the exception and is split across chunks on a
// UTF-8 rune boundary, never mid-code-point; the chunk that carries its first
// part does not end with a newline, which is exactly how a continuation is
// marked. Chunk boundaries are invisible either way: the lines a caller
// reconstitutes are the lines the source rendered.
//
// An empty snapshot sends no content at all. The result alone says the
// filtered selection was empty, which a zero-length content chunk would say
// no more clearly and a reader would have to distinguish from a flag-only one.
//
// truncated marks the line cap, and it rides on the final message rather than
// on each one: the flag means "this is the last content you will get and
// there was more", which is only true once. A truncated snapshot still ends
// with an OK result -- the cap is a successful outcome, not a failure, and
// the flag is the whole of what distinguishes it from an untruncated one.
func emitContent(out link.Responder, lines []string, truncated bool) error {
	var buf strings.Builder

	// One chunk of lookahead, so the flag lands on the message that turns out
	// to be last. Which one that is cannot be known when it is built -- the
	// buffer fills on a boundary the content chooses, not on the final line --
	// and sending each chunk as it is built would leave the flag with nowhere
	// to go whenever the content divides evenly. Holding one chunk costs
	// ContentChunkBytes and no more.
	var held string
	haveHeld := false

	send := func(content string, last bool) error {
		return out.Data(devicelogs.EncodeResponse(devicelogs.Payload{
			Content:   content,
			Truncated: truncated && last,
		}))
	}

	flush := func() error {
		if buf.Len() == 0 {
			return nil
		}
		if haveHeld {
			if err := send(held, false); err != nil {
				return err
			}
		}
		held, haveHeld = buf.String(), true
		buf.Reset()
		return nil
	}

	for _, line := range lines {
		remaining := line + "\n"
		for len(remaining) > 0 {
			if buf.Len()+len(remaining) <= ContentChunkBytes {
				buf.WriteString(remaining)
				break
			}
			if buf.Len() > 0 {
				// Prefer the newline boundary already in the buffer over
				// splitting this line, then reconsider it against an empty one.
				if err := flush(); err != nil {
					return err
				}
				continue
			}
			cut := runeBoundary(remaining, ContentChunkBytes)
			buf.WriteString(remaining[:cut])
			remaining = remaining[cut:]
			if err := flush(); err != nil {
				return err
			}
		}
	}

	if err := flush(); err != nil {
		return err
	}
	if !haveHeld {
		return nil
	}
	return send(held, true)
}

// contentBytes is what this snapshot will cost against the byte ceiling: the
// decoded log text, counted as the reader will reconstitute it.
//
// Each line is charged its own bytes plus the terminator that will be sent
// with it, because that terminator is part of the content field and the
// ceiling counts content. Nothing else is charged -- not the message
// envelopes, not the member names, and not the escaping, which can multiply
// a control character sixfold on the wire and would otherwise make the
// ceiling depend on how the transport spells the text rather than on how much
// of it there is.
//
// The sum cannot overflow and is not guarded against it: every line is a
// string already held in memory, so the total is bounded by the size of the
// address space and reaches nowhere near the width of an int64.
func contentBytes(lines []string) int64 {
	var total int64
	for _, line := range lines {
		total += int64(len(line)) + 1
	}
	return total
}

// runeBoundary returns the largest offset at or below max that starts a rune,
// so a chunk never ends mid-code-point.
func runeBoundary(s string, max int) int {
	if len(s) <= max {
		return len(s)
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut == 0 {
		// No boundary in the whole window. That needs a rune longer than max,
		// which cannot happen for valid UTF-8 while max is this large, but
		// making no progress would loop forever so the cut is taken anyway.
		return max
	}
	return cut
}
