package firmware

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
)

// AuthDispatchState tracks whether authentication can be dispatched
// for the current attempt.
type AuthDispatchState int

const (
	// AuthDispatchNotReady indicates selection-only rev1 or acquisition
	// incomplete — no authentication dispatch is due.
	AuthDispatchNotReady AuthDispatchState = iota
	// AuthDispatchEligible indicates accepted acquisition rev2 is complete
	// and no auth operation has been dispatched for this attempt.
	AuthDispatchEligible
	// AuthDispatchPending indicates an auth dispatch is in progress
	// awaiting an accepted outcome.
	AuthDispatchPending
	// AuthDispatchComplete indicates a rev3 authentication checkpoint
	// has been accepted.
	AuthDispatchComplete
	// AuthDispatchFailed indicates auth failed terminally for this
	// attempt — no automatic retry.
	AuthDispatchFailed
)

// authenticationContinuation is the release descriptor capability that
// must be declared for auth-capable dispatch.
const authenticationContinuation = "authenticationContinuation"

// ClassifyAuthState determines the authentication dispatch state from
// the durable phase record. The hasAuthCap parameter indicates whether
// the release declares the authenticationContinuation capability.
func ClassifyAuthState(record *phaseRecord, hasAuthCap bool) AuthDispatchState {
	if record == nil || !hasAuthCap {
		return AuthDispatchNotReady
	}

	// Check for rev1 selection-only (no acquisition or not complete).
	if record.Acquisition == nil || !record.Acquisition.Complete {
		return AuthDispatchNotReady
	}

	// Check checkpoint revision to determine auth state.
	if record.Checkpoint == nil {
		return AuthDispatchNotReady
	}

	// Rev2 acquisition complete — check for auth result.
	if record.Checkpoint.Revision == 2 {
		// Check for pending auth dispatch.
		if record.Pending != nil {
			return AuthDispatchPending
		}
		// Check for accepted auth result.
		if len(record.Accepted) != 0 {
			kind := classifyAcceptedKind(record.Accepted)
			if kind == phaseFailed {
				return AuthDispatchFailed
			}
			if kind == phaseCheckpointResult && record.acceptedIdentity.CheckpointRevision == 3 {
				return AuthDispatchComplete
			}
		}
		return AuthDispatchEligible
	}

	if record.Checkpoint.Revision >= 3 {
		return AuthDispatchComplete
	}

	return AuthDispatchNotReady
}

// classifyAcceptedKind extracts the result kind from accepted JSON.
func classifyAcceptedKind(accepted []byte) phaseResultKind {
	var partial struct {
		Kind phaseResultKind `json:"kind"`
	}
	if err := unmarshalJSONPartial(accepted, &partial); err != nil {
		return ""
	}
	return partial.Kind
}

// AuthDispatchCeiling returns the maximum dispatch count. For an
// auth-capable release: 2 + MaxAttempts (1 selection + at most
// MaxAttempts acquisitions + 1 reserved auth). Non-auth releases
// use the existing 1 + MaxAttempts.
func AuthDispatchCeiling(maxAttempts int, hasAuthCap bool) (int, error) {
	if maxAttempts < 0 {
		return 0, errors.New("negative max attempts")
	}
	if !hasAuthCap {
		// Existing ceiling: 1 + MaxAttempts.
		ceiling := 1 + maxAttempts
		if ceiling < 1 {
			return 0, errors.New("dispatch ceiling overflow")
		}
		return ceiling, nil
	}
	// Auth ceiling: 2 + MaxAttempts.
	if maxAttempts > math.MaxInt-2 {
		return 0, errors.New("dispatch ceiling overflow")
	}
	return 2 + maxAttempts, nil
}

// ValidateAuthPrerequisites checks all conditions before dispatching
// an authentication operation:
//   - Release must declare authenticationContinuation capability
//   - Acquisition must be complete with rev2 checkpoint
//   - No pending dispatch (held by existing guard)
//   - No prior failed auth result (terminal)
//   - Same attempt binding
func ValidateAuthPrerequisites(record *phaseRecord, releaseCaps []string) error {
	if record == nil {
		return errors.New("no phase record for auth validation")
	}
	if !slices.Contains(releaseCaps, authenticationContinuation) {
		return errors.New("release does not declare authenticationContinuation")
	}
	if record.Acquisition == nil || !record.Acquisition.Complete {
		return errors.New("acquisition not complete")
	}
	if record.Checkpoint == nil || record.Checkpoint.Revision < 2 {
		return errors.New("no accepted rev2 checkpoint")
	}
	if record.Pending != nil {
		return fmt.Errorf("auth dispatch blocked: %w", errPhasePending)
	}

	// Check for terminal auth failure.
	state := ClassifyAuthState(record, true)
	if state == AuthDispatchFailed {
		return errors.New("prior auth attempt failed terminally")
	}
	if state == AuthDispatchComplete {
		return errors.New("auth already complete")
	}
	if state != AuthDispatchEligible {
		return errors.New("auth dispatch not eligible")
	}

	return nil
}

// unmarshalJSONPartial extracts partial fields from JSON.
func unmarshalJSONPartial(data []byte, v any) error {
	return json.Unmarshal(data, v)
}
