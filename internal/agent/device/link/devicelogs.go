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

// MaxConcurrentSnapshots bounds how many log requests may hold a journal
// snapshot on this device at once.
//
// The link starts one worker per accepted request, and each admitted worker
// runs its own journalctl invocation and keeps the rendered candidate set
// resident until its last chunk has been handed to the link. The per-snapshot
// budgets in the logs package bound one request; this bounds the device, which
// runs unattended on constrained hardware where a burst of otherwise valid
// requests would start one journalctl process per request.
//
// Like ContentChunkBytes it is implementation-owned: compiled in, not
// negotiated, not configurable, and not a result limit. It never shortens or
// truncates an admitted snapshot -- a request is either admitted whole or
// refused before any source is opened.
const MaxConcurrentSnapshots = 4

// Handlers returns the closed, compiled-in allowlist of request arms the agent
// implements in the responder role.
//
// The allowlist supplies only half the restriction; the link supplies the
// other half. A handler runs only for a request the peer originated, and the
// agent's peer is the service, so every request reaching a handler here is
// service-originated by construction. There is no path by which the agent is
// asked to take the requester role for one of these arms.
func Handlers(journal *logs.Journal, logger *log.PrefixLogger) map[protocol.Arm]link.Handler {
	return map[protocol.Arm]link.Handler{
		protocol.ArmLog: deviceLogsHandler(journal, logger),
	}
}

// deviceLogsHandler runs one log request to a terminal result.
//
// It owns its request and nothing else: it never touches the link, never
// observes a sibling, and returns when its context is cancelled. The one thing
// it shares with its siblings is the admission gate below, which is a count of
// them and not a view into any one.
func deviceLogsHandler(journal *logs.Journal, logger *log.PrefixLogger) link.Handler {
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

		// Two capabilities this build does not have. Both are refused as
		// RetrievalFailed rather than MethodNotSupported: that code means
		// "this responder does not implement this arm", and answering it for
		// an arm the agent does implement would tell the service this agent
		// cannot serve logs at all, which is false and would be read as a
		// capability verdict.
		if params.Follow {
			respond(out, logger, protocol.CodeRetrievalFailed, "follow is not implemented by this agent")
			return
		}
		if params.Source != devicelogs.SourceJournal {
			respond(out, logger, protocol.CodeRetrievalFailed,
				fmt.Sprintf("source %q is not implemented by this agent", params.Source))
			return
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

		snapshot, err := journal.Snapshot(ctx, journalRequest(params))
		if err != nil {
			code := codeFor(ctx, err)
			logger.Debugf("Agent link: %s request %s failed with %s: %v",
				req.Arm, req.ID, protocol.CodeName(code), err)
			respond(out, logger, code, err.Error())
			return
		}

		// The page is assembled before the first byte is sent, so a failure
		// above is always a pre-content failure and arrives as a result with
		// no data in front of it. Delivery from here is best effort and
		// carries no such guarantee: chunks already handed to the link have
		// been seen, so only the OK below says the page was delivered whole.
		if err := emitContent(out, snapshot.Lines); err != nil {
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
		TailLines:    p.TailLines,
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
func emitContent(out link.Responder, lines []string) error {
	var buf strings.Builder

	flush := func() error {
		if buf.Len() == 0 {
			return nil
		}
		resp := devicelogs.EncodeResponse(devicelogs.Payload{Content: buf.String()})
		buf.Reset()
		return out.Data(resp)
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

	return flush()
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
