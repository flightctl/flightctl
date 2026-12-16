package firmware

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func makeAccepted(kind phaseResultKind, rev int64) []byte {
	result := phaseResult{
		Kind:     kind,
		Identity: phaseIdentity{AttemptID: "attempt-1", CheckpointRevision: rev},
	}
	data, _ := json.Marshal(result)
	return data
}

func TestClassifyAuthState(t *testing.T) {
	tests := []struct {
		name       string
		record     *phaseRecord
		hasAuthCap bool
		want       AuthDispatchState
	}{
		{
			name:       "When nil record it should be NotReady",
			record:     nil,
			hasAuthCap: true,
			want:       AuthDispatchNotReady,
		},
		{
			name:       "When no auth cap it should be NotReady",
			record:     &phaseRecord{},
			hasAuthCap: false,
			want:       AuthDispatchNotReady,
		},
		{
			name: "When rev1 selection only it should be NotReady",
			record: &phaseRecord{
				Checkpoint:  &phaseCheckpoint{Revision: 1},
				Acquisition: nil,
			},
			hasAuthCap: true,
			want:       AuthDispatchNotReady,
		},
		{
			name: "When rev2 acquisition complete with no auth result it should be Eligible",
			record: &phaseRecord{
				Checkpoint:  &phaseCheckpoint{Revision: 2},
				Acquisition: &phaseAcquisitionRecord{Complete: true},
				Dispatches:  2,
			},
			hasAuthCap: true,
			want:       AuthDispatchEligible,
		},
		{
			name: "When rev2 with pending dispatch it should be Pending",
			record: &phaseRecord{
				Checkpoint:  &phaseCheckpoint{Revision: 2},
				Acquisition: &phaseAcquisitionRecord{Complete: true},
				Dispatches:  2,
				Pending:     &phaseIdentity{AttemptID: "attempt-1"},
			},
			hasAuthCap: true,
			want:       AuthDispatchPending,
		},
		{
			name: "When rev3 accepted it should be Complete",
			record: &phaseRecord{
				Checkpoint:  &phaseCheckpoint{Revision: 3},
				Acquisition: &phaseAcquisitionRecord{Complete: true},
				Dispatches:  3,
			},
			hasAuthCap: true,
			want:       AuthDispatchComplete,
		},
		{
			name: "When accepted Failed at rev2 it should be Failed",
			record: &phaseRecord{
				Checkpoint:       &phaseCheckpoint{Revision: 2},
				Acquisition:      &phaseAcquisitionRecord{Complete: true},
				Dispatches:       3,
				Accepted:         makeAccepted(phaseFailed, 2),
				acceptedIdentity: phaseIdentity{AttemptID: "attempt-1", CheckpointRevision: 2},
			},
			hasAuthCap: true,
			want:       AuthDispatchFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyAuthState(tt.record, tt.hasAuthCap)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestAuthDispatchCeiling(t *testing.T) {
	tests := []struct {
		name        string
		maxAttempts int
		hasAuthCap  bool
		want        int
		wantErr     bool
	}{
		{name: "When no auth cap it should be 1+max", maxAttempts: 3, hasAuthCap: false, want: 4},
		{name: "When auth cap it should be 2+max", maxAttempts: 3, hasAuthCap: true, want: 5},
		{name: "When zero attempts no auth", maxAttempts: 0, hasAuthCap: false, want: 1},
		{name: "When zero attempts with auth", maxAttempts: 0, hasAuthCap: true, want: 2},
		{name: "When overflow with auth it should error", maxAttempts: math.MaxInt - 1, hasAuthCap: true, wantErr: true},
		{name: "When negative it should error", maxAttempts: -1, hasAuthCap: false, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := AuthDispatchCeiling(tt.maxAttempts, tt.hasAuthCap)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.want, got)
			}
		})
	}
}

func TestValidateAuthPrerequisites(t *testing.T) {
	tests := []struct {
		name    string
		record  *phaseRecord
		caps    []string
		wantErr string
	}{
		{
			name:    "When nil record it should fail",
			record:  nil,
			caps:    []string{authenticationContinuation},
			wantErr: "no phase record",
		},
		{
			name: "When missing capability it should fail",
			record: &phaseRecord{
				Checkpoint:  &phaseCheckpoint{Revision: 2},
				Acquisition: &phaseAcquisitionRecord{Complete: true},
				Dispatches:  2,
			},
			caps:    []string{"acquisitionContinuation"},
			wantErr: "does not declare",
		},
		{
			name: "When acquisition not complete it should fail",
			record: &phaseRecord{
				Checkpoint: &phaseCheckpoint{Revision: 1},
			},
			caps:    []string{authenticationContinuation},
			wantErr: "not complete",
		},
		{
			name: "When pending dispatch it should fail",
			record: &phaseRecord{
				Checkpoint:  &phaseCheckpoint{Revision: 2},
				Acquisition: &phaseAcquisitionRecord{Complete: true},
				Dispatches:  2,
				Pending:     &phaseIdentity{AttemptID: "attempt-1"},
			},
			caps:    []string{authenticationContinuation},
			wantErr: "blocked",
		},
		{
			name: "When prior auth failed it should fail terminally",
			record: &phaseRecord{
				Checkpoint:       &phaseCheckpoint{Revision: 2},
				Acquisition:      &phaseAcquisitionRecord{Complete: true},
				Dispatches:       3,
				Accepted:         makeAccepted(phaseFailed, 2),
				acceptedIdentity: phaseIdentity{AttemptID: "attempt-1", CheckpointRevision: 2},
			},
			caps:    []string{authenticationContinuation},
			wantErr: "failed terminally",
		},
		{
			name: "When eligible it should pass",
			record: &phaseRecord{
				Checkpoint:  &phaseCheckpoint{Revision: 2},
				Acquisition: &phaseAcquisitionRecord{Complete: true},
				Dispatches:  2,
			},
			caps: []string{authenticationContinuation},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateAuthPrerequisites(tt.record, tt.caps)
			if tt.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
