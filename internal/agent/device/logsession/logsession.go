// Package logsession answers the log sessions that appear in a device's
// rendered spec.
//
// The rendered spec carries only an opaque session identifier. The agent opens
// a stream to the management service, names the session, and receives the
// query over that authenticated connection; the query never travels through
// the spec.
package logsession

import (
	"context"
	stderrors "errors"
	"fmt"
	"unicode/utf8"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/logs"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/pkg/log"
)

const (
	// ContentChunkBytes is how much log text one message carries. It is not a
	// result limit: a retrieval larger than one chunk is sent as several
	// messages and is the same retrieval.
	ContentChunkBytes = 32 << 10
	// MaxConcurrentRetrievals bounds how many log sources this device holds
	// open at once. Per-request budgets bound one request; this bounds the
	// device. A follow holds its slot for the life of the session.
	MaxConcurrentRetrievals = 4
)

// errSendFailed marks a failure to hand a chunk to the transport, so a dying
// connection is never attributed to the device's own files.
var errSendFailed = stderrors.New("sending log content failed")

// NewFileSource returns the file retriever sized for this transport.
func NewFileSource(logger *log.PrefixLogger) *logs.File {
	return logs.NewFile(logger,
		logs.WithChunkBytes(ContentChunkBytes),
		logs.WithMaxContentBytes(devicelogs.ResponseByteCeiling))
}

// NewJournalSource returns the journal retriever sized for this transport.
func NewJournalSource(logger *log.PrefixLogger, journalctl *client.Journalctl, opts ...logs.JournalOption) *logs.Journal {
	sized := append([]logs.JournalOption{
		logs.WithJournalChunkBytes(ContentChunkBytes),
		logs.WithJournalMaxContentBytes(devicelogs.ResponseByteCeiling),
	}, opts...)
	return logs.NewJournal(logger, journalctl, sized...)
}

func journalPriority(name string) client.JournalPriority {
	if name == "" {
		return ""
	}
	return client.JournalPriority(name)
}

func journalBoot(name string) client.JournalBoot {
	if name == "" {
		return ""
	}
	return client.JournalBoot(name)
}

// journalRequest and fileRequest translate; they do not validate. Path shape,
// containment, unit charset, priority spelling and the mutual exclusions are
// the source's rules, enforced where the source is actually opened. A second
// copy of a security boundary is how two copies drift.
func journalRequest(params *devicelogs.Params) logs.JournalRequest {
	req := logs.JournalRequest{
		Follow:    params.Follow,
		TailLines: params.TailLines,
		MaxLines:  params.MaxLines,
	}
	if params.LineOffset != nil {
		req.LineOffset = *params.LineOffset
	}
	if params.Journal != nil {
		req.Units = params.Journal.Units
		req.Priority = journalPriority(params.Journal.Priority)
		req.Boot = journalBoot(params.Journal.Boot)
		req.SinceSeconds = params.Journal.SinceSeconds
		req.SinceTime = params.Journal.SinceTime
		req.UntilTime = params.Journal.UntilTime
	}
	return req
}

func fileRequest(params *devicelogs.Params) logs.FileRequest {
	req := logs.FileRequest{
		Follow:    params.Follow,
		TailLines: params.TailLines,
		MaxLines:  params.MaxLines,
	}
	if params.LineOffset != nil {
		req.LineOffset = *params.LineOffset
	}
	if params.File != nil {
		req.Path = params.File.Path
	}
	return req
}

// codeFor names the outcome a device-side error reports. A new error must be
// mapped deliberately here rather than guessed from its text.
func codeFor(ctx context.Context, err error) (pb.DeviceLogResultCode, string) {
	if ctx.Err() != nil {
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_CANCELLED, "the retrieval was cancelled"
	}
	switch {
	case stderrors.Is(err, errors.ErrLogInvalidParameters):
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED, err.Error()
	case stderrors.Is(err, errors.ErrLogBootUnavailable):
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_BOOT_UNAVAILABLE, err.Error()
	case stderrors.Is(err, errors.ErrLogBufferExceeded):
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RESPONSE_TOO_LARGE, err.Error()
	case stderrors.Is(err, errors.ErrLogScanIncomplete):
		// Both the wall-clock budget and the entry budget land here: the
		// remedy is the same, a narrower filter or a smaller page. The message
		// separates them for an operator.
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_DEVICE_TIMEOUT, err.Error()
	case stderrors.Is(err, errors.ErrNotFound):
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_FOUND, err.Error()
	case stderrors.Is(err, errors.ErrLogSourceNotPermitted):
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_PERMITTED, err.Error()
	case stderrors.Is(err, errors.ErrLogSourceNotRegularFile):
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_REGULAR_FILE, err.Error()
	case stderrors.Is(err, errors.ErrLogSourceNotTextEncoded):
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_TEXT_ENCODED, err.Error()
	case stderrors.Is(err, errors.ErrLogSourceNotReadable):
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_SOURCE_NOT_READABLE, err.Error()
	case stderrors.Is(err, errors.ErrLogCursorLost):
		// A retrieval failure rather than a source verdict: the source is
		// there and readable, and the same request may succeed next time.
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED, err.Error()
	default:
		return pb.DeviceLogResultCode_DEVICE_LOG_RESULT_CODE_RETRIEVAL_FAILED, err.Error()
	}
}

func contentBytes(lines []string) int64 {
	var total int64
	for _, line := range lines {
		total += int64(len(line)) + 1
	}
	return total
}

func sendFailure(err error) error {
	return fmt.Errorf("%w: %w", errSendFailed, err)
}

// runeBoundary finds the largest cut no longer than max that does not split a
// rune, always making progress.
func runeBoundary(s string, max int) int {
	if len(s) <= max {
		return len(s)
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut == 0 {
		cut = max
	}
	return cut
}
