//go:build linux

package firmware

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	receiver "github.com/flightctl/flightctl/internal/agent/device/firmwarepolicy"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/util/firmwarecatalog"
	"github.com/flightctl/flightctl/updaters/nvidia"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--internal-phase-launcher" {
		if executer.RunPhaseLauncher(os.Args[1:]) != nil {
			os.Exit(20)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "--protocol" {
		os.Exit(checkPhaseHelper())
	}
	os.Exit(m.Run())
}

func checkPhaseHelper() int {
	if len(os.Args) != 7 {
		return 10
	}
	action := os.Args[4]
	if (action != "prepare" && action != "verify") ||
		!slices.Equal(os.Args, []string{"/payload/updater", "--protocol", "1", "--action", action, "--request", "/request.json"}) {
		return 10
	}
	raw, err := os.ReadFile("/request.json")
	if err != nil {
		return 11
	}
	var req phaseRequest
	if json.Unmarshal(raw, &req) != nil || string(req.Config) != `{"value":1.25}` ||
		req.Checkpoint == nil || string(req.Checkpoint.Bytes) != `{ "step": 1 }` {
		return 12
	}
	if action == "prepare" {
		source, err := io.ReadAll(os.Stdin)
		if err != nil || string(source) != "synthetic-artifact" {
			return 12
		}
	} else if !bytes.Equal(req.Observation, []byte(`{"boot":"active"}`)) {
		return 12
	}
	result := phaseResult{Identity: req.Identity}
	target := fixturePhaseTarget()
	if action == "prepare" {
		result.Kind = phasePrepared
		result.OSReadiness = "Current"
		selected, err := json.Marshal([]phaseTarget{target})
		if err != nil {
			return 13
		}
		digest := policy.Hash(selected)
		result.Prepared = &phasePreparedEvidence{
			Artifacts: []phaseTarget{target}, SelectionDigest: digest,
			Authentication: &phaseSelectionReceipt{SelectionDigest: digest, Evidence: json.RawMessage(`{}`)},
			Preflight:      &phaseSelectionReceipt{SelectionDigest: digest, Evidence: json.RawMessage(`{}`)},
		}
	} else {
		result.Kind = phaseVerified
		result.Evidence = json.RawMessage(`{}`)
		if req.Identity.AttemptID != "missing-member" || req.Identity.CallID != phaseCallID(3) {
			result.Observations = []phaseObservation{{phaseTarget: target, Active: true}}
		}
	}
	if json.NewEncoder(os.Stdout).Encode(result) != nil {
		return 13
	}
	return 0
}

func fixturePhaseTarget() phaseTarget {
	return phaseTarget{Kind: phaseComponent, Name: "system", Version: "2", Digest: policy.Hash([]byte("fixture-artifact"))}
}

func TestPhaseRunnerHelperInputs(t *testing.T) {
	if os.Getenv("FLIGHTCTL_TEST_PHASE_BOUNDARY") != "1" {
		t.Skip("requires an explicit privileged Linux profile test")
	}
	require.Equal(t, 0, os.Geteuid())
	// A root-owned base under libexec supplies the executable SELinux label.
	t.Setenv("TMPDIR", "/usr/libexec")
	t.Run("When revocation arrives before acceptance it should retain the previous result", func(t *testing.T) {
		testPhaseRunnerHelperInputs(t, false, false)
	})
	t.Run("When the helper omits the required member it should retain the previous result", func(t *testing.T) {
		testPhaseRunnerHelperInputs(t, true, false)
	})
	t.Run("When a completed attempt is released it should admit a new attempt", func(t *testing.T) {
		testPhaseRunnerHelperInputs(t, false, true)
	})
}

func testPhaseRunnerHelperInputs(t *testing.T, omitMember, releaseCompleted bool) {
	t.Helper()
	dataDir := t.TempDir()

	m, d, req := phaseProtocolFixture(t)
	if omitMember {
		req.Identity.AttemptID = "missing-member"
	}
	d.Limits.MaxProcesses = 32
	d.Limits.MaxMemoryBytes = 128 << 20
	d.Limits.MaxScratchBytes = 32 << 10
	d.Access = &policy.PhaseAccess{
		Prepare: &policy.AccessGrant{WorkspaceWrite: true, NetworkRepositories: []string{"fixture-source"}},
		Apply:   &policy.AccessGrant{}, Verify: &policy.AccessGrant{},
	}
	cfg, err := firmwarecatalog.New()
	require.NoError(t, err)
	raw, err := json.Marshal(cfg.Releases[0].Publisher)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &d.Publisher))
	bindingBytes, err := json.Marshal(d)
	require.NoError(t, err)
	binding := policy.Binding{Name: d.Name, Version: d.Version, Descriptor: bindingBytes, DescriptorDigest: policy.Hash(bindingBytes)}
	req.Identity.DescriptorDigest = binding.DescriptorDigest

	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	retention := NewRetention(dataDir, rw, log.NewPrefixLogger("phase-boundary"))
	cache, err := retention.openCache(true)
	require.NoError(t, err)
	t.Cleanup(cache.Close)
	pin := publishPhaseTestPayload(t, rw, dataDir, m, d, binding, cache.updaters, req.Identity.AttemptID)
	require.NoError(t, retention.Pin(pin))
	badPin := pin
	badPin.AttemptID = "other-attempt"
	_, err = retention.acquireExecution(t.Context(), badPin)
	require.ErrorIs(t, err, ErrPinConflict)
	lease, err := retention.acquireExecution(t.Context(), pin)
	require.NoError(t, err)
	leaseOpen := true
	t.Cleanup(func() {
		if leaseOpen {
			assert.NoError(t, lease.close(false))
		}
	})
	require.ErrorIs(t, retention.Release(pin.AttemptID), ErrPinConflict)
	err = lease.close(false)
	leaseOpen = false
	require.NoError(t, err)
	req.Identity.ManifestDigest = pin.ManifestDigest
	recordStore := phaseRecordStore{dir: cache.firmware, attemptID: req.Identity.AttemptID}
	require.NoError(t, recordStore.save(phaseRecord{AttemptID: req.Identity.AttemptID, Checkpoint: req.Checkpoint}))

	gate := newPhaseBoundaryApproval(t, dataDir, rw, binding)
	runner := phaseRunner{
		approval: gate, retention: retention, executor: &linuxPhaseExecutorAdapter{inner: &executer.LinuxPhaseExecutor{}},
		launcherPath:             stagePhaseLauncher(t),
		selfContainedCheckpoints: true,
	}
	invocation := phaseInvocation{
		binding: binding, pin: pin, request: req, targets: []phaseTarget{{Kind: phaseComponent, Name: "system"}},
		attempts: 1, dispatchCeiling: 4,
	}
	observation := bytes.Clone(req.Observation)
	sourceReader, sourceWriter, err := os.Pipe()
	require.NoError(t, err)
	_, err = sourceWriter.Write([]byte("synthetic-artifact"))
	require.NoError(t, err)
	require.NoError(t, sourceWriter.Close())
	t.Cleanup(func() { require.NoError(t, sourceReader.Close()) })
	invocation.source = &phaseSource{repository: "fixture-source", file: sourceReader}
	prepare := invocation.request.Identity
	prepare.Action, prepare.PlanDigest, prepare.ObservationDigest, prepare.CallID = phasePrepare, "", "", phaseCallID(1)
	invocation.request.Observation = nil
	grant, err := json.Marshal(d.Access.Prepare)
	require.NoError(t, err)
	prepare.GrantDigest = policy.Hash(grant)
	invocation.request.Identity = prepare
	t.Run("When setup fails before submission reopening should preserve the dispatch budget", func(t *testing.T) {
		t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+filepath.Join(dataDir, "missing-bus"))
		result, err := runner.runPhase(t.Context(), invocation)
		require.ErrorContains(t, err, "connect to system manager")
		require.Empty(t, result.Kind)

		reopened, err := retention.openCache(false)
		require.NoError(t, err)
		t.Cleanup(reopened.Close)
		record, err := (phaseRecordStore{dir: reopened.firmware, attemptID: prepare.AttemptID}).load()
		require.NoError(t, err)
		require.Zero(t, record.Dispatches)
		require.Nil(t, record.Pending)
	})
	got, err := runner.runPhase(t.Context(), invocation)
	require.NoError(t, err)
	require.Equal(t, phasePrepared, got.Kind)
	require.Equal(t, prepare, got.Identity)
	require.Equal(t, []phaseTarget{fixturePhaseTarget()}, got.Prepared.Artifacts)

	verify := req.Identity
	verify.CallID, verify.PlanDigest = phaseCallID(2), got.Prepared.SelectionDigest
	invocation.source = nil
	invocation.request.Observation = observation
	grant, err = json.Marshal(d.Access.Verify)
	require.NoError(t, err)
	verify.GrantDigest = policy.Hash(grant)
	invocation.request.Identity = verify
	got, err = runner.runPhase(t.Context(), invocation)
	require.NoError(t, err)
	require.Equal(t, phaseVerified, got.Kind)
	require.Equal(t, verify, got.Identity)
	record, err := recordStore.load()
	require.NoError(t, err)
	require.EqualValues(t, 2, record.Dispatches)
	require.Equal(t, req.Checkpoint, record.Checkpoint)
	require.Nil(t, record.Pending)
	if releaseCompleted {
		require.NoError(t, retention.Release(pin.AttemptID))
		retired, err := recordStore.load()
		require.NoError(t, err)
		require.Equal(t, req.Identity.AttemptID, retired.AttemptID)
		require.True(t, retired.Retired)
		require.ErrorIs(t, retention.Pin(pin), ErrPinConflict, "a completed attempt ID cannot be pinned again")
		newAttempt := "next-attempt"
		invocation.pin.AttemptID = newAttempt
		require.NoError(t, retention.Pin(invocation.pin))
		invocation.request.Identity.AttemptID = newAttempt
		invocation.request.Identity.CallID = phaseCallID(1)
		invocation.targets = []phaseTarget{fixturePhaseTarget()}
		newStore := phaseRecordStore{dir: cache.firmware, attemptID: newAttempt}
		require.NoError(t, newStore.save(phaseRecord{
			AttemptID: newAttempt, Checkpoint: invocation.request.Checkpoint,
		}))
		got, err := runner.runPhase(t.Context(), invocation)
		require.NoError(t, err)
		require.Equal(t, phaseVerified, got.Kind)
		require.Equal(t, newAttempt, got.Identity.AttemptID)
		stale, err := recordStore.load()
		require.NoError(t, err)
		require.Equal(t, req.Identity.AttemptID, stale.AttemptID)
		current, err := newStore.load()
		require.NoError(t, err)
		require.Equal(t, newAttempt, current.AttemptID)
		return
	}
	if !omitMember {
		gate.revokeAt = gate.calls + 2
	}
	invocation.request.Identity.CallID = phaseCallID(3)
	got, err = runner.runPhase(t.Context(), invocation)
	if omitMember {
		require.ErrorContains(t, err, "every required target")
	} else {
		require.ErrorIs(t, err, receiver.ErrUnavailable)
	}
	require.Empty(t, got.Kind)
	record, err = recordStore.load()
	require.NoError(t, err)
	require.EqualValues(t, 3, record.Dispatches)
	require.Equal(t, &invocation.request.Identity, record.Pending)
	require.Equal(t, verify, storedPhaseResult(t, record).Identity)
	require.Equal(t, req.Checkpoint, record.Checkpoint)
	require.EqualValues(t, 1, record.AcceptedReceipt.Revision)

	restarted := NewRetention(dataDir, rw, log.NewPrefixLogger("phase-restart"))
	require.ErrorIs(t, restarted.Release(pin.AttemptID), ErrPinConflict)
	next := phaseRunner{
		approval: gate, retention: restarted, executor: &linuxPhaseExecutorAdapter{inner: &executer.LinuxPhaseExecutor{}},
		launcherPath: runner.launcherPath, selfContainedCheckpoints: true,
	}
	invocation.request.Identity.CallID = phaseCallID(4)
	_, err = next.runPhase(t.Context(), invocation)
	require.ErrorIs(t, err, errPhasePending)
	reopened, err := recordStore.load()
	require.NoError(t, err)
	require.EqualValues(t, 3, reopened.Dispatches)
}

func stagePhaseLauncher(t *testing.T) string {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(executable)
	require.NoError(t, err)
	dir := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	root, err := rw.OpenAnchor(dir, fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })
	require.NoError(t, root.WriteFileExclusive("phase-launcher", data, 0o555))
	path := filepath.Join(dir, "phase-launcher")
	return path
}

type phaseBoundaryApproval struct {
	manager    *receiver.Manager
	revocation policy.View
	calls      int
	revokeAt   int
}

func newPhaseBoundaryApproval(t *testing.T, dir string, rw fileio.ReadWriter, binding policy.Binding) *phaseBoundaryApproval {
	t.Helper()
	manager, err := receiver.New("fixture-device", dir, rw, client.NewMockManagement(gomock.NewController(t)), log.NewPrefixLogger("phase-approval"))
	require.NoError(t, err)
	first, err := policy.New(1, []policy.Binding{binding}, nil)
	require.NoError(t, err)
	revocation, err := policy.New(2, []policy.Binding{binding}, []policy.Tombstone{{
		Name: binding.Name, Version: binding.Version, DescriptorDigest: binding.DescriptorDigest, Reason: "fixture", Revision: 2,
	}})
	require.NoError(t, err)
	_, err = manager.Receive(t.Context(), first)
	require.NoError(t, err)
	return &phaseBoundaryApproval{manager: manager, revocation: revocation}
}

func (gate *phaseBoundaryApproval) WithApprovedRelease(ctx context.Context, name, version, digest string, fn func(policy.Receipt) error) error {
	gate.calls++
	if gate.calls == gate.revokeAt {
		if _, err := gate.manager.Receive(ctx, gate.revocation); err != nil {
			return err
		}
	}
	return gate.manager.WithApprovedRelease(ctx, name, version, digest, fn)
}

func publishPhaseTestPayload(t *testing.T, rw fileio.ReadWriter, dir string, manifest *Manifest, descriptor *policy.ReleaseDescriptor, binding policy.Binding, cache fileio.Anchor, attemptID string) Pin {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(executable)
	require.NoError(t, err)
	return publishPhasePayloadFiles(t, rw, dir, manifest, descriptor, binding, cache, attemptID, data, nil)
}

func publishPhasePayloadFiles(t *testing.T, rw fileio.ReadWriter, dir string, manifest *Manifest, descriptor *policy.ReleaseDescriptor, binding policy.Binding, cache fileio.Anchor, attemptID string, data, profile []byte) Pin {
	t.Helper()
	sourcePath := filepath.Join(dir, "source")
	require.NoError(t, os.MkdirAll(filepath.Join(sourcePath, "updater", "payload"), 0o700))
	source, err := rw.OpenAnchor(sourcePath, fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	bundle, err := source.OpenDir("updater", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bundle.Close()) })
	payload, err := bundle.OpenDir("payload", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, payload.Close()) })
	require.NoError(t, payload.WriteFileExclusive("updater", data, 0o700))

	manifest.APIVersion, manifest.Entrypoint = ManifestAPIVersion, "payload/updater"
	manifest.Dependencies = []policy.RuntimeDependency{}
	manifest.Files = []ManifestFile{{
		Path: manifest.Entrypoint, Size: int64(len(data)), SHA256: strings.TrimPrefix(policy.Hash(data), "sha256:"), Executable: true,
	}}
	if len(profile) != 0 {
		require.NoError(t, payload.WriteFileExclusive("orin-profile.json", profile, 0o400))
		manifest.Files = append(manifest.Files, ManifestFile{
			Path: "payload/orin-profile.json", Size: int64(len(profile)), SHA256: strings.TrimPrefix(policy.Hash(profile), "sha256:"),
		})
	}
	raw, err := json.Marshal(manifest)
	require.NoError(t, err)
	require.NoError(t, bundle.WriteFileExclusive("manifest.json", raw, 0o600))
	limits := policy.ExtractionLimits{
		MaxExtractedManifestBytes: 16384, MaxExtractedFiles: int64(len(manifest.Files)),
		MaxExtractedFileBytes: int64(max(len(data), len(profile))), MaxExtractedTotalBytes: int64(len(data) + len(profile)),
		ExtractionScratchBytes: int64(len(data)+len(profile)) + 16384, MaxExtractionSeconds: 15,
	}
	staged, err := StageTree(t.Context(), source, cache, raw, manifest, limits, runtime.GOARCH)
	require.NoError(t, err)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, staged.Discard(ctx))
	}()
	name := strings.TrimPrefix(descriptor.PackageDigest, "sha256:")
	_, err = staged.Publish(t.Context(), name)
	require.NoError(t, err)
	return Pin{
		AttemptID: attemptID, Role: PinRoleActive, Reference: descriptor.PackageReference(),
		PackageDigest: descriptor.PackageDigest, DescriptorDigest: binding.DescriptorDigest,
		ManifestDigest: policy.Hash(raw), PayloadDir: name, Limits: limits,
	}
}

type nativeFixtureProbe struct {
	evidence nvidia.PlatformEvidence
}

func (p nativeFixtureProbe) ReadFirmwareEvidence(_ context.Context, maxBytes int64) (json.RawMessage, error) {
	raw, err := json.Marshal(p.evidence)
	if err != nil || int64(len(raw)) > maxBytes {
		return nil, io.ErrShortBuffer
	}
	return raw, nil
}

func TestOrinSelectionNativePrepare(t *testing.T) {
	if os.Getenv("FLIGHTCTL_TEST_PHASE_BOUNDARY") != "1" {
		t.Skip("requires an explicit privileged Linux profile test")
	}
	require.Zero(t, os.Geteuid())
	t.Setenv("TMPDIR", "/usr/libexec")
	const fixtureRoot = "../../../../updaters/nvidia"
	cfg, err := firmwarecatalog.NewOrin(os.DirFS(fixtureRoot + "/schemas/v1"))
	require.NoError(t, err)
	buildFile := filepath.Join(t.TempDir(), "nvidia-updater")
	command := exec.CommandContext(t.Context(), "go", "build", "-buildvcs=false", "-o", buildFile, "./updaters/nvidia/cmd/flightctl-nvidia-updater")
	command.Dir = "../../../.."
	command.Env = append(os.Environ(), "CGO_ENABLED=0")
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	data, err := os.ReadFile(buildFile)
	require.NoError(t, err)
	fixtureBytes, err := os.ReadFile(fixtureRoot + "/testdata/prepare.json")
	require.NoError(t, err)
	var fixture struct {
		Config   map[string]any
		Profile  json.RawMessage
		Evidence nvidia.PlatformEvidence
	}
	require.NoError(t, json.Unmarshal(fixtureBytes, &fixture))
	release := cfg.Releases[0]
	raw, err := json.Marshal(release)
	require.NoError(t, err)
	binding := policy.Binding{Name: release.Name, Version: release.Version, Descriptor: raw, DescriptorDigest: policy.Hash(raw)}
	descriptor, err := policy.DecodeDescriptor(binding)
	require.NoError(t, err)
	manifest := &Manifest{Name: descriptor.Name, Version: descriptor.Version, Protocol: descriptor.Protocol, Schemas: ManifestSchemas{
		Config: descriptor.Schemas.Config.Digest, Request: descriptor.Schemas.Request.Digest, Result: descriptor.Schemas.Result.Digest,
		Observation: descriptor.Schemas.Observation.Digest, Checkpoint: descriptor.Schemas.Checkpoint.Digest,
	}}
	dir := t.TempDir()
	rw := fileio.NewReadWriter(fileio.NewReader(), fileio.NewWriter())
	retention := NewRetention(dir, rw, log.NewPrefixLogger("orin-boundary"))
	cache, err := retention.openCache(true)
	require.NoError(t, err)
	t.Cleanup(cache.Close)
	pin := publishPhasePayloadFiles(t, rw, dir, manifest, descriptor, binding, cache.updaters, "orin-selection", data, fixture.Profile)
	require.NoError(t, retention.Pin(pin))
	gate := newPhaseBoundaryApproval(t, dir, rw, binding)
	runner := phaseRunner{approval: gate, retention: retention, executor: &linuxPhaseExecutorAdapter{inner: &executer.LinuxPhaseExecutor{}},
		launcherPath: stagePhaseLauncher(t), selfContainedCheckpoints: true}
	spec := api.FirmwareSpec{Updater: api.FirmwareUpdaterSpec{Name: release.Name, Version: release.Version, Config: fixture.Config}}
	config, err := json.Marshal(fixture.Config)
	require.NoError(t, err)
	grant, err := json.Marshal(descriptor.Access.Prepare)
	require.NoError(t, err)
	call := phaseInvocation{pin: pin, binding: binding, attempts: 1, dispatchCeiling: 4, request: phaseRequest{
		Identity: phaseIdentity{Protocol: SupportedProtocol, Action: phasePrepare, AttemptID: pin.AttemptID, CallID: phaseCallID(1), Cycle: 1,
			Name: release.Name, Version: release.Version, PackageDigest: pin.PackageDigest, ManifestDigest: pin.ManifestDigest,
			DescriptorDigest: pin.DescriptorDigest, ConfigDigest: policy.Hash(config), Schemas: manifest.Schemas, GrantDigest: policy.Hash(grant)},
		Config: config,
	}}
	probe := nativeFixtureProbe{evidence: fixture.Evidence}
	got, err := prepareOrinFixture(t.Context(), &runner, call, spec, probe)
	require.NoError(t, err)
	require.Equal(t, phaseCheckpointResult, got.Kind)
	require.Nil(t, got.Prepared)
	pinned, err := nvidia.RestoreSelection(got.Checkpoint.Bytes, got.Identity.SelectionInputDigest, got.Identity.IntentDigest, got.Identity.ConfigDigest)
	require.NoError(t, err)
	require.Equal(t, "36.4.10", pinned.Artifacts[0].Version)
	require.Equal(t, "sha256:"+strings.Repeat("a", 64), pinned.Artifacts[0].Digest)

	t.Run("When the intent requests the exact lower version it should select it", func(t *testing.T) {
		exactCall := call
		exactCall.pin.AttemptID += "-exact"
		exactCall.request.Identity.AttemptID = exactCall.pin.AttemptID
		require.NoError(t, retention.Pin(exactCall.pin))

		exactVersion := "36.4.9"
		exactSpec := withOrinFixtureIntent(t, spec, &exactCall, func(intent *nvidia.SelectionIntent) {
			intent.Components[0].Version = nvidia.VersionConstraints{Exact: &exactVersion}
		})
		result, err := prepareOrinFixture(t.Context(), &runner, exactCall, exactSpec, probe)
		require.NoError(t, err)
		require.Equal(t, phaseCheckpointResult, result.Kind)
		require.Nil(t, result.Prepared)
		require.NotEqual(t, got.Identity.ConfigDigest, result.Identity.ConfigDigest)
		require.NotEqual(t, got.Identity.IntentDigest, result.Identity.IntentDigest)
		selected, err := nvidia.RestoreSelection(result.Checkpoint.Bytes, result.Identity.SelectionInputDigest, result.Identity.IntentDigest, result.Identity.ConfigDigest)
		require.NoError(t, err)
		require.Len(t, selected.Artifacts, 1)
		require.Equal(t, exactVersion, selected.Artifacts[0].Version)
		require.Equal(t, "sha256:"+strings.Repeat("b", 64), selected.Artifacts[0].Digest)
	})

	firstCall := call
	reopened := runner
	retryGeneration := int64(2)
	spec.RetryGeneration = &retryGeneration
	id := &call.request.Identity
	id.CallID = phaseCallID(2)
	id.CheckpointDigest, id.CheckpointFormat, id.CheckpointRevision = got.Checkpoint.Digest, got.Checkpoint.Format, got.Checkpoint.Revision
	call.request.Checkpoint = got.Checkpoint
	result, err := prepareOrinFixture(t.Context(), &reopened, call, spec, probe)
	require.ErrorContains(t, err, "FirmwareNotSupported")
	require.Equal(t, phaseFailed, result.Kind)
	require.Equal(t, phaseCallID(2), result.Identity.CallID)
	record, err := (phaseRecordStore{dir: cache.firmware, attemptID: pin.AttemptID}).load()
	require.NoError(t, err)
	require.Equal(t, got.Checkpoint, record.Checkpoint)
	require.Nil(t, record.Selected)

	corrupt := *call.request.Checkpoint
	corrupt.Bytes = []byte("{}")
	id.CallID = phaseCallID(3)
	call.request.Checkpoint = &corrupt
	_, err = prepareOrinFixture(t.Context(), &reopened, call, spec, probe)
	require.ErrorContains(t, err, "invalid phase checkpoint identity")
	call.request.Checkpoint = got.Checkpoint

	changed := spec
	changed.Updater.Config = make(map[string]any, len(spec.Updater.Config))
	for key, value := range spec.Updater.Config {
		changed.Updater.Config[key] = value
	}
	changed.Updater.Config["releases"] = []any{spec.Updater.Config["releases"].([]any)[0]}
	call.request.Config, err = json.Marshal(changed.Updater.Config)
	require.NoError(t, err)
	id.ConfigDigest, id.CallID = policy.Hash(call.request.Config), phaseCallID(3)
	_, err = prepareOrinFixture(t.Context(), &reopened, call, changed, probe)
	require.ErrorContains(t, err, "differs from durable runner input")
	record, err = (phaseRecordStore{dir: cache.firmware, attemptID: pin.AttemptID}).load()
	require.NoError(t, err)
	require.EqualValues(t, 2, record.Dispatches)
	require.Equal(t, got.Checkpoint, record.Checkpoint)

	assertOrinSelectionAlternatives(t, &runner, retention, firstCall, spec, probe)

}

func assertOrinSelectionAlternatives(t *testing.T, runner *phaseRunner, retention *Retention, call phaseInvocation, spec api.FirmwareSpec, probe nativeFixtureProbe) {
	t.Helper()
	digest := "sha256:" + strings.Repeat("c", 64)
	config := maps.Clone(spec.Updater.Config)
	releases := config["releases"].([]any)
	variant := maps.Clone(releases[1].(map[string]any))
	artifact := maps.Clone(variant["artifact"].(map[string]any))
	artifact["digest"] = digest
	variant["artifact"] = artifact
	config["releases"] = append(slices.Clone(releases), variant)
	spec.Updater.Config = config
	var err error
	call.request.Config, err = json.Marshal(config)
	require.NoError(t, err)
	call.request.Identity.ConfigDigest = policy.Hash(call.request.Config)
	for i, tc := range []struct {
		name            string
		digest          *string
		invalidEvidence bool
		reason          string
	}{
		{name: "When digest singles out a variant it should select it", digest: &digest},
		{name: "When the highest version is ambiguous it should fail", reason: "AmbiguousArtifact"},
		{name: "When ESRT evidence is missing it should fail", invalidEvidence: true, reason: "EvidenceUnavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCall := call
			testCall.pin.AttemptID += "-" + strconv.Itoa(i+1)
			testCall.request.Identity.AttemptID = testCall.pin.AttemptID
			require.NoError(t, retention.Pin(testCall.pin))
			desired := withOrinFixtureIntent(t, spec, &testCall, func(intent *nvidia.SelectionIntent) {
				intent.Components[0].ArtifactDigest = tc.digest
			})
			evidence := probe
			if tc.invalidEvidence {
				evidence.evidence.ESRT = nil
			}
			result, err := prepareOrinFixture(t.Context(), runner, testCall, desired, evidence)
			if tc.reason != "" {
				require.ErrorContains(t, err, tc.reason)
				require.Equal(t, phaseFailed, result.Kind)
				require.Nil(t, result.Checkpoint)
				var publicFailure nvidia.SelectionError
				require.NoError(t, json.Unmarshal(result.Evidence, &publicFailure))
				require.Equal(t, tc.reason, publicFailure.Reason)
				if tc.reason == "AmbiguousArtifact" {
					require.Equal(t, "system", publicFailure.Component)
				}
				require.NotContains(t, string(result.Evidence), "ESRT")
				return
			}
			require.NoError(t, err)
			require.Equal(t, phaseCheckpointResult, result.Kind)
			require.Nil(t, result.Prepared)
			pinned, err := nvidia.RestoreSelection(result.Checkpoint.Bytes, result.Identity.SelectionInputDigest, result.Identity.IntentDigest, result.Identity.ConfigDigest)
			require.NoError(t, err)
			require.Equal(t, digest, pinned.Artifacts[0].Digest)
		})
	}
}

func withOrinFixtureIntent(t *testing.T, spec api.FirmwareSpec, call *phaseInvocation, edit func(*nvidia.SelectionIntent)) api.FirmwareSpec {
	t.Helper()
	encoded, err := json.Marshal(spec.Updater.Config["intent"])
	require.NoError(t, err)
	var intent nvidia.SelectionIntent
	require.NoError(t, json.Unmarshal(encoded, &intent))
	edit(&intent)
	spec.Updater.Config = maps.Clone(spec.Updater.Config)
	spec.Updater.Config["intent"] = intent
	call.request.Config, err = json.Marshal(spec.Updater.Config)
	require.NoError(t, err)
	call.request.Identity.ConfigDigest = policy.Hash(call.request.Config)
	return spec
}
