package agentlink

import (
	"errors"
	"time"
)

// These are compiled implementation constants, not configuration. The design
// classifies the link's internal budgets as application-owned sizing with no
// service setting of their own, so changing one is a code change that arrives
// with its own reasoning rather than a knob a deployment can turn past the
// point where the parts still compose.
//
// How they compose is the property that matters, and it is stated here rather
// than left to be rediscovered:
//
//   - Each TTL is three times its refresh interval, so a healthy holder
//     survives two consecutive missed refreshes -- an ordinary scheduling
//     delay or a slow round trip never expires live state -- while a holder
//     that has actually died is detected within the TTL.
//   - AcceptanceBudget is shorter than every TTL. A request that is never
//     accepted therefore fails on its own budget, and never because a key it
//     was waiting on quietly expired underneath it.
//   - No interval here is a log-inactivity timeout. A perfectly quiet follow
//     is refreshed exactly as a busy one is, because the refreshes are driven
//     by time rather than by records.
const (
	// AcceptanceBudget bounds a request that has not been accepted yet: one
	// waiting for a registration to appear during a reconnect gap, or one
	// submitted whose owner has not yet written its acceptance record.
	//
	// It does not bound a healthy request after acceptance. A follow session
	// has no maximum duration, and nothing here may be read as one.
	AcceptanceBudget = 30 * time.Second

	// ResolvePollInterval is how often an unaccepted request re-checks for a
	// registration while it waits inside AcceptanceBudget.
	ResolvePollInterval = 250 * time.Millisecond

	// RequestStateTTL is how long a request's claim phase and caller liveness
	// survive without renewal. Its expiry means no reader remains.
	RequestStateTTL = 60 * time.Second
	// RequestStateRenewInterval is how often the serving replica renews that
	// state while its caller is connected. Renewal extends the lifetime
	// without resetting the phase, so a long follow keeps its CLAIMED marker.
	RequestStateRenewInterval = 20 * time.Second

	// ResponseTTL is how long a response key survives without a refresh.
	ResponseTTL = 60 * time.Second
	// ResponseHeartbeatInterval is how often the owner refreshes a response
	// key while the link it runs on is open. It is driven by time and not by
	// records, which is what lets the serving replica read a lapse as owner
	// loss rather than as silence.
	ResponseHeartbeatInterval = 20 * time.Second

	// OwnerCheckInterval is how often the serving replica re-checks that its
	// response key is still being refreshed. It is well below ResponseTTL so
	// the lapse is noticed promptly once it has actually happened.
	OwnerCheckInterval = 5 * time.Second

	// OrphanCheckInterval is how often the owner re-checks that each request
	// it runs still has a caller. On expiry it cancels that one request and
	// leaves the shared connection and the device's other requests alone.
	OrphanCheckInterval = 10 * time.Second

	// ResponseReadBlock bounds one blocking read of a response key, so a
	// reader notices cancellation and owner loss without polling tightly.
	ResponseReadBlock = 2 * time.Second

	// RequestStreamCapacity bounds a replica's shared inbound request stream.
	//
	// Publication is rejected at this bound rather than trimming, because the
	// stream is shared: trimming would discard a request belonging to some
	// other caller, which is a silent failure for a request that was already
	// accepted. Rejection fails only the request being published, and fails
	// it before it was accepted.
	RequestStreamCapacity = 1024
)

// The errors below name the cause and the stage a request failed at, which is
// what decides its REST status. They deliberately do not name HTTP statuses:
// mapping them is the REST layer's job, and the same cause maps to the same
// reason whether it is delivered before the header or as the terminal record.
var (
	// ErrDeviceUnreachable means no registration was ever found within the
	// acceptance budget, so nothing was submitted. It does not distinguish an
	// offline device from one that is still redialling.
	ErrDeviceUnreachable = errors.New("agent link: device has no live link")

	// ErrDeviceTimeout means the request was submitted and the acceptance
	// budget expired with no acceptance observed. The outcome is unknown, not
	// known to be unstarted, which is why it fails rather than re-resolving.
	ErrDeviceTimeout = errors.New("agent link: request was not accepted within the acceptance budget")

	// ErrRetrievalFailed means the outcome became ambiguous after submission:
	// the owner stopped refreshing, the send could not be completed, or the
	// response key went away before its terminal record was read. A claimed
	// request may already be running on an agent this replica can no longer
	// observe, so it is never re-resolved onto another owner.
	ErrRetrievalFailed = errors.New("agent link: request failed after submission")

	// ErrOverloaded means the owner's inbound request stream was at capacity,
	// so the request was refused before it was accepted and nothing was
	// started on the link.
	ErrOverloaded = errors.New("agent link: owner replica is at request capacity")
)
