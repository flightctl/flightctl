// Package logsession establishes a device log retrieval.
//
// A caller authorized at the REST boundary registers a pending session here
// before the device can see it, writes an opaque single-use session ID into
// the device's annotations, and notifies the device. The device's agent then
// opens a stream on the agent API and claims the session, which is where the
// session is bound to the authenticated device and organization. The query
// travels only over that authenticated stream.
package logsession

import (
	"errors"
	"sync"
	"time"

	pb "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/devicelogs"
	"github.com/google/uuid"
)

// DefaultSessionTTL is how long a session ID is accepted. It bounds the window
// in which a leaked identifier is worth anything, and it is the lifetime of the
// annotation a device reads it from.
const DefaultSessionTTL = 5 * time.Minute

// RecordBuffer is how many records the device may run ahead of the caller.
// Beyond it the device's sender blocks, which is backpressure rather than loss:
// a dropped record would silently change which lines a reader reconstitutes.
const RecordBuffer = 64

var (
	// ErrSessionNotFound reports an identifier that names no pending session,
	// one that was already claimed, or one that has expired. The three are
	// deliberately indistinguishable to the claimant.
	ErrSessionNotFound = errors.New("device log session not found")
	// ErrSessionNotOwned reports a claim from a device or organization the
	// session was not created for.
	ErrSessionNotOwned = errors.New("device log session belongs to another device")
	// ErrTooManySessions reports that the device already has as many log
	// sessions as it is allowed.
	ErrTooManySessions = errors.New("device is already serving the maximum number of log sessions")
)

// Record is one thing a device sent: either content or the terminal result,
// never both.
type Record struct {
	Payload *devicelogs.Payload
	Result  *Result
}

// Result ends a session. The code is transport-neutral, so what a caller is
// told does not depend on how the device said it.
type Result struct {
	Code    devicelogs.ResultCode
	Message string
}

// Terminal reports whether this record ends the session.
func (r Record) Terminal() bool { return r.Result != nil }

// Session is one pending or in-flight log retrieval.
type Session struct {
	ID         string
	OrgID      uuid.UUID
	DeviceName string
	Request    *pb.DeviceLogRequest
	ExpiresAt  time.Time

	// Records carries what the device sends. It is closed when the device's
	// stream ends, which is what tells a reader no further record is coming.
	Records chan Record

	claimed   bool
	closeOnce sync.Once
	done      chan struct{}
}

// Done is closed when the caller has gone away, so the device's stream can be
// released instead of filling a buffer nobody will read.
func (s *Session) Done() <-chan struct{} { return s.done }

// release marks the caller gone. It is idempotent.
func (s *Session) release() {
	s.closeOnce.Do(func() { close(s.done) })
}

// Registry holds the sessions one process is waiting on. It is deliberately
// in-process: a session is answered by the same instance that created it,
// exactly as a console session is.
type Registry struct {
	mu              sync.Mutex
	sessions        map[string]*Session
	perDevice       map[deviceKey]int
	maxPerDevice    int
	maxTotal        int
	now             func() time.Time
	newID           func() string
	ttl             time.Duration
	onSessionClosed func(*Session)
}

type deviceKey struct {
	org  uuid.UUID
	name string
}

// RegistryOption adjusts a registry.
type RegistryOption func(*Registry)

// WithMaxSessionsPerDevice bounds how many log sessions one device may have at
// once.
func WithMaxSessionsPerDevice(n int) RegistryOption {
	return func(r *Registry) {
		if n > 0 {
			r.maxPerDevice = n
		}
	}
}

// WithMaxSessions bounds how many log sessions one instance holds at once.
func WithMaxSessions(n int) RegistryOption {
	return func(r *Registry) {
		if n > 0 {
			r.maxTotal = n
		}
	}
}

// WithSessionTTL shortens how long a session ID is accepted.
func WithSessionTTL(d time.Duration) RegistryOption {
	return func(r *Registry) {
		if d > 0 {
			r.ttl = d
		}
	}
}

// WithClock replaces the registry's clock.
func WithClock(now func() time.Time) RegistryOption {
	return func(r *Registry) {
		if now != nil {
			r.now = now
		}
	}
}

// WithIDSource replaces the identifier source.
func WithIDSource(newID func() string) RegistryOption {
	return func(r *Registry) {
		if newID != nil {
			r.newID = newID
		}
	}
}

const (
	defaultMaxSessionsPerDevice = 2
	defaultMaxSessions          = 64
)

// NewRegistry returns an empty registry.
func NewRegistry(opts ...RegistryOption) *Registry {
	r := &Registry{
		sessions:     make(map[string]*Session),
		perDevice:    make(map[deviceKey]int),
		maxPerDevice: defaultMaxSessionsPerDevice,
		maxTotal:     defaultMaxSessions,
		now:          time.Now,
		newID:        func() string { return uuid.New().String() },
		ttl:          DefaultSessionTTL,
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// TTL reports how long a created session is accepted for.
func (r *Registry) TTL() time.Duration { return r.ttl }

// Create registers a pending session. It is registered before the caller
// publishes the identifier, so a device can never see an ID this process is
// not yet waiting on.
func (r *Registry) Create(orgID uuid.UUID, deviceName string, request *pb.DeviceLogRequest) (*Session, error) {
	if request == nil {
		return nil, errors.New("a log session needs a request")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	r.expireLocked()

	key := deviceKey{org: orgID, name: deviceName}
	if r.perDevice[key] >= r.maxPerDevice || len(r.sessions) >= r.maxTotal {
		return nil, ErrTooManySessions
	}

	session := &Session{
		ID:         r.newID(),
		OrgID:      orgID,
		DeviceName: deviceName,
		Request:    request,
		ExpiresAt:  r.now().Add(r.ttl),
		Records:    make(chan Record, RecordBuffer),
		done:       make(chan struct{}),
	}
	r.sessions[session.ID] = session
	r.perDevice[key]++
	return session, nil
}

// Claim hands the session to the device that was asked for it. The identity
// comes from the authenticated connection, never from the claim message, and a
// session may be claimed exactly once.
func (r *Registry) Claim(id string, orgID uuid.UUID, deviceName string) (*Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.expireLocked()

	session, ok := r.sessions[id]
	if !ok {
		return nil, ErrSessionNotFound
	}
	if session.OrgID != orgID || session.DeviceName != deviceName {
		// The session is left pending: a wrong claimant must not be able to
		// consume a session belonging to a device it is not.
		return nil, ErrSessionNotOwned
	}
	if session.claimed {
		return nil, ErrSessionNotFound
	}
	session.claimed = true
	return session, nil
}

// Close removes a session and releases anything still attached to it. It is
// safe to call more than once and for a session that was never registered.
func (r *Registry) Close(session *Session) {
	if session == nil {
		return
	}
	r.mu.Lock()
	if existing, ok := r.sessions[session.ID]; ok && existing == session {
		delete(r.sessions, session.ID)
		r.decrementLocked(deviceKey{org: session.OrgID, name: session.DeviceName})
	}
	closed := r.onSessionClosed
	r.mu.Unlock()

	session.release()
	if closed != nil {
		closed(session)
	}
}

// Len reports how many sessions are registered.
func (r *Registry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sessions)
}

// expireLocked drops sessions whose identifier is no longer accepted, so an
// abandoned request cannot hold a device's allowance forever.
//
// Expiry bounds how long an identifier is worth something, not how long a
// retrieval may run: a claimed session is already bound to its device and a
// followed log has no duration ceiling, so only an unclaimed session is swept.
func (r *Registry) expireLocked() {
	now := r.now()
	for id, session := range r.sessions {
		if session.claimed || now.Before(session.ExpiresAt) {
			continue
		}
		delete(r.sessions, id)
		r.decrementLocked(deviceKey{org: session.OrgID, name: session.DeviceName})
		session.release()
	}
}

func (r *Registry) decrementLocked(key deviceKey) {
	if r.perDevice[key] <= 1 {
		delete(r.perDevice, key)
		return
	}
	r.perDevice[key]--
}
