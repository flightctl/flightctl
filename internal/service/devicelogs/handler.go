package devicelogs

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/logsession"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// FirstMessageBudget bounds the wait for the device's first message. The
// device's own budget for assembling a page is 60 seconds; this leaves margin
// for the round trip. It is the only deadline the service imposes, it stops at
// the first message, and it is not a follow or inactivity timeout: a quiet
// followed log is healthy and must not be cut off.
const FirstMessageBudget = 90 * time.Second

// ServiceHandler retrieves logs through a device's own callback.
type ServiceHandler struct {
	devices  deviceservice.Service
	sessions *logsession.Manager
	maxLines int64
	log      logrus.FieldLogger
}

// NewServiceHandler returns a handler. A maxLines below one is replaced by the
// shipped default rather than refused, because the cap is not a caller's
// parameter and a misconfigured deployment should still serve logs.
func NewServiceHandler(devices deviceservice.Service, sessions *logsession.Manager, maxLines int64, log logrus.FieldLogger) (*ServiceHandler, error) {
	switch {
	case devices == nil:
		return nil, errors.New("device service is required")
	case sessions == nil:
		return nil, errors.New("log session manager is required")
	case log == nil:
		return nil, errors.New("logger is required")
	}
	if maxLines < 1 {
		maxLines = devicelogs.DefaultMaxLines
	}
	return &ServiceHandler{devices: devices, sessions: sessions, maxLines: maxLines, log: log}, nil
}

// GetDeviceLogs validates the request, checks the device can answer it, and
// opens the response.
func (h *ServiceHandler) GetDeviceLogs(ctx context.Context, orgId uuid.UUID, name string, req Request) (RecordStream, domain.Status) {
	params, status := validate(req)
	if status.Code != http.StatusOK {
		// A refused request reaches no device, and no device is read for it.
		return nil, status
	}
	// The cap is the deployment's, never the caller's.
	params.MaxLines = h.maxLines

	device, status := h.devices.GetDevice(ctx, orgId, name)
	if status.Code != http.StatusOK {
		// Returned unchanged: an absent device is a different 404 from an
		// absent log source, and the reason is what tells them apart.
		return nil, status
	}
	if agentCapability(device) == capabilityTooOld {
		return nil, statusCapabilityUnsupported(name, device.Status.SystemInfo.AgentVersion)
	}

	request, err := devicelogs.EncodeRequest(params)
	if err != nil {
		h.log.Errorf("GetDeviceLogs %s/%s: failed to encode the request: %v", orgId, name, err)
		return nil, domain.StatusInternalServerError("the log request could not be encoded")
	}

	session, status := h.sessions.StartSession(ctx, orgId, name, request)
	if status.Code != http.StatusOK {
		return nil, status
	}

	stream, status := openStream(ctx, session, h.sessions.CloseSession, FirstMessageBudget, devicelogs.ResponseByteCeiling)
	if status.Code != http.StatusOK {
		return nil, status
	}
	return stream, domain.StatusOK()
}

// UnavailableServiceHandler answers when the deployment cannot reach devices
// at all. It still refuses a malformed request, so a caller is told about its
// own mistake rather than about the deployment.
type UnavailableServiceHandler struct{}

func NewUnavailableServiceHandler() *UnavailableServiceHandler { return &UnavailableServiceHandler{} }

func (h *UnavailableServiceHandler) GetDeviceLogs(_ context.Context, _ uuid.UUID, _ string, req Request) (RecordStream, domain.Status) {
	if _, status := validate(req); status.Code != http.StatusOK {
		return nil, status
	}
	return nil, domain.NewFailureStatus(http.StatusServiceUnavailable, devicelogs.ReasonDeviceUnreachable,
		"this server is not running the device log session layer, so no device can be reached")
}

// Stream renders the records of one response.
type Stream struct {
	first        *Record
	session      *logsession.Session
	close        func(*logsession.Session)
	terminalSeen bool
	done         bool
	contentBytes int64
	ceiling      int64
}

// openStream waits for the device's first message. Returning a stream commits
// the response to 200, so everything that can fail before any content exists
// must fail here.
func openStream(
	ctx context.Context,
	session *logsession.Session,
	closeFn func(*logsession.Session),
	budget time.Duration,
	ceiling int64,
) (*Stream, domain.Status) {
	deadline := time.NewTimer(budget)
	defer deadline.Stop()

	select {
	case record, ok := <-session.Records:
		if !ok {
			closeFn(session)
			return nil, statusFromResult(nil)
		}
		if record.Terminal() {
			closeFn(session)
			if isSuccess(record.Result) {
				// A valid source with nothing in it is a success with one
				// empty record, not a 204 and not a 404.
				return &Stream{first: &Record{}, terminalSeen: true, ceiling: ceiling}, domain.StatusOK()
			}
			return nil, statusFromResult(record.Result)
		}
		first := contentRecord(record)
		stream := &Stream{first: &first, session: session, close: closeFn, ceiling: ceiling}
		if !stream.charge(first.Content) {
			closeFn(session)
			return nil, statusResponseTooLarge(ceiling)
		}
		return stream, domain.StatusOK()

	case <-deadline.C:
		closeFn(session)
		return nil, domain.NewFailureStatus(http.StatusGatewayTimeout, devicelogs.ReasonDeviceTimeout,
			"the device did not respond within "+budget.String())

	case <-ctx.Done():
		closeFn(session)
		return nil, statusCallerGone()
	}
}

// Next returns the next record of the response.
func (s *Stream) Next(ctx context.Context) (Record, bool) {
	if s.done {
		return Record{}, false
	}
	if s.first != nil {
		record := *s.first
		s.first = nil
		s.done = s.terminalSeen
		return record, true
	}

	select {
	case record, ok := <-s.session.Records:
		if !ok {
			s.done = true
			if s.terminalSeen {
				return Record{}, false
			}
			// A body never ends silently without an outcome.
			return terminalRecord(statusFromResult(nil)), true
		}
		if record.Terminal() {
			s.done = true
			s.terminalSeen = true
			if isSuccess(record.Result) {
				// Success carries no terminal record.
				return Record{}, false
			}
			return terminalRecord(statusFromResult(record.Result)), true
		}
		content := contentRecord(record)
		if !s.charge(content.Content) {
			s.done = true
			s.terminalSeen = true
			return terminalRecord(statusResponseTooLarge(s.ceiling)), true
		}
		return content, true

	case <-ctx.Done():
		// The caller has gone, so no outcome is invented for it.
		s.done = true
		return Record{}, false
	}
}

// Close releases the retrieval. It is idempotent.
func (s *Stream) Close() {
	if s.close == nil {
		return
	}
	closeFn := s.close
	s.close = nil
	closeFn(s.session)
}

// charge accounts for content against the response ceiling. The boundary is
// inclusive and a record that would cross it is not delivered in part.
func (s *Stream) charge(content string) bool {
	if int64(len(content)) > s.ceiling-s.contentBytes {
		return false
	}
	s.contentBytes += int64(len(content))
	return true
}

func contentRecord(record logsession.Record) Record {
	if record.Payload == nil {
		return Record{}
	}
	return Record{
		Content:         record.Payload.Content,
		BacklogComplete: record.Payload.BacklogComplete,
		Truncated:       record.Payload.Truncated,
		Rotated:         record.Payload.Rotated,
	}
}

func terminalRecord(status domain.Status) Record {
	return Record{Status: &status}
}
