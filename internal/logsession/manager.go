package logsession

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"time"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

// cleanupBudget bounds a rollback that must outlive the caller's request.
const cleanupBudget = 30 * time.Second

// errDeviceCannotServeLogs abandons an annotation write whose device turned out
// to be ineligible once the write had the stored device in hand. The caller
// reports the refusal it recorded alongside it, so this error stands only for
// "nothing was written".
var errDeviceCannotServeLogs = stderrors.New("device cannot serve log sessions")

// Notifier wakes a device that has a pending log session.
type Notifier interface {
	NotifyDeviceLogs(ctx context.Context, orgId uuid.UUID, name string) error
	ClearDeviceLogsNotification(ctx context.Context, orgId uuid.UUID, name string) error
}

// Manager turns an authorized log request into a session the device can claim.
type Manager struct {
	deviceSvc deviceservice.Service
	registry  *Registry
	notifier  Notifier
	log       logrus.FieldLogger
}

// NewManager returns a manager. Every dependency is required.
func NewManager(deviceSvc deviceservice.Service, registry *Registry, notifier Notifier, log logrus.FieldLogger) (*Manager, error) {
	switch {
	case deviceSvc == nil:
		return nil, stderrors.New("device service is required")
	case registry == nil:
		return nil, stderrors.New("session registry is required")
	case notifier == nil:
		return nil, stderrors.New("notifier is required")
	case log == nil:
		return nil, stderrors.New("logger is required")
	}
	return &Manager{deviceSvc: deviceSvc, registry: registry, notifier: notifier, log: log}, nil
}

// StartSession registers a pending session and publishes its identifier to the
// device.
//
// The order is load-bearing. The session is registered before the identifier
// is written anywhere a device can read it, so an agent can never present an
// identifier this process is not already waiting on.
func (m *Manager) StartSession(ctx context.Context, orgId uuid.UUID, deviceName string, request *pb.DeviceLogRequest) (*Session, domain.Status) {
	device, status := m.deviceSvc.GetDevice(ctx, orgId, deviceName)
	if status.Code != http.StatusOK {
		return nil, status
	}
	if status := deviceAcceptsSessions(device); status.Code != http.StatusOK {
		return nil, status
	}

	session, err := m.registry.Create(orgId, deviceName, request)
	if err != nil {
		if stderrors.Is(err, ErrTooManySessions) {
			return nil, domain.NewFailureStatus(http.StatusTooManyRequests, devicelogs.ReasonDeviceBusy, err.Error())
		}
		return nil, domain.StatusInternalServerError(err.Error())
	}

	if status := m.modifyAnnotations(ctx, orgId, deviceName, requireEligible, addSession(session.ID, session.ExpiresAt)); status.Code != http.StatusOK {
		m.registry.Close(session)
		// A device that vanished while the annotation was being written is a
		// 404 rather than whatever the write reported.
		if _, deviceStatus := m.deviceSvc.GetDevice(ctx, orgId, deviceName); deviceStatus.Code != http.StatusOK {
			return nil, deviceStatus
		}
		return nil, status
	}

	if err := m.notifier.NotifyDeviceLogs(ctx, orgId, deviceName); err != nil {
		// The agent still discovers the session on its next poll, so a failed
		// wake-up costs latency rather than the session.
		m.log.Warnf("StartSession: failed to notify device %s of a log session: %v", deviceName, err)
	}
	return session, domain.StatusOK()
}

// CloseSession removes the session and its annotation. It runs on a budget of
// its own so a caller who has already gone away cannot leave the identifier
// published, and it removes the identifier whatever state the device has
// reached in the meantime: a device that stopped being able to serve logs
// after the session started is exactly the device that must not be left
// advertising one. Only this session's own identifier is removed; anything
// else stored under the annotation is left alone.
func (m *Manager) CloseSession(session *Session) {
	if session == nil {
		return
	}
	m.registry.Close(session)

	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), cleanupBudget)
	defer cancel()

	if status := m.modifyAnnotations(ctx, session.OrgID, session.DeviceName, alreadyPublished, removeSession(session.ID)); status.Code != http.StatusOK {
		// Neither the session identifier nor the reported message is logged.
		// The identifier alone admits no one, because a session is claimed
		// only by the device it was created for, but it is single-use and
		// still not log material; and the message is free text from the write
		// path that can quote the annotation, which holds the identifiers of
		// every other session on the device.
		m.log.Warnf("CloseSession: failed to remove a log session from device %s: status %d",
			session.DeviceName, status.Code)
	}
	if err := m.notifier.ClearDeviceLogsNotification(ctx, session.OrgID, session.DeviceName); err != nil {
		m.log.Warnf("CloseSession: failed to clear the log notification for device %s: %v", session.DeviceName, err)
	}
}

// deviceAcceptsSessions refuses the states in which a device is known not to
// be able to answer. These are positive facts about the device recorded by the
// control plane, not a guess about connectivity, so they are reported as the
// same unavailability a device with no agent answering gets, with a message
// naming the actual state.
func deviceAcceptsSessions(device *domain.Device) domain.Status {
	if device == nil {
		return domain.StatusInternalServerError("the device service returned no device")
	}
	if device.Spec != nil && device.Spec.Decommissioning != nil {
		return unavailable("device %q is decommissioned and cannot serve logs", deviceName(device))
	}
	annotations := util.EnsureMap(lo.FromPtr(device.Metadata.Annotations))
	if annotations[domain.DeviceAnnotationAwaitingReconnect] == "true" {
		return unavailable("device %q is awaiting reconnection after a restore and cannot serve logs", deviceName(device))
	}
	if annotations[domain.DeviceAnnotationConflictPaused] == "true" {
		return unavailable("device %q is paused due to conflicts and cannot serve logs", deviceName(device))
	}
	return domain.StatusOK()
}

func unavailable(format string, args ...any) domain.Status {
	return domain.NewFailureStatus(http.StatusServiceUnavailable, devicelogs.ReasonDeviceUnreachable,
		fmt.Sprintf(format, args...))
}

func deviceName(device *domain.Device) string {
	return lo.FromPtr(device.Metadata.Name)
}

// sessionGuard says whether a write has to find the device still able to
// serve logs. Publishing an identifier does: it asks the device for something
// new. Removing one that is already published does not, and must not, because
// the identifier has to come down whatever state the device has reached since.
type sessionGuard bool

const (
	requireEligible  sessionGuard = true
	alreadyPublished sessionGuard = false
)

// modifyAnnotations rewrites the device's log session annotation.
//
// updater runs against the device the write is applied to rather than a
// snapshot read beforehand, and runs again whenever a concurrent write forces
// the update to be retried. That is what keeps a session another request added
// or removed in the meantime, and it is why only this one annotation is sent:
// every other annotation, and every other field of the device, is left as
// stored instead of being written back from a snapshot that may have aged.
//
// A guarded write judges the row it lands on, so a device that became
// ineligible after the caller looked at it is refused rather than annotated.
func (m *Manager) modifyAnnotations(ctx context.Context, orgId uuid.UUID, deviceName string, guard sessionGuard, updater func(string) (string, error)) domain.Status {
	var refusal *domain.Status
	status := m.deviceSvc.UpdateDeviceAnnotations(ctx, orgId, deviceName, nil, nil, deviceservice.AnnotationUpdateOptions{
		Merge: func(current *domain.Device) (map[string]string, []string, error) {
			if accepted := deviceAcceptsSessions(current); guard == requireEligible && accepted.Code != http.StatusOK {
				refusal = &accepted
				return nil, nil, errDeviceCannotServeLogs
			}
			annotations := util.EnsureMap(lo.FromPtr(current.Metadata.Annotations))
			updated, err := updater(annotations[domain.DeviceAnnotationLogs])
			if err != nil {
				return nil, nil, err
			}
			return map[string]string{domain.DeviceAnnotationLogs: updated}, nil, nil
		},
	})
	if refusal != nil {
		return *refusal
	}
	return status
}

func addSession(sessionID string, expiresAt time.Time) func(string) (string, error) {
	return func(existing string) (string, error) {
		sessions, err := decodeSessions(existing)
		if err != nil {
			return "", err
		}
		sessions = append(sessions, domain.DeviceLogSession{SessionID: sessionID, ExpiresAt: expiresAt})
		return encodeSessions(sessions)
	}
}

func removeSession(sessionID string) func(string) (string, error) {
	return func(existing string) (string, error) {
		if existing == "" {
			return "", nil
		}
		sessions, err := decodeSessions(existing)
		if err != nil {
			return "", err
		}
		kept := make([]domain.DeviceLogSession, 0, len(sessions))
		for _, session := range sessions {
			if session.SessionID != sessionID {
				kept = append(kept, session)
			}
		}
		if len(kept) == 0 {
			return "", nil
		}
		return encodeSessions(kept)
	}
}

func decodeSessions(existing string) ([]domain.DeviceLogSession, error) {
	if existing == "" {
		return nil, nil
	}
	var sessions []domain.DeviceLogSession
	if err := json.Unmarshal([]byte(existing), &sessions); err != nil {
		return nil, err
	}
	return sessions, nil
}

func encodeSessions(sessions []domain.DeviceLogSession) (string, error) {
	encoded, err := json.Marshal(sessions)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
