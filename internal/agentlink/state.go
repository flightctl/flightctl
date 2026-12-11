package agentlink

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/google/uuid"
)

// Phase is a forwarded request's claim phase.
//
//	PENDING  --claim-->  CLAIMED  --outcome fixed-->  CLOSED
//	   |                                                 ^
//	   +---------------- caller gone / expiry -----------+
//
// Transitions are one-way. CLAIMED never returns to PENDING and CLOSED is
// terminal, so a redelivery can never walk the phase backwards into a second
// start.
type Phase string

const (
	// PhasePending is the state the serving replica creates before it
	// forwards anything. It is the only phase a claim may win from.
	PhasePending Phase = "PENDING"
	// PhaseClaimed means an owner took responsibility for this identifier.
	//
	// It proves exactly that and nothing more. It does not prove the agent
	// received the request, and it does not prove any retrieval is running --
	// only the agent's own messages for this requestId are that.
	PhaseClaimed Phase = "CLAIMED"
	// PhaseClosed means the outcome is fixed. It is terminal.
	PhaseClosed Phase = "CLOSED"
)

// RequestState is what lives at a request's state key: its claim phase, and
// who is serving the caller it belongs to.
//
// The field order is the JSON field order, and the JSON form is compared
// byte-for-byte by the conditional write that moves the phase, so this struct
// must stay a flat set of scalars with a stable order. A map here, or any
// field whose encoding is not deterministic, would silently break the fence
// into a write that sometimes fails for no reason.
type RequestState struct {
	Phase            Phase  `json:"phase"`
	RequestID        string `json:"requestId"`
	OrgID            string `json:"orgId"`
	DeviceName       string `json:"deviceName"`
	ServingReplicaID string `json:"servingReplicaId"`
}

func (s RequestState) encode() ([]byte, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encoding request state for %s: %w", s.RequestID, err)
	}
	return raw, nil
}

// ClaimOutcome is what an attempted PENDING -> CLAIMED transition found.
type ClaimOutcome int

const (
	// ClaimWon means this delivery made the transition and is the one
	// delivery that may write a request message to the link.
	ClaimWon ClaimOutcome = iota
	// ClaimAlreadyHeld means the phase had already moved on: another delivery
	// of the same request claimed it, or its outcome is already fixed. This
	// delivery writes no request message and reports what it found.
	ClaimAlreadyHeld
	// ClaimStateGone means the state is absent or expired, so no caller
	// remains. It is a refusal and never permission to create the state
	// fresh: absence of the fence is not absence of a running request.
	ClaimStateGone
	// ClaimLinkLost means the owner no longer holds a link registered under
	// the linkId this request was resolved for. Nothing was written to any
	// link, which makes it the one refusal a caller may re-resolve after.
	ClaimLinkLost
)

func (o ClaimOutcome) String() string {
	switch o {
	case ClaimWon:
		return "won"
	case ClaimAlreadyHeld:
		return "already held"
	case ClaimStateGone:
		return "state gone"
	case ClaimLinkLost:
		return "link lost"
	default:
		return "unknown"
	}
}

// stateStore is the shared half of the claim phase that both the serving
// replica and the owner touch.
type stateStore struct {
	kv kvstore.KVStore
}

func stateKey(requestID string) string {
	k := kvstore.AgentLinkRequestStateKey{RequestID: requestID}
	return k.ComposeKey()
}

// createPending writes a request's initial state before anything is
// forwarded. The requestId is service-wide unique and never reused, so this
// never races another writer for the same key.
func (s stateStore) createPending(ctx context.Context, state RequestState) error {
	raw, err := state.encode()
	if err != nil {
		return err
	}
	if err := s.kv.Set(ctx, stateKey(state.RequestID), raw, RequestStateTTL); err != nil {
		return fmt.Errorf("creating request state for %s: %w", state.RequestID, err)
	}
	return nil
}

// renew extends a request's state lifetime without touching its phase.
//
// It refreshes the TTL rather than rewriting the value precisely because the
// phase is not the serving replica's to set: by the time the first renewal
// runs the owner may already have moved it to CLAIMED, and rewriting the
// value the serving replica last knew would walk that transition backwards.
func (s stateStore) renew(ctx context.Context, requestID string) error {
	if err := s.kv.SetExpire(ctx, stateKey(requestID), RequestStateTTL); err != nil {
		return fmt.Errorf("renewing request state for %s: %w", requestID, err)
	}
	return nil
}

// release removes a request's state, which is how the owner learns that no
// reader remains.
func (s stateStore) release(ctx context.Context, requestID string) error {
	if err := s.kv.Delete(ctx, stateKey(requestID)); err != nil {
		return fmt.Errorf("releasing request state for %s: %w", requestID, err)
	}
	return nil
}

// alive reports whether a request still has a caller behind it.
func (s stateStore) alive(ctx context.Context, requestID string) (bool, error) {
	present, err := s.kv.Exists(ctx, stateKey(requestID))
	if err != nil {
		return false, fmt.Errorf("checking request state for %s: %w", requestID, err)
	}
	return present, nil
}

// read returns a request's current state, or nil when none remains.
func (s stateStore) read(ctx context.Context, requestID string) (*RequestState, []byte, error) {
	raw, err := s.kv.Get(ctx, stateKey(requestID))
	if err != nil {
		return nil, nil, fmt.Errorf("reading request state for %s: %w", requestID, err)
	}
	if len(raw) == 0 {
		return nil, nil, nil
	}
	var state RequestState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, nil, fmt.Errorf("decoding request state for %s: %w", requestID, err)
	}
	return &state, raw, nil
}

// claim attempts PENDING -> CLAIMED for one delivery of a forwarded request.
//
// The predicate spans two records and is evaluated in one step: the caller's
// state must still be PENDING, and the device's dispatch registration must
// still name this owner holding exactly this linkId. Splitting it would leave
// a window in which the registration moved between the two reads, and a
// request would start on a link it was no longer authorized against.
//
// Losing is not an error. A second delivery of the same request is an ordinary
// event on an at-least-once stream, and the whole point of the phase is that
// it loses quietly and writes nothing.
func (s stateStore) claim(ctx context.Context, requestID string, orgID uuid.UUID, deviceName, ownerReplicaID, linkID string) (ClaimOutcome, error) {
	state, raw, err := s.read(ctx, requestID)
	if err != nil {
		return ClaimStateGone, err
	}
	if state == nil {
		return ClaimStateGone, nil
	}
	if state.Phase != PhasePending {
		return ClaimAlreadyHeld, nil
	}

	claimed := *state
	claimed.Phase = PhaseClaimed
	next, err := claimed.encode()
	if err != nil {
		return ClaimStateGone, err
	}

	// The guard is the exact registration an owner holding this link would
	// have written. Composing it rather than reading it is what makes the
	// check atomic with the phase transition.
	registration, err := json.Marshal(Registration{ReplicaID: ownerReplicaID, LinkID: linkID})
	if err != nil {
		return ClaimStateGone, fmt.Errorf("encoding expected registration for %s: %w", requestID, err)
	}

	dispatch := dispatchKey(orgID, deviceName)
	// A zero expiration keeps the state's existing TTL: claiming is not a
	// renewal, and the caller's liveness is the serving replica's to extend.
	won, err := s.kv.CompareAndSwapGuarded(ctx, stateKey(requestID), raw, next, 0, dispatch, registration)
	if err != nil {
		return ClaimStateGone, fmt.Errorf("claiming request %s: %w", requestID, err)
	}
	if won {
		return ClaimWon, nil
	}

	// The write was refused, and which of the two halves refused it decides
	// whether the caller may try elsewhere. Re-reading is not a second
	// predicate -- the claim already failed -- it only separates "someone
	// else holds this request" from "this owner no longer holds the link",
	// and only the latter proves nothing was written to any link.
	after, _, err := s.read(ctx, requestID)
	if err != nil {
		return ClaimStateGone, err
	}
	switch {
	case after == nil:
		return ClaimStateGone, nil
	case after.Phase != PhasePending:
		return ClaimAlreadyHeld, nil
	default:
		return ClaimLinkLost, nil
	}
}

// close moves a request to its terminal phase once its outcome is fixed.
//
// It moves the phase rather than deleting the state, because deleting it would
// make a later redelivery indistinguishable from a request whose caller has
// gone, and the two are refused for different reasons.
func (s stateStore) close(ctx context.Context, requestID string) error {
	state, raw, err := s.read(ctx, requestID)
	if err != nil {
		return err
	}
	if state == nil || state.Phase == PhaseClosed {
		return nil
	}

	closed := *state
	closed.Phase = PhaseClosed
	next, err := closed.encode()
	if err != nil {
		return err
	}
	if _, err := s.kv.CompareAndSwapGuarded(ctx, stateKey(requestID), raw, next, 0, "", nil); err != nil {
		return fmt.Errorf("closing request %s: %w", requestID, err)
	}
	return nil
}
