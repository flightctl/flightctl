package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/stretchr/testify/require"
)

func TestAcquisitionEffectiveGrant(t *testing.T) {
	d := &policy.ReleaseDescriptor{AcquisitionContinuation: true, Access: &policy.PhaseAccess{
		Prepare: &policy.AccessGrant{WorkspaceWrite: true, NetworkRepositories: []string{"payload", "sidecar", "unused"},
			CredentialRepositories: []string{"sidecar", "unused"}},
	}}
	local := config.UpdaterAccessPolicy{Prepare: config.UpdaterAccessGrant{
		WorkspaceWrite: true, NetworkRepositories: []string{"payload", "sidecar", "unused"},
		CredentialRepositories: []string{"unused"},
	}}
	selected := firmwaretransport.Binding{APIVersion: firmwaretransport.Version, Sources: []firmwaretransport.Source{
		{Repository: "payload", URL: "https://payload.example/capsules"},
		{Repository: "sidecar", URL: "https://sidecar.example/signatures", Auth: &firmwaretransport.Auth{Token: "canary"}},
	}}
	grant, err := acquisitionGrant(d, phasePrepare, nil, local)
	require.NoError(t, err)
	require.Equal(t, &policy.AccessGrant{}, grant)
	_, err = acquisitionGrant(d, phasePrepare, &phaseSource{binding: &selected}, local)
	require.Error(t, err)
	local.Prepare.CredentialRepositories = append(local.Prepare.CredentialRepositories, "sidecar")
	grant, err = acquisitionGrant(d, phasePrepare, &phaseSource{binding: &selected}, local)
	require.NoError(t, err)
	require.Equal(t, []string{"payload", "sidecar"}, grant.NetworkRepositories)
	require.Equal(t, []string{"sidecar"}, grant.CredentialRepositories)
}

func TestAcquisitionSystemTrustReadsThroughFileio(t *testing.T) {
	root := t.TempDir()
	bundle := "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"
	require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(bundle)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, bundle), []byte("trust"), 0o600))
	reader := fileio.NewReader(fileio.WithReaderRootDir(root))

	trust, err := acquisitionSystemTrust(reader)
	require.NoError(t, err)
	require.Equal(t, []byte("trust"), trust)
	_, err = acquisitionSystemTrust(fileio.NewReader(fileio.WithReaderRootDir(t.TempDir())))
	require.Error(t, err)
}

func TestAcquisitionRunnerRetainsCheckpointAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interrupted bool
	}{
		{name: "When an acquisition failure commits it should retry from selection"},
		{name: "When a call times out it should retain the interrupted attempt", interrupted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testAcquisitionRestart(t, tc.interrupted)
		})
	}
}

func testAcquisitionRestart(t *testing.T, interrupted bool) {
	m, d, base := phaseProtocolFixture(t)
	d.AcquisitionContinuation = true
	base.Identity.Action, base.Identity.PlanDigest = phasePrepare, ""
	base.Observation, base.Identity.ObservationDigest = nil, ""
	base.SelectionInput = []byte(`{"intent":{},"evidence":{}}`)
	base.Identity.IntentDigest = policy.Hash([]byte(`{}`))
	base.Identity.SelectionInputDigest = policy.Hash(base.SelectionInput)
	checkpoint := base.Checkpoint
	base.Checkpoint = nil
	base.Identity.CheckpointFormat, base.Identity.CheckpointDigest, base.Identity.CheckpointRevision = "", "", 0
	base.Identity.AcquisitionSelection = true
	base.Identity.CallID = phaseCallID(1)

	root := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
	dir, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	approval := &phaseTestApproval{}
	store := phaseRecordStore{dir: dir, attemptID: base.Identity.AttemptID}
	run := func(req phaseRequest, result phaseResult, runErr error) (phaseResult, error) {
		t.Helper()
		validation, err := newPhaseValidationContext(m, d, req, nil)
		require.NoError(t, err)
		result.Identity = req.Identity
		job := &phaseTestJob{onWait: func() (executer.PhaseExecOutput, error) {
			data, err := json.Marshal(result)
			return executer.PhaseExecOutput{Result: data}, errors.Join(err, runErr)
		}}
		return executeRecordedPhase(t.Context(), store, approval, job, validation, 4)
	}
	selected, err := run(base, phaseResult{
		Kind: phaseCheckpointResult, Checkpoint: checkpoint, RequestedRepositories: []string{"payload", "sidecar"},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, checkpoint, selected.Checkpoint)

	base.Identity.AcquisitionSelection = false
	base.Identity.CallID = phaseCallID(2)
	base.Checkpoint, base.SelectionInput = checkpoint, nil
	base.Identity.CheckpointFormat, base.Identity.CheckpointDigest, base.Identity.CheckpointRevision = checkpoint.Format, checkpoint.Digest, checkpoint.Revision
	base.Identity.SourceIdentityDigest = policy.Hash([]byte("selected-sources"))
	base.Identity.GrantDigest = policy.Hash([]byte("effective-acquisition-grant"))
	var runErr error
	if interrupted {
		runErr = context.DeadlineExceeded
	}
	failed, err := run(base, phaseResult{Kind: phaseFailed, Evidence: json.RawMessage(`{"reason":"ArtifactUnavailable"}`)}, runErr)
	if interrupted {
		require.ErrorIs(t, err, runErr)
	} else {
		require.NoError(t, err)
		require.Equal(t, phaseFailed, failed.Kind)
	}
	require.NoError(t, dir.Close())

	dir, err = rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dir.Close()) })
	store.dir = dir
	retained, err := store.load()
	require.NoError(t, err)
	require.Equal(t, checkpoint, retained.Checkpoint)
	require.Equal(t, base.Identity.SourceIdentityDigest, retained.Acquisition.SourceIdentityDigest)
	require.Equal(t, base.Identity.GrantDigest, retained.Acquisition.GrantDigest)
	require.EqualValues(t, 2, retained.Dispatches)
	if !interrupted {
		require.False(t, canRetryAcquisition(retained, failed, retained.Acquisition.LastResultAt))
		require.True(t, canRetryAcquisition(retained, failed, retained.Acquisition.LastResultAt.Add(5*time.Second)))
	}

	base.Identity.CallID = phaseCallID(3)
	advanced := &phaseCheckpoint{Format: checkpoint.Format, Revision: 2, Bytes: []byte(`{"step":2}`)}
	advanced.Digest = policy.Hash(advanced.Bytes)
	got, err := run(base, phaseResult{Kind: phaseCheckpointResult, Checkpoint: advanced}, nil)
	if interrupted {
		require.ErrorIs(t, err, errPhasePending)
		require.ErrorIs(t, releasePhaseRecord(dir, base.Identity.AttemptID), ErrPinConflict)
		pending, err := store.load()
		require.NoError(t, err)
		require.Equal(t, retained.Pending, pending.Pending)
		require.EqualValues(t, 2, pending.Dispatches)
		return
	}
	require.NoError(t, err)
	require.Equal(t, advanced, got.Checkpoint)
	require.Nil(t, got.Prepared)
	completed, err := store.load()
	require.NoError(t, err)
	require.True(t, completed.Acquisition.Complete)
	require.EqualValues(t, 3, completed.Dispatches)
	require.Nil(t, completed.Pending)
}
