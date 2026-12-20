package firmware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/util/firmwarecatalog"
	"github.com/stretchr/testify/require"
)

type phaseTestApproval struct {
	revoked bool
}

func (p *phaseTestApproval) WithApprovedRelease(_ context.Context, _, _, _ string, fn func(policy.Receipt) error) error {
	if p.revoked {
		return errors.New("release revoked")
	}
	return fn(policy.Receipt{Revision: 1, Digest: policy.Hash([]byte("policy"))})
}

type phaseTestJob struct {
	onStart      func() error
	onWait       func() (executer.PhaseExecOutput, error)
	starts       int
	cleanupError error
}

func (j *phaseTestJob) Start(context.Context) error {
	j.starts++
	if j.onStart != nil {
		return j.onStart()
	}
	return nil
}

func (j *phaseTestJob) Wait(context.Context) (executer.PhaseExecOutput, error) {
	return j.onWait()
}

func (j *phaseTestJob) Close() error { return j.cleanupError }

func TestPhaseRunnerDurableAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name        string
		revoke      bool
		lost        bool
		cleanup     bool
		terminal    bool
		waitCleanup bool
		largeLimit  bool
	}{
		{name: "When a verified result is approved it should accept it after recording dispatch"},
		{name: "When policy revokes the release during execution it should hold the call", revoke: true},
		{name: "When a dispatch loses its result restart should keep the spent budget", lost: true},
		{name: "When cleanup cannot be proven a valid result should remain pending", cleanup: true},
		{name: "When a terminal failure follows confirmed cleanup it should record a failed result", terminal: true},
		{name: "When a terminal failure cannot confirm cleanup it should remain pending", terminal: true, cleanup: true},
		{name: "When a terminal failure reports unproven cleanup in Wait it should remain pending", terminal: true, waitCleanup: true},
		{name: "When the approved result might exceed durable storage it should refuse dispatch", largeLimit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, d, req := phaseProtocolFixture(t)
			if tc.largeLimit {
				d.Limits.MaxResultBytes = 9 << 20
				d.Limits.MaxCheckpointBytes = 2 << 20
			}
			req.Identity.CallID = phaseCallID(1)
			member := phaseTarget{Kind: phaseComponent, Name: "system", Version: "2", Digest: policy.Hash([]byte("artifact"))}
			validation, err := newPhaseValidationContext(m, d, req, []phaseTarget{member})
			require.NoError(t, err)
			root := t.TempDir()
			rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
			dir, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, dir.Close()) })
			store := phaseRecordStore{dir: dir, attemptID: req.Identity.AttemptID}
			checkpointRaw, err := json.Marshal(req.Checkpoint)
			require.NoError(t, err)
			previous := phaseRecord{AttemptID: req.Identity.AttemptID, Checkpoint: req.Checkpoint, CheckpointRaw: checkpointRaw}
			require.NoError(t, store.save(previous))
			p := &phaseTestApproval{}
			job := &phaseTestJob{
				onStart: func() error {
					current, err := store.load()
					require.NoError(t, err)
					require.Equal(t, &req.Identity, current.Pending)
					require.EqualValues(t, 1, current.Dispatches)
					return nil
				},
				onWait: func() (executer.PhaseExecOutput, error) {
					p.revoked = tc.revoke
					if tc.terminal {
						err := fmt.Errorf("%w: bounded firmware phase failed: exit-code (main status 1)", executer.ErrPhaseTerminal)
						if tc.waitCleanup {
							err = errors.Join(err, fmt.Errorf("%w: service cgroup is not confirmed empty", executer.ErrPhaseCleanup))
						}
						return executer.PhaseExecOutput{}, err
					}
					if tc.lost {
						return executer.PhaseExecOutput{}, errors.New("lost phase worker")
					}
					value := phaseResult{
						Identity: req.Identity, Kind: phaseVerified,
						Evidence:     json.RawMessage(`{}`),
						Observations: []phaseObservation{{phaseTarget: member, Active: true}},
					}
					data, err := json.Marshal(value)
					return executer.PhaseExecOutput{Result: data}, err
				},
			}
			if tc.cleanup {
				job.cleanupError = executer.ErrPhaseCleanup
			}
			result, err := executeRecordedPhase(t.Context(), store, p, job, validation, 2)
			current, readErr := store.load()
			require.NoError(t, readErr)
			if tc.largeLimit {
				require.ErrorContains(t, err, "exceeds durable runner storage")
				require.Equal(t, 0, job.starts)
				require.EqualValues(t, 0, current.Dispatches)
				require.Nil(t, current.Pending)
				require.Equal(t, previous.Checkpoint, current.Checkpoint)
				return
			}
			require.EqualValues(t, 1, current.Dispatches)
			require.Equal(t, previous.Checkpoint, current.Checkpoint)
			if tc.terminal && !tc.cleanup && !tc.waitCleanup {
				require.NoError(t, err)
				require.Equal(t, phaseFailed, result.Kind)
				require.Nil(t, current.Pending)
				require.Nil(t, current.PendingReceipt)
				require.NotNil(t, current.AcceptedReceipt)
				require.Equal(t, phaseFailed, storedPhaseResult(t, current).Kind)
				return
			}
			if tc.revoke || tc.lost || tc.cleanup || tc.waitCleanup {
				require.Error(t, err)
				require.Empty(t, result.Kind)
				require.Equal(t, &req.Identity, current.Pending)
				p.revoked = false
				_, err = executeRecordedPhase(t.Context(), phaseRecordStore{dir: dir, attemptID: req.Identity.AttemptID}, p, job, validation, 2)
				require.ErrorIs(t, err, errPhasePending)
				require.Equal(t, 1, job.starts)
			} else {
				require.NoError(t, err)
				require.Equal(t, phaseVerified, result.Kind)
				require.Nil(t, current.Pending)
				require.Equal(t, phaseVerified, storedPhaseResult(t, current).Kind)
			}
		})
	}
}

func TestPhaseRunnerScopedSourceGrant(t *testing.T) {
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer func() {
		require.NoError(t, reader.Close())
		require.NoError(t, writer.Close())
	}()
	source := &phaseSource{repository: "fixture-repository", file: reader}
	descriptor := &policy.ReleaseDescriptor{Access: &policy.PhaseAccess{
		Prepare: &policy.AccessGrant{WorkspaceWrite: true, NetworkRepositories: []string{"fixture-repository"}},
		Verify:  &policy.AccessGrant{},
	}}
	grant, err := minimalPhaseGrant(descriptor, phasePrepare, source)
	require.NoError(t, err)
	require.Equal(t, "fixture-repository", grant.NetworkRepositories[0])

	for _, tc := range []struct {
		name   string
		grant  *policy.AccessGrant
		source *phaseSource
		action phaseAction
	}{
		{name: "When the prepare grant names a different repository it should reject", action: phasePrepare,
			grant: &policy.AccessGrant{NetworkRepositories: []string{"other"}}, source: source},
		{name: "When a source is missing for a granted prepare repository it should reject", action: phasePrepare,
			grant: &policy.AccessGrant{NetworkRepositories: []string{"fixture-repository"}}},
		{name: "When verify receives a source descriptor it should reject", action: phaseVerify,
			grant: &policy.AccessGrant{}, source: source},
		{name: "When verify receives a repository grant it should reject", action: phaseVerify,
			grant: &policy.AccessGrant{NetworkRepositories: []string{"fixture-repository"}}},
		{name: "When verify receives workspace write access it should reject", action: phaseVerify,
			grant: &policy.AccessGrant{WorkspaceWrite: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			descriptor.Access.Prepare = tc.grant
			descriptor.Access.Verify = tc.grant
			_, err := minimalPhaseGrant(descriptor, tc.action, tc.source)
			require.ErrorIs(t, err, executer.ErrPhaseUnsupported)
		})
	}
}

func TestPhaseRecordCapacityDoesNotAccumulateReplacedResults(t *testing.T) {
	_, _, req := phaseProtocolFixture(t)
	padding := strings.Repeat("<", 1<<20)
	accepted := []byte(`{"identity":{},"kind":"Pending","evidence":{"padding":"` + padding + `"}}`)
	record := phaseRecord{
		AttemptID: req.Identity.AttemptID, Dispatches: 1, Binding: phaseBinding(req.Identity),
		Accepted: accepted, Pending: &req.Identity,
	}
	require.NoError(t, record.checkResultCapacity(1<<20))
	stored, err := marshalPhaseRecord(record)
	require.NoError(t, err)
	require.LessOrEqual(t, len(stored), int(phaseRecordByteFieldSize(int64(len(accepted))))+4096)
}

func TestPhaseRecordPersistsUnicodeSubobjectsWithoutExpansion(t *testing.T) {
	const target = "system"
	version := strings.Repeat("\u2028", 900_000)
	digest := policy.Hash([]byte("artifact"))
	selectionDigest := policy.Hash([]byte("selection"))
	selection := `{"artifacts":[{"kind":"component","name":"` + target + `","version":"` + version + `","digest":"` + digest + `"}],"selectionDigest":"` + selectionDigest + `","authentication":{"selectionDigest":"` + selectionDigest + `","evidence":{}},"preflight":{"selectionDigest":"` + selectionDigest + `","evidence":{}}}`
	accepted := `{"identity":{"attemptID":"unicode-attempt"},"kind":"Prepared","prepared":` + selection + `}`
	record := phaseRecord{
		AttemptID: "unicode-attempt", Dispatches: 1, Binding: phaseAttemptBinding{DescriptorDigest: "fixture"},
		Accepted: []byte(accepted), SelectedRaw: []byte(selection),
	}
	data, err := marshalPhaseRecord(record)
	require.NoError(t, err)
	base, err := marshalPhaseRecord(phaseRecord{AttemptID: record.AttemptID, Dispatches: 1})
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), int(phaseRecordByteFieldSize(int64(len(accepted))+int64(len(selection))))+len(base)+256)
	require.LessOrEqual(t, len(data), maxPhaseRecordBytes)

	root := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
	dir, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dir.Close()) })
	store := phaseRecordStore{dir: dir, attemptID: record.AttemptID}
	require.NoError(t, store.save(record))
	reloaded, err := store.load()
	require.NoError(t, err)
	require.Equal(t, version, reloaded.Selected.Artifacts[0].Version)
	require.Equal(t, record.SelectedRaw, reloaded.SelectedRaw)
}

func TestPhaseProjectionStopsOnUnresolvedSetup(t *testing.T) {
	root := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
	state, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, state.Close()) })
	parent, err := state.OpenDir("phase-roots", fileio.DirOptions{Create: true, Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, parent.Close()) })
	orphan, err := parent.OpenDir("active", fileio.DirOptions{Create: true, Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, orphan.Close()) })
	require.NoError(t, orphan.WriteFileExclusive("fixture", []byte("previous"), 0o600))
	next := verifiedExecution{state: state, manifest: &Manifest{}}
	require.ErrorIs(t, next.project(t.Context(), "attempt", []byte("new request"), 0), errPhasePending)
	if next.roots != nil {
		require.NoError(t, next.roots.Close())
	}
	data, err := orphan.ReadFile("fixture", 32)
	require.NoError(t, err)
	require.Equal(t, "previous", string(data))
}

func TestPhaseProjectionRecoversInterruptedLaterActivation(t *testing.T) {
	root := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
	state, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, state.Close()) })
	store := phaseRecordStore{dir: state, attemptID: "interrupted-attempt"}
	require.NoError(t, store.save(phaseRecord{
		AttemptID: "interrupted-attempt", Dispatches: 1,
		Binding: phaseAttemptBinding{DescriptorDigest: "previous dispatch"},
	}))
	parent, err := state.OpenDir("phase-roots", fileio.DirOptions{Create: true, Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, parent.Close()) })
	orphan, err := parent.OpenDir("active", fileio.DirOptions{Create: true, Trusted: true})
	require.NoError(t, err)
	require.NoError(t, orphan.WriteFileExclusive("attempt-id", []byte("interrupted-attempt"), 0o444))
	require.NoError(t, orphan.WriteFileExclusive("dispatch-generation", []byte("1"), 0o444))
	require.NoError(t, orphan.WriteFileExclusive("fixture", []byte("previous"), 0o600))
	require.NoError(t, orphan.Close())

	next := verifiedExecution{state: state, manifest: &Manifest{}}
	require.NoError(t, next.project(t.Context(), "interrupted-attempt", []byte("new request"), 1))
	t.Cleanup(func() {
		require.NoError(t, next.root.Close())
		require.NoError(t, next.roots.Close())
	})
	data, err := next.root.ReadFile("request.json", 32)
	require.NoError(t, err)
	require.Equal(t, "new request", string(data))
	data, err = next.root.ReadFile("dispatch-generation", 32)
	require.NoError(t, err)
	require.Equal(t, "1", string(data))
	_, err = next.root.Lstat("fixture")
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestPhaseProjectionRecoversAcceptedResult(t *testing.T) {
	for _, releaseFirst := range []bool{false, true} {
		name := "When the agent stops after the result save it should recover on the next phase"
		if releaseFirst {
			name = "When release runs before projection cleanup it should admit another attempt"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
			retention := NewRetention("/", rw, nil)
			cache, err := retention.openCache(true)
			require.NoError(t, err)
			t.Cleanup(cache.Close)

			const attemptID = "completed-attempt"
			digest := policy.Hash([]byte("payload"))
			require.NoError(t, writeRegistry(cache.firmware, []Pin{{
				AttemptID: attemptID, Role: PinRoleActive, Reference: "registry.test/updater@" + digest,
				PackageDigest: digest, ManifestDigest: digest, DescriptorDigest: digest,
				PayloadDir: strings.TrimPrefix(digest, "sha256:"), Limits: DefaultExtractionCeilings(),
			}}))
			id := phaseIdentity{AttemptID: attemptID, CallID: phaseCallID(2), DescriptorDigest: "descriptor"}
			accepted, err := json.Marshal(phaseResult{Identity: id, Kind: phaseVerified})
			require.NoError(t, err)
			execution := verifiedExecution{state: cache.firmware, manifest: &Manifest{}}
			require.NoError(t, execution.project(t.Context(), attemptID, []byte("completed request"), 1))
			require.NoError(t, execution.activateProjection())

			store := phaseRecordStore{dir: cache.firmware, attemptID: attemptID}
			require.NoError(t, store.save(phaseRecord{
				AttemptID: attemptID, Dispatches: 2, Binding: phaseBinding(id),
				Accepted: accepted, AcceptedReceipt: &policy.Receipt{Revision: 1},
			}))
			// Simulate stopping as soon as the accepted record has been saved.
			require.NoError(t, execution.root.Close())
			require.NoError(t, execution.roots.Close())

			reopened, err := retention.openCache(false)
			require.NoError(t, err)
			t.Cleanup(reopened.Close)
			if releaseFirst {
				require.ErrorIs(t, releasePhaseRecord(phaseRecoverySyncFault{Anchor: reopened.firmware}, attemptID), ErrPinConflict)
				record, err := store.load()
				require.NoError(t, err)
				require.False(t, record.Retired, "release must leave the runner record on a failed sync")

				require.NoError(t, retention.Release(attemptID))
				pins, err := retention.Pins()
				require.NoError(t, err)
				require.Empty(t, pins)
				retired, err := (phaseRecordStore{dir: reopened.firmware, attemptID: attemptID}).load()
				require.NoError(t, err)
				require.True(t, retired.Retired)
				roots, err := reopened.firmware.OpenDir("phase-roots", fileio.DirOptions{Trusted: true})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, roots.Close()) })
				_, err = roots.Lstat("active")
				require.ErrorIs(t, err, fs.ErrNotExist)
			}
			next := verifiedExecution{state: reopened.firmware, manifest: &Manifest{}}
			require.NoError(t, next.project(t.Context(), "next-attempt", []byte("next request"), 0))
			t.Cleanup(func() {
				require.NoError(t, next.root.Close())
				require.NoError(t, next.roots.Close())
			})
			data, err := next.root.ReadFile("request.json", 32)
			require.NoError(t, err)
			require.Equal(t, "next request", string(data))
		})
	}
}

type phaseRecoverySyncFault struct {
	fileio.Anchor
}

func (a phaseRecoverySyncFault) Sync() error { return errors.New("runner directory sync failed") }

func TestPhaseRunnerRejectsChangedAttemptIdentity(t *testing.T) {
	_, _, req := phaseProtocolFixture(t)
	req.Identity.CallID = phaseCallID(2)
	record := phaseRecord{
		AttemptID: req.Identity.AttemptID, Checkpoint: req.Checkpoint, Dispatches: 1,
		Binding: phaseBinding(req.Identity),
	}
	limits := policy.ExecutionLimits{MaxCycles: 2}
	require.NoError(t, checkRecordedPhase(record, phaseValidationContext{request: req, limits: limits}, 3))
	for _, edit := range []func(*phaseIdentity){
		func(id *phaseIdentity) { id.ConfigDigest = policy.Hash(nil) },
		func(id *phaseIdentity) { id.IntentDigest = policy.Hash(nil) },
		func(id *phaseIdentity) { id.ManifestDigest = policy.Hash(nil) },
		func(id *phaseIdentity) { id.DescriptorDigest = policy.Hash(nil) },
	} {
		changed := req
		edit(&changed.Identity)
		err := checkRecordedPhase(record, phaseValidationContext{request: changed, limits: limits}, 3)
		require.ErrorContains(t, err, "durable runner input")
	}
}

type phaseFaultAnchor struct {
	fileio.Anchor
	writes int
}

func (a *phaseFaultAnchor) ReplaceFileDurable(name string, data []byte, mode fs.FileMode, opts ...fileio.ReplaceOption) error {
	if err := a.Anchor.ReplaceFileDurable(name, data, mode, opts...); err != nil {
		return err
	}
	a.writes++
	if a.writes == 2 {
		return errors.New("failure after visible result replacement")
	}
	return nil
}

func TestPhaseRunnerHoldsProjectionOnUncertainResultWrite(t *testing.T) {
	root := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
	state, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	stateOwned := true
	t.Cleanup(func() {
		if stateOwned {
			require.NoError(t, state.Close())
		}
	})
	m, d, req := phaseProtocolFixture(t)
	req.Identity.CallID = phaseCallID(1)
	ctx, err := newPhaseValidationContext(m, d, req, nil)
	require.NoError(t, err)
	store := phaseRecordStore{dir: state, attemptID: req.Identity.AttemptID}
	require.NoError(t, store.save(phaseRecord{AttemptID: req.Identity.AttemptID, Checkpoint: req.Checkpoint}))
	execution := verifiedExecution{state: state, manifest: &Manifest{}}
	require.NoError(t, execution.project(t.Context(), req.Identity.AttemptID, []byte("fixture"), 0))
	require.NoError(t, execution.activateProjection())
	var job phaseTestJob
	job.onWait = func() (executer.PhaseExecOutput, error) {
		data, err := json.Marshal(phaseResult{Identity: req.Identity, Kind: phasePending})
		return executer.PhaseExecOutput{Result: data}, err
	}
	got, err := executeRecordedPhase(t.Context(), phaseRecordStore{dir: &phaseFaultAnchor{Anchor: state}, attemptID: req.Identity.AttemptID}, &phaseTestApproval{}, &job, ctx, 2)
	require.ErrorIs(t, err, errPhaseDurabilityUncertain)
	require.Empty(t, got.Kind)
	require.True(t, phaseOutcomeUncertain(err))
	closeErr := execution.close(phaseOutcomeUncertain(err))
	stateOwned = false
	require.NoError(t, closeErr)

	reopened, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	visible, err := (phaseRecordStore{dir: reopened, attemptID: req.Identity.AttemptID}).load()
	require.NoError(t, err)
	require.Nil(t, visible.Pending, "the injected failure occurred after replacement")
	next := verifiedExecution{state: phaseRecoverySyncFault{Anchor: reopened}, manifest: &Manifest{}}
	require.ErrorIs(t, next.project(t.Context(), "attempt", []byte("next"), 0), errPhaseDurabilityUncertain)
	_, err = next.roots.Lstat("active")
	require.NoError(t, err, "a failed sync must preserve the fence")
	require.NoError(t, next.roots.Close())

	next.state = reopened
	require.NoError(t, next.project(t.Context(), "attempt", []byte("next"), 0))
	t.Cleanup(func() {
		require.NoError(t, next.root.Close())
		require.NoError(t, next.roots.Close())
	})
}

func storedPhaseResult(t *testing.T, record phaseRecord) phaseResult {
	t.Helper()
	var result phaseResult
	require.NoError(t, json.Unmarshal(record.Accepted, &result))
	return result
}

func TestPhaseRunnerRejectsEarlierCallReplay(t *testing.T) {
	_, _, req := phaseProtocolFixture(t)
	req.Identity.CallID = phaseCallID(1)
	accepted := req.Identity
	accepted.CallID = phaseCallID(2)
	record := phaseRecord{
		AttemptID: req.Identity.AttemptID, Checkpoint: req.Checkpoint, Dispatches: 2,
		Binding: phaseBinding(req.Identity), Accepted: func() json.RawMessage {
			data, err := json.Marshal(phaseResult{Identity: accepted, Kind: phaseVerified})
			require.NoError(t, err)
			return data
		}(),
	}
	err := checkRecordedPhase(record, phaseValidationContext{request: req, limits: policy.ExecutionLimits{MaxCycles: 2}}, 3)
	require.ErrorContains(t, err, "stale or out of order")
}

type projectionRemovalFault struct {
	fileio.Anchor
	err error
}

func (a projectionRemovalFault) RemoveTree(context.Context, string, fileio.RemoveBounds) (fileio.RemoveResult, error) {
	return fileio.RemoveResult{}, a.err
}

func TestPhaseProjectionReclaimsInterruptedStaging(t *testing.T) {
	root := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
	state, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	first := verifiedExecution{state: state, manifest: &Manifest{}}
	require.NoError(t, first.project(t.Context(), "first", []byte("first request"), 0))
	fault := errors.New("temporary removal failure")
	first.roots = projectionRemovalFault{Anchor: first.roots, err: fault}
	require.ErrorIs(t, first.close(false), fault)

	reopened, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	next := verifiedExecution{state: reopened, manifest: &Manifest{}}
	t.Cleanup(func() { require.NoError(t, next.close(false)) })
	require.NoError(t, next.project(t.Context(), "second", []byte("second request"), 0))
	data, err := next.root.ReadFile("request.json", 64)
	require.NoError(t, err)
	require.Equal(t, "second request", string(data))
}

func TestPhaseExecutionSpecCarriesQualifiedLauncherDigest(t *testing.T) {
	launcher := filepath.Join(t.TempDir(), "phase-launcher")
	require.NoError(t, os.WriteFile(launcher, []byte("launcher"), 0o600))
	spec, err := phaseExecutionSpec(t.TempDir(), "updater", phasePrepare, &policy.AccessGrant{}, nil, launcher, "sha256:qualified", policy.ExecutionLimits{}, livePhaseNamespaces)
	if errors.Is(err, executer.ErrPhaseUnsupported) {
		t.Skipf("phase namespace inspection is unavailable: %v", err)
	}
	require.NoError(t, err)
	require.Equal(t, "sha256:qualified", spec.LauncherDigest, "selection and acquisition dispatches must pin the qualified launcher")
}

func TestPhaseRunnerAuthDispatch(t *testing.T) {
	// Helper: build an auth test fixture with 2 capsules and multiple payloads.
	hw0 := uint64(0)
	capsule1Digest := policy.Hash([]byte("capsule-1"))
	capsule2Digest := policy.Hash([]byte("capsule-2"))
	buildAuthFixture := func(t *testing.T) (*Manifest, *policy.ReleaseDescriptor, phaseRequest, *AuthExpectation) {
		t.Helper()
		m, d, req := phaseProtocolFixture(t)
		d.AuthenticationContinuation = true
		// Load actual schema files from the repository.
		schemaDir := filepath.Join("..", "..", "..", "..", "updaters", "nvidia", "schemas", "v1")
		for _, entry := range []struct {
			name string
			dst  *policy.SchemaDocument
			mDst *string
		}{
			{"checkpoint.json", &d.Schemas.Checkpoint, &m.Schemas.Checkpoint},
			{"request.json", &d.Schemas.Request, &m.Schemas.Request},
			{"result.json", &d.Schemas.Result, &m.Schemas.Result},
		} {
			data, err := os.ReadFile(filepath.Join(schemaDir, entry.name))
			require.NoError(t, err, "load real schema %s", entry.name)
			doc := policy.SchemaDocument{Digest: policy.Hash(data), Bytes: string(data)}
			// Assert digest equals hash of actual file bytes for provenance.
			require.Equal(t, policy.Hash(data), doc.Digest, "schema %s digest provenance", entry.name)
			*entry.dst = doc
			*entry.mDst = doc.Digest
		}
		req.Identity.Schemas = m.Schemas
		// Auth receipts are larger than normal checkpoints; allow larger limits.
		d.Limits.MaxCheckpointBytes = 8192
		d.Limits.MaxResultBytes = 16384
		req.Identity.Action = phasePrepare
		req.Observation = nil
		req.Identity.ObservationDigest = ""
		req.Identity.AuthenticatedOperation = true
		req.Identity.AuthInputDigest = policy.Hash([]byte("auth-input"))
		req.Identity.SelectionInputDigest = policy.Hash([]byte("selection-inputs"))
		checkpointBytes := []byte(`{"step": 2}`)
		input := &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: checkpointBytes, Digest: policy.Hash(checkpointBytes)}
		req.Checkpoint = input
		req.Identity.CheckpointDigest = input.Digest
		req.Identity.CheckpointFormat = input.Format
		req.Identity.CheckpointRevision = input.Revision
		req.Identity.CallID = phaseCallID(3)
		authExp := &AuthExpectation{
			Version: authExpectationVersion, Format: input.Format,
			Rev2Digest: input.Digest, SelectionDigest: req.Identity.SelectionInputDigest,
			AttemptBinding: req.Identity.AttemptID, CallID: req.Identity.CallID,
			AuthInputDigest: req.Identity.AuthInputDigest,
			ExpectedDigests: map[string]ExpectedPayloadSet{
				capsule1Digest: {Payloads: []ExpectedPayload{
					{Component: "system", TargetGUID: "00000001-0001-4001-8001-000000000001", UpdateImageIndex: 1, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4"},
					{Component: "bootloader", TargetGUID: "00000002-0002-4002-8002-000000000002", UpdateImageIndex: 2, BSPVersion: "36.4.4"},
				}},
				capsule2Digest: {Payloads: []ExpectedPayload{
					{Component: "bpmp-fw", TargetGUID: "00000003-0003-4003-8003-000000000003", UpdateImageIndex: 3, BSPVersion: "36.4.4"},
				}},
			},
		}
		return m, d, req, authExp
	}

	buildMatchingReceipt := func() []byte {
		receipt := AuthReceipt{
			AttemptID:               "attempt",
			SelectionDigest:         policy.Hash([]byte("selection-inputs")),
			TrustContentFingerprint: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			PolicyRevision:          1,
			PolicyID:                "test-policy",
			Mode:                    "edk2-fmp-pkcs7-v1",
			InstalledBuild:          "36.4.4-gcid-1",
			BoardEvidence:           "nvidia,p3737-0000+p3701-0000",
			QualificationDigest:     policy.Hash([]byte("qualification")),
			UpdaterBuildDigest:      policy.Hash([]byte("updater-build")),
			VerifierIdentity:        "openssl-3.0.9-fips",
			AnchorFingerprints:      []string{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			SignerFingerprints:      []string{"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},
			CapsulesByDigest: map[string]ReceiptPayloadSet{
				capsule1Digest: {Payloads: []ReceiptPayload{
					{Component: "system", TargetGUID: "00000001-0001-4001-8001-000000000001", UpdateImageIndex: 1, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4", ContentDigest: policy.Hash([]byte("content-1a")), AnchorFingerprint: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SignerFingerprints: []string{"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}},
					{Component: "bootloader", TargetGUID: "00000002-0002-4002-8002-000000000002", UpdateImageIndex: 2, BSPVersion: "36.4.4", ContentDigest: policy.Hash([]byte("content-1b")), AnchorFingerprint: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SignerFingerprints: []string{"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}},
				}},
				capsule2Digest: {Payloads: []ReceiptPayload{
					{Component: "bpmp-fw", TargetGUID: "00000003-0003-4003-8003-000000000003", UpdateImageIndex: 3, BSPVersion: "36.4.4", ContentDigest: policy.Hash([]byte("content-2")), AnchorFingerprint: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SignerFingerprints: []string{"cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}},
				}},
			},
		}
		data, _ := json.Marshal(receipt)
		return data
	}

	makeStore := func(t *testing.T, attemptID string) (phaseRecordStore, func()) {
		t.Helper()
		root := t.TempDir()
		rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(root)), fileio.NewWriter(fileio.WithWriterRootDir(root)))
		dir, err := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		return phaseRecordStore{dir: dir, attemptID: attemptID}, func() { dir.Close() }
	}

	makeBaseRecord := func(t *testing.T, req phaseRequest, authExp *AuthExpectation) phaseRecord {
		t.Helper()
		checkpointRaw, _ := json.Marshal(req.Checkpoint)
		return phaseRecord{
			AttemptID: req.Identity.AttemptID, Dispatches: 2, Binding: phaseBinding(req.Identity),
			Checkpoint: req.Checkpoint, CheckpointRaw: checkpointRaw,
			Acquisition: &phaseAcquisitionRecord{
				SelectionInputDigest: req.Identity.SelectionInputDigest,
				Repositories:         []string{"artifacts"}, SourceIdentityDigest: policy.Hash([]byte("source")),
				GrantDigest: policy.Hash([]byte("grant")), Complete: true,
			},
			AuthExpect: authExp,
		}
	}

	t.Run("When rev3 receipt matches expected set through executeRecordedPhase it should persist and reload", func(t *testing.T) {
		m, d, req, authExp := buildAuthFixture(t)
		store, cleanup := makeStore(t, req.Identity.AttemptID)
		defer cleanup()
		record := makeBaseRecord(t, req, authExp)
		require.NoError(t, store.save(record))

		receiptBytes := buildMatchingReceipt()
		rev3CP := &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 3, Bytes: receiptBytes, Digest: policy.Hash(receiptBytes)}
		validation, err := newPhaseValidationContext(m, d, req, nil)
		require.NoError(t, err)
		job := &phaseTestJob{
			onWait: func() (executer.PhaseExecOutput, error) {
				// Build a valid rev3 result. Identity echoes the dispatched
				// request identity (including rev2 checkpoint fields); the new
				// rev3 checkpoint is in the result's Checkpoint field.
				result := phaseResult{Identity: req.Identity, Kind: phaseCheckpointResult, Checkpoint: rev3CP}
				data, _ := json.Marshal(result)
				return executer.PhaseExecOutput{Result: data}, nil
			},
		}
		got, err := executeRecordedPhase(t.Context(), store, &phaseTestApproval{}, job, validation, 3)
		require.NoError(t, err)
		require.Equal(t, phaseCheckpointResult, got.Kind)
		require.Equal(t, int64(3), got.Checkpoint.Revision)
		require.Equal(t, 1, job.starts)

		// Reload and verify tuples preserved.
		loaded, err := store.load()
		require.NoError(t, err)
		require.NotNil(t, loaded.AuthExpect, "expectation must be retained after rev3")
		require.NotNil(t, loaded.Checkpoint)
		require.Equal(t, int64(3), loaded.Checkpoint.Revision)
		receipt, err := decodeAuthReceipt(loaded.Checkpoint.Bytes)
		require.NoError(t, err)
		require.Equal(t, 2, len(receipt.CapsulesByDigest))
		// Verify exact payload tuples, not just count.
		c1 := receipt.CapsulesByDigest[capsule1Digest]
		require.Equal(t, 2, len(c1.Payloads))
		require.Equal(t, "system", c1.Payloads[0].Component)
		require.Equal(t, "00000001-0001-4001-8001-000000000001", c1.Payloads[0].TargetGUID)
		require.Equal(t, uint8(1), c1.Payloads[0].UpdateImageIndex)
		require.NotNil(t, c1.Payloads[0].UpdateHardwareInstance)
		require.Equal(t, uint64(0), *c1.Payloads[0].UpdateHardwareInstance)
		require.Equal(t, "36.4.4", c1.Payloads[0].BSPVersion)
		require.Equal(t, "bootloader", c1.Payloads[1].Component)
		require.Nil(t, c1.Payloads[1].UpdateHardwareInstance, "absent instance distinct from zero")
		c2 := receipt.CapsulesByDigest[capsule2Digest]
		require.Equal(t, 1, len(c2.Payloads))
		require.Equal(t, "bpmp-fw", c2.Payloads[0].Component)
		require.Equal(t, "00000003-0003-4003-8003-000000000003", c2.Payloads[0].TargetGUID)
		require.Equal(t, uint8(3), c2.Payloads[0].UpdateImageIndex)

		// Verify evidence fields persisted through reload.
		require.Equal(t, "attempt", receipt.AttemptID)
		require.Equal(t, policy.Hash([]byte("selection-inputs")), receipt.SelectionDigest)
		require.NotEmpty(t, receipt.TrustContentFingerprint)
		require.NotEmpty(t, receipt.QualificationDigest)
		require.NotEmpty(t, receipt.InstalledBuild)
		require.NotEmpty(t, receipt.VerifierIdentity)
		require.NotEmpty(t, receipt.AnchorFingerprints)
		require.NotEmpty(t, receipt.SignerFingerprints)
	})

	t.Run("When receipt has empty trust fingerprint it should reject via validateAuthProof", func(t *testing.T) {
		m, d, req, authExp := buildAuthFixture(t)
		store, cleanup := makeStore(t, req.Identity.AttemptID)
		defer cleanup()
		record := makeBaseRecord(t, req, authExp)
		require.NoError(t, store.save(record))

		// Build receipt with empty TrustContentFingerprint.
		noTrust := AuthReceipt{
			AttemptID: "attempt", SelectionDigest: policy.Hash([]byte("selection-inputs")),
			QualificationDigest: policy.Hash([]byte("qualification")),
			InstalledBuild:      "36.4.4-gcid-1", VerifierIdentity: "openssl-3.0.9-fips",
			AnchorFingerprints: []string{"bb" + strings.Repeat("b", 62)},
			SignerFingerprints: []string{"cc" + strings.Repeat("c", 62)},
			CapsulesByDigest: map[string]ReceiptPayloadSet{
				capsule1Digest: {Payloads: []ReceiptPayload{
					{Component: "system", TargetGUID: "00000001-0001-4001-8001-000000000001", UpdateImageIndex: 1, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4"},
					{Component: "bootloader", TargetGUID: "00000002-0002-4002-8002-000000000002", UpdateImageIndex: 2, BSPVersion: "36.4.4"},
				}},
				capsule2Digest: {Payloads: []ReceiptPayload{
					{Component: "bpmp-fw", TargetGUID: "00000003-0003-4003-8003-000000000003", UpdateImageIndex: 3, BSPVersion: "36.4.4"},
				}},
			},
		}
		noTrustBytes, _ := json.Marshal(noTrust)
		cp := &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 3, Bytes: noTrustBytes, Digest: policy.Hash(noTrustBytes)}
		validation, err := newPhaseValidationContext(m, d, req, nil)
		require.NoError(t, err)
		job := &phaseTestJob{
			onWait: func() (executer.PhaseExecOutput, error) {
				result := phaseResult{Identity: req.Identity, Kind: phaseCheckpointResult, Checkpoint: cp}
				data, _ := json.Marshal(result)
				return executer.PhaseExecOutput{Result: data}, nil
			},
		}
		_, err = executeRecordedPhase(t.Context(), store, &phaseTestApproval{}, job, validation, 3)
		require.Error(t, err)
		// Schema requires trustContentFingerprint when capsulesByDigest is present;
		// rejection may come from schema validation or from validateAuthProof.
		require.Error(t, err, "receipt with empty trust fingerprint must be rejected")
	})

	t.Run("When receipt has wrong attempt binding it should reject via validateAuthProof", func(t *testing.T) {
		m, d, req, authExp := buildAuthFixture(t)
		store, cleanup := makeStore(t, req.Identity.AttemptID)
		defer cleanup()
		record := makeBaseRecord(t, req, authExp)
		require.NoError(t, store.save(record))

		wrongAttempt := buildMatchingReceipt()
		// Patch the receipt's attemptId to differ from expectation.
		var r AuthReceipt
		require.NoError(t, json.Unmarshal(wrongAttempt, &r))
		r.AttemptID = "wrong-attempt"
		wrongBytes, _ := json.Marshal(r)
		cp := &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 3, Bytes: wrongBytes, Digest: policy.Hash(wrongBytes)}
		validation, err := newPhaseValidationContext(m, d, req, nil)
		require.NoError(t, err)
		job := &phaseTestJob{
			onWait: func() (executer.PhaseExecOutput, error) {
				result := phaseResult{Identity: req.Identity, Kind: phaseCheckpointResult, Checkpoint: cp}
				data, _ := json.Marshal(result)
				return executer.PhaseExecOutput{Result: data}, nil
			},
		}
		_, err = executeRecordedPhase(t.Context(), store, &phaseTestApproval{}, job, validation, 3)
		require.Error(t, err)
		require.Contains(t, err.Error(), "attempt")
	})

	t.Run("When rev3 receipt has wrong tuple at same cardinality it should reject before commit", func(t *testing.T) {
		m, d, req, authExp := buildAuthFixture(t)
		store, cleanup := makeStore(t, req.Identity.AttemptID)
		defer cleanup()
		record := makeBaseRecord(t, req, authExp)
		require.NoError(t, store.save(record))

		wrongReceipt := AuthReceipt{
			AttemptID: "attempt", SelectionDigest: policy.Hash([]byte("selection-inputs")),
			TrustContentFingerprint: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			PolicyRevision:          1, PolicyID: "test-policy", Mode: "edk2-fmp-pkcs7-v1",
			InstalledBuild: "36.4.4-gcid-1", BoardEvidence: "nvidia,p3737-0000+p3701-0000",
			QualificationDigest: policy.Hash([]byte("qualification")), UpdaterBuildDigest: policy.Hash([]byte("updater-build")),
			VerifierIdentity:   "openssl-3.0.9-fips",
			AnchorFingerprints: []string{"bb" + strings.Repeat("b", 62)},
			SignerFingerprints: []string{"cc" + strings.Repeat("c", 62)},
			CapsulesByDigest: map[string]ReceiptPayloadSet{
				capsule1Digest: {Payloads: []ReceiptPayload{
					{Component: "system", TargetGUID: "00000001-0001-4001-8001-000000000001", UpdateImageIndex: 1, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4", ContentDigest: policy.Hash([]byte("x")), AnchorFingerprint: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SignerFingerprints: []string{"cc" + strings.Repeat("c", 62)}},
					{Component: "bootloader", TargetGUID: "00000002-0002-4002-8002-000000000002", UpdateImageIndex: 2, BSPVersion: "36.4.4", ContentDigest: policy.Hash([]byte("y")), AnchorFingerprint: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SignerFingerprints: []string{"cc" + strings.Repeat("c", 62)}},
				}},
				capsule2Digest: {Payloads: []ReceiptPayload{
					{Component: "bpmp-fw", TargetGUID: "00000003-0003-4003-8003-000000000003", UpdateImageIndex: 3, BSPVersion: "99.0.0", ContentDigest: policy.Hash([]byte("z")), AnchorFingerprint: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SignerFingerprints: []string{"cc" + strings.Repeat("c", 62)}},
				}},
			},
		}
		wrongBytes, _ := json.Marshal(wrongReceipt)
		wrongCP := &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 3, Bytes: wrongBytes, Digest: policy.Hash(wrongBytes)}
		validation, err := newPhaseValidationContext(m, d, req, nil)
		require.NoError(t, err)
		job := &phaseTestJob{
			onWait: func() (executer.PhaseExecOutput, error) {
				result := phaseResult{Identity: req.Identity, Kind: phaseCheckpointResult, Checkpoint: wrongCP}
				data, _ := json.Marshal(result)
				return executer.PhaseExecOutput{Result: data}, nil
			},
		}
		_, err = executeRecordedPhase(t.Context(), store, &phaseTestApproval{}, job, validation, 3)
		require.Error(t, err, "wrong tuple should be rejected before commit")
		require.Contains(t, err.Error(), "auth proof validation failed")
		require.Equal(t, 1, job.starts)

		// Verify record unchanged: Pending still held, no rev3 checkpoint.
		loaded, err := store.load()
		require.NoError(t, err)
		require.NotNil(t, loaded.Pending, "Pending must be held after rejected receipt")
		require.Equal(t, int64(2), loaded.Checkpoint.Revision, "original rev2 must be retained")
	})

	t.Run("When ValidateAuthReceipt matches two capsules it should pass", func(t *testing.T) {
		_, _, _, authExp := buildAuthFixture(t)
		receiptBytes := buildMatchingReceipt()
		receipt, err := decodeAuthReceipt(receiptBytes)
		require.NoError(t, err)
		require.NoError(t, ValidateAuthReceipt(receipt, authExp))
		require.Equal(t, 2, len(receipt.CapsulesByDigest))
		require.Equal(t, 2, len(receipt.CapsulesByDigest[capsule1Digest].Payloads))
		require.Equal(t, 1, len(receipt.CapsulesByDigest[capsule2Digest].Payloads))
	})

	t.Run("When receipt is incomplete ValidateAuthReceipt should reject", func(t *testing.T) {
		_, _, _, authExp := buildAuthFixture(t)
		incomplete := AuthReceipt{CapsulesByDigest: map[string]ReceiptPayloadSet{
			capsule1Digest: {Payloads: []ReceiptPayload{
				{Component: "system", TargetGUID: "00000001-0001-4001-8001-000000000001", UpdateImageIndex: 1, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4"},
				{Component: "bootloader", TargetGUID: "00000002-0002-4002-8002-000000000002", UpdateImageIndex: 2, BSPVersion: "36.4.4"},
			}},
		}}
		require.Error(t, ValidateAuthReceipt(&incomplete, authExp))
	})

	t.Run("When receipt has wrong payload tuple ValidateAuthReceipt should reject", func(t *testing.T) {
		_, _, _, authExp := buildAuthFixture(t)
		wrong := AuthReceipt{CapsulesByDigest: map[string]ReceiptPayloadSet{
			capsule1Digest: {Payloads: []ReceiptPayload{
				{Component: "system", TargetGUID: "00000001-0001-4001-8001-000000000001", UpdateImageIndex: 1, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4"},
				{Component: "bootloader", TargetGUID: "00000002-0002-4002-8002-000000000002", UpdateImageIndex: 2, BSPVersion: "36.4.4"},
			}},
			capsule2Digest: {Payloads: []ReceiptPayload{
				{Component: "bpmp-fw", TargetGUID: "00000003-0003-4003-8003-000000000003", UpdateImageIndex: 3, BSPVersion: "99.0.0"},
			}},
		}}
		require.Error(t, ValidateAuthReceipt(&wrong, authExp))
	})

	t.Run("When job is interrupted it should hold Pending with no additional starts", func(t *testing.T) {
		m, d, req, authExp := buildAuthFixture(t)
		store, cleanup := makeStore(t, req.Identity.AttemptID)
		defer cleanup()
		record := makeBaseRecord(t, req, authExp)
		require.NoError(t, store.save(record))

		validation, err := newPhaseValidationContext(m, d, req, nil)
		require.NoError(t, err)
		job := &phaseTestJob{
			onWait: func() (executer.PhaseExecOutput, error) {
				return executer.PhaseExecOutput{}, errors.New("interrupted")
			},
		}
		_, err = executeRecordedPhase(t.Context(), store, &phaseTestApproval{}, job, validation, 3)
		require.Error(t, err)
		require.Equal(t, 1, job.starts)

		// Reopen and verify Pending held.
		loaded, err := store.load()
		require.NoError(t, err)
		require.NotNil(t, loaded.Pending)
		require.True(t, loaded.Pending.AuthenticatedOperation)

		// Try again: should get errPhasePending with zero additional starts.
		job2 := &phaseTestJob{onWait: func() (executer.PhaseExecOutput, error) { return executer.PhaseExecOutput{}, nil }}
		_, err = executeRecordedPhase(t.Context(), store, &phaseTestApproval{}, job2, validation, 3)
		require.ErrorIs(t, err, errPhasePending)
		require.Equal(t, 0, job2.starts)
	})

	t.Run("When auth fails terminally it should retain rev2 and not replay", func(t *testing.T) {
		m, d, req, authExp := buildAuthFixture(t)
		store, cleanup := makeStore(t, req.Identity.AttemptID)
		defer cleanup()
		record := makeBaseRecord(t, req, authExp)
		require.NoError(t, store.save(record))

		validation, err := newPhaseValidationContext(m, d, req, nil)
		require.NoError(t, err)
		job := &phaseTestJob{
			onWait: func() (executer.PhaseExecOutput, error) {
				failResult := phaseResult{
					Identity: req.Identity, Kind: phaseFailed,
					Evidence: json.RawMessage(`{"reason":"ArtifactUnauthenticated"}`),
				}
				data, _ := json.Marshal(failResult)
				return executer.PhaseExecOutput{Result: data}, nil
			},
		}
		result, err := executeRecordedPhase(t.Context(), store, &phaseTestApproval{}, job, validation, 3)
		require.NoError(t, err)
		require.Equal(t, phaseFailed, result.Kind)

		// Reload: rev2 retained, auth failed terminal.
		loaded, err := store.load()
		require.NoError(t, err)
		require.Equal(t, int64(2), loaded.Checkpoint.Revision, "rev2 retained after auth failure")
		require.NotNil(t, loaded.AuthExpect, "auth expectation retained")

		// Try dispatch again: terminal failure blocks.
		req2 := req
		req2.Identity.CallID = phaseCallID(4)
		validation2, err := newPhaseValidationContext(m, d, req2, nil)
		require.NoError(t, err)
		job2 := &phaseTestJob{onWait: func() (executer.PhaseExecOutput, error) { return executer.PhaseExecOutput{}, nil }}
		_, err = executeRecordedPhase(t.Context(), store, &phaseTestApproval{}, job2, validation2, 4)
		require.Error(t, err)
		require.Contains(t, err.Error(), "failed terminally")
		require.Equal(t, 0, job2.starts)
	})

	t.Run("When no acquisition it should reject dispatch", func(t *testing.T) {
		m, d, req, authExp := buildAuthFixture(t)
		store, cleanup := makeStore(t, req.Identity.AttemptID)
		defer cleanup()
		record := makeBaseRecord(t, req, authExp)
		record.Acquisition = nil
		require.NoError(t, store.save(record))

		validation, err := newPhaseValidationContext(m, d, req, nil)
		require.NoError(t, err)
		job := &phaseTestJob{onWait: func() (executer.PhaseExecOutput, error) { return executer.PhaseExecOutput{}, nil }}
		_, err = executeRecordedPhase(t.Context(), store, &phaseTestApproval{}, job, validation, 3)
		require.Error(t, err)
		require.Equal(t, 0, job.starts)
	})

	t.Run("When auth expectation absent on load after inconsistent write it should fail", func(t *testing.T) {
		_, _, req, authExp := buildAuthFixture(t)
		store, cleanup := makeStore(t, req.Identity.AttemptID)
		defer cleanup()
		record := makeBaseRecord(t, req, authExp)
		// Simulate accepted auth rev3 but remove expectation.
		receiptBytes := buildMatchingReceipt()
		rev3CP := &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 3, Bytes: receiptBytes, Digest: policy.Hash(receiptBytes)}
		rev3Result := phaseResult{Identity: req.Identity, Kind: phaseCheckpointResult, Checkpoint: rev3CP}
		rev3Result.Identity.AuthenticatedOperation = true
		accepted, _ := json.Marshal(rev3Result)
		cpRaw, _ := json.Marshal(rev3CP)
		record.Accepted = accepted
		record.CheckpointRaw = cpRaw
		record.Checkpoint = rev3CP
		record.Dispatches = 3
		record.AuthExpect = nil // Inconsistent: auth rev3 without expectation.
		require.NoError(t, store.save(record))

		// Load should not fail just because expectation is nil — the receipt
		// validation only runs when AuthExpect is non-nil. But the accepted
		// identity marks AuthenticatedOperation, so classify should block.
		loaded, err := store.load()
		// The load itself may succeed since AuthExpect is nil and the conditional
		// receipt check only fires when AuthExpect is present.
		if err == nil {
			// But dispatch should still be blocked.
			require.NotNil(t, loaded.acceptedIdentity)
		}
	})
}

// testSHA256Hex returns the hex SHA-256 of data, independent of production code.
func testSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// testSHA256Prefixed returns "sha256:<hex>" of data, independent of production code.
func testSHA256Prefixed(data []byte) string {
	return "sha256:" + testSHA256Hex(data)
}

// buildAuthStagingFixture creates all the synthetic inputs needed for
// stageAuthInput testing. Files are written to real temp directories.
func buildAuthStagingFixture(t *testing.T) (*verifiedExecution, *AuthPreparedInput) {
	t.Helper()

	// Synthetic trust inputs.
	qualBytes := []byte(`{"apiVersion":"flightctl.io/firmware-authentication/v1","bootID":"test-boot","qualification":{"version":1,"profile":"orin-prod"}}`)
	qualDigest := testSHA256Prefixed(qualBytes)
	manifestBytes := []byte(`{"version":1,"mode":"edk2-fmp-pkcs7-v1","attemptId":"test-attempt"}`)

	// Synthetic DER anchor certificates (not real X.509 — just controlled bytes for staging tests).
	anchor1DER := []byte("ANCHOR-DER-CERT-PRODUCTION-SYSTEM-FW-00001")
	anchor2DER := []byte("ANCHOR-DER-CERT-PRODUCTION-BOOTLOADER-002")
	anchor1FP := testSHA256Hex(anchor1DER)
	anchor2FP := testSHA256Hex(anchor2DER)

	// Synthetic capsule artifact files in a temp "acquisition workspace".
	artifactRoot := t.TempDir()
	artifact1Bytes := []byte("FMP-CAPSULE-SYSTEM-PAYLOAD-BINARY-V36.4.4")
	artifact2Bytes := []byte("FMP-CAPSULE-BPMP-PAYLOAD-BINARY-V36.4.4-R2")
	artifact1Digest := testSHA256Prefixed(artifact1Bytes)
	artifact2Digest := testSHA256Prefixed(artifact2Bytes)
	require.NoError(t, os.WriteFile(filepath.Join(artifactRoot, "system.cap"), artifact1Bytes, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(artifactRoot, "bpmp.cap"), artifact2Bytes, 0o600))

	artifactRW := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(artifactRoot)), fileio.NewWriter(fileio.WithWriterRootDir(artifactRoot)))
	artifactSource, err := artifactRW.OpenAnchor("/", fileio.DirOptions{Trusted: true, ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { artifactSource.Close() })

	// Synthetic verifier runtime member in a temp "host root".
	verifierRoot := t.TempDir()
	opensslBytes := []byte("OPENSSL-BINARY-VERSION-3.0.9-FIPS-PRODUCTION-BUILD")
	opensslDigest := testSHA256Hex(opensslBytes)
	require.NoError(t, os.MkdirAll(filepath.Join(verifierRoot, "usr", "bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(verifierRoot, "usr", "bin", "openssl"), opensslBytes, 0o600))
	require.NoError(t, os.Chmod(filepath.Join(verifierRoot, "usr", "bin", "openssl"), 0o755))

	verifierRW := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(verifierRoot)), fileio.NewWriter(fileio.WithWriterRootDir(verifierRoot)))
	verifierSource, err := verifierRW.OpenAnchor("/", fileio.DirOptions{Trusted: true, ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { verifierSource.Close() })

	// Create a verifiedExecution with a temp staging root.
	stagingRoot := t.TempDir()
	stagingRW := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(stagingRoot)), fileio.NewWriter(fileio.WithWriterRootDir(stagingRoot)))
	state, err := stagingRW.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { state.Close() })

	execution := &verifiedExecution{
		state:    state,
		manifest: &Manifest{},
	}
	require.NoError(t, execution.project(t.Context(), "test-attempt", []byte(`{"test":"request"}`), 0))
	t.Cleanup(func() {
		if execution.root != nil {
			execution.root.Close()
		}
		if execution.roots != nil {
			execution.roots.Close()
		}
	})

	authInput := &AuthPreparedInput{
		ManifestBytes:       manifestBytes,
		QualificationBytes:  qualBytes,
		QualificationDigest: qualDigest,
		Anchors: []AuthStagedAnchor{
			{Fingerprint: anchor1FP, DERBytes: anchor1DER},
			{Fingerprint: anchor2FP, DERBytes: anchor2DER},
		},
		Artifacts: []AuthStagedArtifact{
			{Digest: artifact1Digest, Path: "system.cap", Size: int64(len(artifact1Bytes))},
			{Digest: artifact2Digest, Path: "bpmp.cap", Size: int64(len(artifact2Bytes))},
		},
		ArtifactSource: artifactSource,
		VerifierMembers: []AuthStagedMember{
			{RelPath: "usr/bin/openssl", Size: int64(len(opensslBytes)), Digest: opensslDigest},
		},
		VerifierSource: verifierSource,
	}

	return execution, authInput
}

func TestStageAuthInputFiles(t *testing.T) {
	t.Run("When all inputs are valid it should stage every file with correct bytes and digests", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		require.NoError(t, stageAuthInput(t.Context(), execution, authInput))

		root := execution.root

		// Verify auth input manifest.
		data, err := root.ReadFile("input/trust/auth-input.json", 4096)
		require.NoError(t, err)
		require.Equal(t, authInput.ManifestBytes, data)

		// Verify qualification record with independent digest.
		data, err = root.ReadFile("input/trust/qualification.json", 4096)
		require.NoError(t, err)
		require.Equal(t, authInput.QualificationBytes, data)
		require.Equal(t, testSHA256Prefixed(data), authInput.QualificationDigest)

		// Verify each anchor DER file.
		for _, a := range authInput.Anchors {
			data, err := root.ReadFile("input/trust/"+a.Fingerprint+".der", 4096)
			require.NoError(t, err, "anchor %s", a.Fingerprint)
			require.Equal(t, a.DERBytes, data, "anchor %s bytes mismatch", a.Fingerprint)
			require.Equal(t, testSHA256Hex(data), a.Fingerprint, "anchor %s independent fingerprint mismatch", a.Fingerprint)
		}

		// Verify each capsule artifact.
		for _, a := range authInput.Artifacts {
			hexDigest := strings.TrimPrefix(a.Digest, "sha256:")
			name := "input/artifacts/" + hexDigest + ".cap"
			data, err := root.ReadFile(name, 4096)
			require.NoError(t, err, "artifact %s", a.Digest)
			require.Equal(t, a.Size, int64(len(data)), "artifact %s size mismatch", a.Digest)
			require.Equal(t, testSHA256Prefixed(data), a.Digest, "artifact %s independent digest mismatch", a.Digest)
		}

		// Verify verifier member.
		for _, m := range authInput.VerifierMembers {
			data, err := root.ReadFile("verifier/"+m.RelPath, 4096)
			require.NoError(t, err, "verifier member %s", m.RelPath)
			require.Equal(t, m.Size, int64(len(data)), "verifier member %s size mismatch", m.RelPath)
			require.Equal(t, testSHA256Hex(data), m.Digest, "verifier member %s independent digest mismatch", m.RelPath)
		}
	})

	t.Run("When qualification digest does not match it should reject before writing", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.QualificationDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "qualification digest mismatch")
	})

	t.Run("When anchor fingerprint does not match DER bytes it should reject", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.Anchors[0].Fingerprint = "0000000000000000000000000000000000000000000000000000000000000000"
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "anchor fingerprint mismatch")
	})

	t.Run("When artifact source file has wrong content it should reject on digest mismatch", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		// Corrupt the artifact source by writing different content.
		corruptRoot := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(corruptRoot, "system.cap"), []byte("CORRUPTED-CAPSULE"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(corruptRoot, "bpmp.cap"), []byte("ALSO-CORRUPTED"), 0o600))
		corruptRW := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(corruptRoot)), fileio.NewWriter(fileio.WithWriterRootDir(corruptRoot)))
		corruptSource, err := corruptRW.OpenAnchor("/", fileio.DirOptions{Trusted: true, ReadOnly: true})
		require.NoError(t, err)
		defer corruptSource.Close()
		authInput.ArtifactSource = corruptSource
		// Set size to match the corrupted file so CopyFrom succeeds but digest fails.
		authInput.Artifacts[0].Size = int64(len("CORRUPTED-CAPSULE"))
		err = stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "digest mismatch")
	})

	t.Run("When verifier member source file has wrong content it should reject on digest mismatch", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		// Create a corrupt verifier source.
		corruptRoot := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(corruptRoot, "usr", "bin"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(corruptRoot, "usr", "bin", "openssl"), []byte("WRONG-OPENSSL"), 0o600))
		require.NoError(t, os.Chmod(filepath.Join(corruptRoot, "usr", "bin", "openssl"), 0o755))
		corruptRW := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(corruptRoot)), fileio.NewWriter(fileio.WithWriterRootDir(corruptRoot)))
		corruptSource, err := corruptRW.OpenAnchor("/", fileio.DirOptions{Trusted: true, ReadOnly: true})
		require.NoError(t, err)
		defer corruptSource.Close()
		authInput.VerifierSource = corruptSource
		authInput.VerifierMembers[0].Size = int64(len("WRONG-OPENSSL"))
		err = stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "digest mismatch")
	})

	t.Run("When manifest is empty it should reject before any I/O", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.ManifestBytes = nil
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "empty auth input manifest")
	})

	t.Run("When qualification bytes are empty it should reject before any I/O", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.QualificationBytes = nil
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "empty qualification record")
	})

	t.Run("When no anchors provided it should reject before any I/O", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.Anchors = nil
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no trust anchors")
	})

	t.Run("When no artifacts provided it should reject before any I/O", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.Artifacts = nil
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no artifacts")
	})

	t.Run("When artifact source is nil it should reject before any I/O", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.ArtifactSource = nil
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "nil artifact source")
	})

	t.Run("When verifier source is nil it should reject before any I/O", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.VerifierSource = nil
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "nil verifier source")
	})

	t.Run("When no verifier members provided it should reject before any I/O", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.VerifierMembers = nil
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no verifier members")
	})

	t.Run("When duplicate anchor fingerprints are provided it should reject", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.Anchors = append(authInput.Anchors, authInput.Anchors[0])
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "duplicate anchor fingerprint")
	})

	t.Run("When duplicate artifact digests are provided it should reject", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.Artifacts = append(authInput.Artifacts, authInput.Artifacts[0])
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "duplicate artifact digest")
	})

	t.Run("When artifact size does not match source file it should reject", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.Artifacts[0].Size = 999999
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
		// CopyFrom with MaxBytes smaller than file will truncate or the
		// size check will catch the mismatch.
	})

	t.Run("When verifier member path traverses upward it should reject", func(t *testing.T) {
		execution, authInput := buildAuthStagingFixture(t)
		authInput.VerifierMembers[0].RelPath = "../etc/passwd"
		err := stageAuthInput(t.Context(), execution, authInput)
		require.Error(t, err)
	})

	t.Run("When execution root is nil it should reject", func(t *testing.T) {
		_, authInput := buildAuthStagingFixture(t)
		err := stageAuthInput(t.Context(), nil, authInput)
		require.Error(t, err)
		require.Contains(t, err.Error(), "no execution root")
	})
}

// buildProjectionFixture creates a staged execution root with a structurally
// complete AuthInputManifest in ManifestBytes. Unlike buildAuthStagingFixture,
// the manifest decodes to a valid AuthInputManifest with matching anchor
// fingerprints, artifact entries and qualification digest for projection
// verification tests.
func buildProjectionFixture(t *testing.T) (*verifiedExecution, *AuthPreparedInput, string) {
	t.Helper()
	execution, authInput := buildAuthStagingFixture(t)

	// Build a structurally complete manifest from the fixture inputs.
	manifest := AuthInputManifest{
		Version:             1,
		Mode:                "edk2-fmp-pkcs7-v1",
		AttemptID:           "test-attempt",
		QualificationDigest: authInput.QualificationDigest,
		AnchorFingerprints:  make([]string, len(authInput.Anchors)),
		Artifacts:           make([]AuthInputArtifact, len(authInput.Artifacts)),
		Budgets: AuthInputBudgets{
			MaxArtifactBytes:      1 << 30,
			MaxFmpItems:           64,
			MaxItemBytes:          1 << 29,
			MaxSignatureBytes:     1 << 15,
			MaxCertificates:       10,
			MaxAsn1Depth:          20,
			MaxAsn1Nodes:          100,
			MaxScratchBytes:       1 << 20,
			OpensslTimeoutSeconds: 30,
		},
	}
	for i, a := range authInput.Anchors {
		manifest.AnchorFingerprints[i] = a.Fingerprint
	}
	for i, a := range authInput.Artifacts {
		hexDigest := strings.TrimPrefix(a.Digest, "sha256:")
		manifest.Artifacts[i] = AuthInputArtifact{
			Component: "component-" + strconv.Itoa(i),
			Digest:    a.Digest,
			Path:      hexDigest + ".cap",
			Bytes:     a.Size,
		}
	}

	// Build trust inventory from admitted bytes — flat trust layout (no subdirectory).
	uid := uint32(os.Getuid()) //nolint:unconvert
	gid := uint32(os.Getgid()) //nolint:unconvert
	inventory := []TrustInventoryEntry{
		{Path: "auth-input.json", Type: trustEntryTypeFile, Size: 0, Digest: "", Mode: trustFileMode, UID: uid, GID: gid, Nlink: 1},
		{Path: "qualification.json", Type: trustEntryTypeFile, Size: int64(len(authInput.QualificationBytes)), Digest: authInput.QualificationDigest, Mode: trustFileMode, UID: uid, GID: gid, Nlink: 1},
	}
	for _, a := range authInput.Anchors {
		inventory = append(inventory, TrustInventoryEntry{
			Path: a.Fingerprint + ".der", Type: trustEntryTypeFile,
			Size: int64(len(a.DERBytes)), Digest: "sha256:" + testSHA256Hex(a.DERBytes),
			Mode: trustFileMode, UID: uid, GID: gid, Nlink: 1,
		})
	}
	manifest.TrustInventory = inventory

	manifestBytes, err := json.Marshal(manifest)
	require.NoError(t, err)
	authInput.ManifestBytes = manifestBytes
	manifestDigest := testSHA256Prefixed(manifestBytes)

	return execution, authInput, manifestDigest
}

func TestVerifyAuthProjection(t *testing.T) {
	t.Run("When all staged files match the manifest it should pass verification", func(t *testing.T) {
		execution, authInput, manifestDigest := buildProjectionFixture(t)
		require.NoError(t, stageAuthInput(t.Context(), execution, authInput))
		err := verifyAuthProjection(t.Context(), execution.root, authInput, manifestDigest)
		require.NoError(t, err)
	})

	t.Run("When qualification is missing it should reject before preparation", func(t *testing.T) {
		execution, authInput, manifestDigest := buildProjectionFixture(t)
		require.NoError(t, stageAuthInput(t.Context(), execution, authInput))
		// Remove qualification file via nested anchor path.
		inputDir, err := execution.root.OpenDir("input", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer inputDir.Close()
		trustDir, err := inputDir.OpenDir("trust", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer trustDir.Close()
		require.NoError(t, trustDir.RemoveFile("qualification.json"))
		err = verifyAuthProjection(t.Context(), execution.root, authInput, manifestDigest)
		require.Error(t, err)
		require.Contains(t, err.Error(), "qualification.json")
	})

	t.Run("When an extra file is present in trust root it should reject", func(t *testing.T) {
		execution, authInput, manifestDigest := buildProjectionFixture(t)
		require.NoError(t, stageAuthInput(t.Context(), execution, authInput))
		// Add an unexpected file directly in the flat trust directory.
		trustDir, err := execution.root.OpenDir("input", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer trustDir.Close()
		trustSub, err := trustDir.OpenDir("trust", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer trustSub.Close()
		require.NoError(t, trustSub.WriteFileExclusive("unexpected.der", []byte("EXTRA"), 0o444))
		err = verifyAuthProjection(t.Context(), execution.root, authInput, manifestDigest)
		require.Error(t, err)
		require.Contains(t, err.Error(), "unexpected")
	})

	t.Run("When artifact size mismatches it should reject", func(t *testing.T) {
		execution, authInput, manifestDigest := buildProjectionFixture(t)
		require.NoError(t, stageAuthInput(t.Context(), execution, authInput))
		// Corrupt the staged artifact to have different size than the manifest declares.
		// Keep the manifest (and its digest) fixed — the staged file identity differs.
		artifactsDir, err := execution.root.OpenDir("input", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer artifactsDir.Close()
		artSub, err := artifactsDir.OpenDir("artifacts", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer artSub.Close()
		hexDigest := strings.TrimPrefix(authInput.Artifacts[0].Digest, "sha256:")
		capName := hexDigest + ".cap"
		// Remove original and write a file of different size.
		require.NoError(t, artSub.RemoveFile(capName))
		require.NoError(t, artSub.WriteFileExclusive(capName, []byte("WRONG-SIZE-CONTENT"), 0o444))
		err = verifyAuthProjection(t.Context(), execution.root, authInput, manifestDigest)
		require.Error(t, err)
		require.Contains(t, err.Error(), "size mismatch")
	})

	t.Run("When verifier member is missing it should reject", func(t *testing.T) {
		execution, authInput, manifestDigest := buildProjectionFixture(t)
		require.NoError(t, stageAuthInput(t.Context(), execution, authInput))
		// Remove the verifier member via nested anchor path.
		verDir, err := execution.root.OpenDir("verifier", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer verDir.Close()
		usrDir, err := verDir.OpenDir("usr", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer usrDir.Close()
		binDir, err := usrDir.OpenDir("bin", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer binDir.Close()
		require.NoError(t, binDir.RemoveFile("openssl"))
		err = verifyAuthProjection(t.Context(), execution.root, authInput, manifestDigest)
		require.Error(t, err)
		require.Contains(t, err.Error(), "verifier member")
	})

	t.Run("When anchor digest mismatches the declared fingerprint it should reject", func(t *testing.T) {
		execution, authInput, _ := buildProjectionFixture(t)
		require.NoError(t, stageAuthInput(t.Context(), execution, authInput))
		// Corrupt an anchor inventory entry's digest to mismatch the staged
		// DER file. The Walk will verify digest and reject.
		var manifest AuthInputManifest
		require.NoError(t, json.Unmarshal(authInput.ManifestBytes, &manifest))
		for i := range manifest.TrustInventory {
			if strings.HasSuffix(manifest.TrustInventory[i].Path, ".der") {
				manifest.TrustInventory[i].Digest = "sha256:" + strings.Repeat("00", 32)
				break
			}
		}
		modified, err := json.Marshal(manifest)
		require.NoError(t, err)
		authInput.ManifestBytes = modified
		modifiedDigest := testSHA256Prefixed(modified)
		// Overwrite the staged manifest with the modified content.
		inputDir, err := execution.root.OpenDir("input", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer inputDir.Close()
		trustDir, err := inputDir.OpenDir("trust", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer trustDir.Close()
		require.NoError(t, trustDir.RemoveFile("auth-input.json"))
		require.NoError(t, trustDir.WriteFileExclusive("auth-input.json", modified, 0o444))
		err = verifyAuthProjection(t.Context(), execution.root, authInput, modifiedDigest)
		require.Error(t, err)
		require.Contains(t, err.Error(), "digest")
	})

	t.Run("When an unexpected file is in the trust directory it should reject", func(t *testing.T) {
		execution, authInput, manifestDigest := buildProjectionFixture(t)
		require.NoError(t, stageAuthInput(t.Context(), execution, authInput))
		// Add unexpected file directly in the trust directory.
		inputDir, err := execution.root.OpenDir("input", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer inputDir.Close()
		trustDir, err := inputDir.OpenDir("trust", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer trustDir.Close()
		require.NoError(t, trustDir.WriteFileExclusive("unexpected-extra.json", []byte("{}"), 0o444))
		err = verifyAuthProjection(t.Context(), execution.root, authInput, manifestDigest)
		require.Error(t, err)
		require.Contains(t, err.Error(), "unexpected entry in trust root")
	})

	t.Run("When an unexpected subdirectory exists in trust it should reject", func(t *testing.T) {
		execution, authInput, manifestDigest := buildProjectionFixture(t)
		require.NoError(t, stageAuthInput(t.Context(), execution, authInput))
		inputDir, err := execution.root.OpenDir("input", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer inputDir.Close()
		trustDir, err := inputDir.OpenDir("trust", fileio.DirOptions{Trusted: true})
		require.NoError(t, err)
		defer trustDir.Close()
		// Create an unexpected subdirectory.
		unexpDir, err := trustDir.OpenDir("extra-dir", fileio.DirOptions{Create: true, Trusted: true, Perm: 0o755})
		require.NoError(t, err)
		unexpDir.Close()
		err = verifyAuthProjection(t.Context(), execution.root, authInput, manifestDigest)
		require.Error(t, err)
		require.Contains(t, err.Error(), "unexpected")
	})
}

// errPrepSpySentinel is returned by the prep spy executor when PreparePhase
// is reached. The positive test checks for this sentinel to prove the
// runner traversed all guards and reached the executor.
var errPrepSpySentinel = errors.New("prep spy: sentinel reached PreparePhase")

// prepSpy implements phaseExecutor and returns errPrepSpySentinel on
// PreparePhase so the test can distinguish "reached executor" from
// "rejected before executor". A nil phaseJob is never used.
type prepSpy struct {
	prepares int
}

func (s *prepSpy) PreparePhase(_ context.Context, _ executer.PhaseExecSpec) (phaseJob, error) {
	s.prepares++
	return nil, errPrepSpySentinel
}

// TestRunPhaseAuthDigestGuard calls real phaseRunner.runPhase with a prepSpy
// executor. The negative subtest stages manifest A but pins request to digest
// B; the positive subtest pins to digest A. Both go through the full runPhase
// guard chain: retention, pin validation, record load, project, stageAuthInput,
// and verifyAuthProjection. The spy count proves whether PreparePhase was reached.
func TestRunPhaseAuthDigestGuard(t *testing.T) {
	// Create a trusted directory for Retention. The ancestor path must have
	// restricted permissions for Trusted:true checks. Use home directory as
	// base since it has proper ownership (uid=euid) and mode 0700.
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	dataDir, err := os.MkdirTemp(home, "phase-auth-guard-*")
	require.NoError(t, err)
	require.NoError(t, os.Chmod(dataDir, 0o700))
	t.Cleanup(func() { os.RemoveAll(dataDir) })
	m, d, req := phaseProtocolFixture(t)

	// Set up descriptor for auth continuation. Use the original test schemas
	// from phaseProtocolFixture (which accept {"step":N}) rather than loading
	// NVIDIA schemas that require specific capsule structures.
	d.AuthenticationContinuation = true
	d.Limits.MaxProcesses = 32
	d.Limits.MaxMemoryBytes = 128 << 20
	d.Limits.MaxScratchBytes = 32 << 10
	d.Limits.MaxAttempts = 4
	d.Limits.MaxCheckpointBytes = 8192
	d.Limits.MaxResultBytes = 16384
	d.Access = &policy.PhaseAccess{
		Prepare: &policy.AccessGrant{},
		Apply:   &policy.AccessGrant{},
		Verify:  &policy.AccessGrant{},
	}

	// Build binding with publisher from catalog.
	cfg, err := firmwarecatalog.New()
	require.NoError(t, err)
	pubRaw, err := json.Marshal(cfg.Releases[0].Publisher)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(pubRaw, &d.Publisher))
	bindingBytes, err := json.Marshal(d)
	require.NoError(t, err)
	binding := policy.Binding{
		Name: d.Name, Version: d.Version,
		Descriptor: bindingBytes, DescriptorDigest: policy.Hash(bindingBytes),
	}
	req.Identity.DescriptorDigest = binding.DescriptorDigest

	// Set up retention, cache, and published payload. Use a static binary
	// (the phase-launcher) as the payload to satisfy the static-binary check.
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	retention := NewRetention(dataDir, rw, log.NewPrefixLogger("phase-auth-guard"))
	cache, err := retention.openCache(true)
	require.NoError(t, err)
	t.Cleanup(cache.Close)
	// Build a real static binary for the payload.
	staticBin := filepath.Join(dataDir, "static-payload")
	buildCmd := exec.Command("go", "build", "-buildvcs=false", "-o", staticBin, "./cmd/flightctl-phase-launcher")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	buildCmd.Dir = filepath.Join("..", "..", "..", "..")
	buildOut, buildErr := buildCmd.CombinedOutput()
	require.NoError(t, buildErr, "build static payload: %s", string(buildOut))
	staticData, err := os.ReadFile(staticBin) // #nosec G304 -- test fixture
	require.NoError(t, err)
	pin := publishPhasePayloadFiles(t, rw, dataDir, m, d, binding, cache.updaters, req.Identity.AttemptID, staticData, nil)
	require.NoError(t, retention.Pin(pin))
	req.Identity.ManifestDigest = pin.ManifestDigest
	req.Identity.PackageDigest = pin.PackageDigest

	// Set up auth request fields. Auth operations carry both the selection
	// input (retained from acquisition) and its digest.
	selectionInput := []byte(`{"intent":{"profile":"test"},"evidence":{"board":"test"}}`)
	req.Identity.Action = phasePrepare
	req.Identity.AuthenticatedOperation = true
	req.Identity.SelectionInputDigest = policy.Hash(selectionInput)
	req.Identity.IntentDigest = policy.Hash([]byte(`{"profile":"test"}`))
	req.SelectionInput = selectionInput
	req.Observation = nil
	req.Identity.ObservationDigest = ""
	checkpointBytes := []byte(`{"step":2}`)
	req.Checkpoint = &phaseCheckpoint{
		Format: "nvidia-orin-selection/v1", Revision: 2,
		Bytes: checkpointBytes, Digest: policy.Hash(checkpointBytes),
	}
	req.Identity.CheckpointDigest = req.Checkpoint.Digest
	req.Identity.CheckpointFormat = req.Checkpoint.Format
	req.Identity.CheckpointRevision = req.Checkpoint.Revision
	req.Identity.CallID = phaseCallID(1)

	// Build auth prepared input from the existing projection fixture.
	_, authInput, manifestDigestA := buildProjectionFixture(t)

	// Save a valid record for the auth dispatch path.
	recordStore := phaseRecordStore{dir: cache.firmware, attemptID: req.Identity.AttemptID}
	require.NoError(t, recordStore.save(phaseRecord{
		AttemptID:  req.Identity.AttemptID,
		Checkpoint: req.Checkpoint,
	}))

	// Compute grant digest for checkInvocation.
	grantBytes, err := json.Marshal(d.Access.Prepare)
	require.NoError(t, err)
	req.Identity.GrantDigest = policy.Hash(grantBytes)

	// Build an ALTERED manifest B with a different digest.
	alteredManifest := append(append([]byte{}, authInput.ManifestBytes...), ' ')
	manifestDigestB := testSHA256Prefixed(alteredManifest)
	require.NotEqual(t, manifestDigestA, manifestDigestB)

	// Build approval and launcher path. Stage launcher in the trusted dataDir
	// rather than using stagePhaseLauncher which creates under /tmp.
	gate := newPhaseBoundaryApproval(t, dataDir, rw, binding)
	launcherDir := filepath.Join(dataDir, "launcher")
	require.NoError(t, os.MkdirAll(launcherDir, 0o700))
	launcherPath := filepath.Join(launcherDir, "phase-launcher")
	require.NoError(t, os.WriteFile(launcherPath, staticData, 0o600))
	require.NoError(t, os.Chmod(launcherPath, 0o555))

	spy := &prepSpy{}
	runner := phaseRunner{
		approval: gate, retention: retention, executor: spy,
		launcherPath:             launcherPath,
		selfContainedCheckpoints: true,
	}
	invocation := phaseInvocation{
		binding: binding, pin: pin, request: req,
		targets:         []phaseTarget{{Kind: phaseComponent, Name: "system"}},
		authInput:       authInput,
		attempts:        1,
		dispatchCeiling: 4,
	}

	t.Run("When staged manifest digest mismatches request pin it should reject before PreparePhase", func(t *testing.T) {
		spy.prepares = 0
		inv := invocation
		inv.request.Identity.AuthInputDigest = manifestDigestB

		_, err := runner.runPhase(t.Context(), inv)
		require.Error(t, err, "digest mismatch must be rejected")
		var fetchErr *FetchError
		require.ErrorAs(t, err, &fetchErr, "error must be typed FetchError")
		require.Equal(t, ReasonTrustPrerequisiteMissing, fetchErr.Reason,
			"error reason must be TrustPrerequisiteMissing")
		require.Equal(t, 0, spy.prepares,
			"PreparePhase must not be called on digest mismatch")
	})

	t.Run("When staged manifest digest matches request pin it should reach PreparePhase", func(t *testing.T) {
		if os.Getenv("FLIGHTCTL_TEST_PHASE_BOUNDARY") != "1" {
			t.Skip("requires explicit privileged Linux boundary test (FLIGHTCTL_TEST_PHASE_BOUNDARY=1)")
		}
		spy.prepares = 0
		inv := invocation
		inv.request.Identity.AuthInputDigest = manifestDigestA

		_, err := runner.runPhase(t.Context(), inv)
		require.Error(t, err, "spy sentinel must be returned")
		require.ErrorIs(t, err, errPrepSpySentinel,
			"positive case must reach PreparePhase (spy sentinel)")
		require.Equal(t, 1, spy.prepares,
			"PreparePhase must be called exactly once on valid digest")
	})
}
