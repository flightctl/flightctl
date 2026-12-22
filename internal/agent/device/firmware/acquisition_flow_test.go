//go:build linux

package firmware

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/config"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/util/firmwarecatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type recordingPhaseExecutor struct {
	jobs     []*recordingPhaseJob
	readFile func(string) ([]byte, error)
}

func (e *recordingPhaseExecutor) PreparePhase(_ context.Context, spec executer.PhaseExecSpec) (phaseJob, error) {
	job := &recordingPhaseJob{spec: spec, readFile: e.readFile}
	e.jobs = append(e.jobs, job)
	return job, nil
}

type recordingPhaseJob struct {
	spec     executer.PhaseExecSpec
	request  phaseRequest
	readFile func(string) ([]byte, error)
}

func (j *recordingPhaseJob) Start(context.Context) error {
	data, err := j.readFile(filepath.Join(j.spec.RootDir, "request.json"))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &j.request)
}

func (j *recordingPhaseJob) Wait(context.Context) (executer.PhaseExecOutput, error) {
	revision := int64(3)
	result := phaseResult{Identity: j.request.Identity, Kind: phaseCheckpointResult}
	if j.request.Identity.AcquisitionSelection {
		revision = 2
		result.RequestedRepositories = []string{"orin-firmware"}
	}
	bytes := []byte(fmt.Sprintf(`{"step":%d}`, revision))
	result.Checkpoint = &phaseCheckpoint{Format: "fixture/v1", Revision: revision, Bytes: bytes, Digest: policy.Hash(bytes)}
	raw, err := json.Marshal(result)
	if err != nil {
		return executer.PhaseExecOutput{}, err
	}
	return executer.PhaseExecOutput{Result: raw, ExitCode: 0}, nil
}

func (j *recordingPhaseJob) Close() error { return nil }

func fixtureCAPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "acquisition fixture CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func staticUpdaterBinary(t *testing.T) []byte {
	t.Helper()
	target, ok := nativeTargets[runtime.GOARCH]
	require.True(t, ok, "no native target for %s", runtime.GOARCH)
	order := binary.ByteOrder(binary.LittleEndian)
	if target.order == binary.BigEndian {
		order = binary.BigEndian
	}
	entry := uint64(0x400000)
	const codeBytes = 8
	if target.class == elf.ELFCLASS64 {
		buf := make([]byte, 120+codeBytes)
		copy(buf, "\x7fELF")
		buf[4], buf[5], buf[6] = byte(elf.ELFCLASS64), byte(orderLittleEndian(target.order)), 1
		order.PutUint16(buf[16:], uint16(elf.ET_EXEC))
		order.PutUint16(buf[18:], uint16(target.machine))
		order.PutUint32(buf[20:], 1)
		order.PutUint64(buf[24:], entry)
		order.PutUint64(buf[32:], 64)
		order.PutUint16(buf[52:], 64)
		order.PutUint16(buf[54:], 56)
		order.PutUint16(buf[56:], 1)
		ph := buf[64:120]
		order.PutUint32(ph[0:], uint32(elf.PT_LOAD))
		order.PutUint32(ph[4:], uint32(elf.PF_R|elf.PF_X))
		order.PutUint64(ph[8:], 120)
		order.PutUint64(ph[16:], entry)
		order.PutUint64(ph[24:], entry)
		order.PutUint64(ph[32:], codeBytes)
		order.PutUint64(ph[40:], codeBytes)
		order.PutUint64(ph[48:], 1)
		return buf
	}
	entry = 0x8048000
	buf := make([]byte, 84+codeBytes)
	copy(buf, "\x7fELF")
	buf[4], buf[5], buf[6] = byte(elf.ELFCLASS32), byte(orderLittleEndian(target.order)), 1
	order.PutUint16(buf[16:], uint16(elf.ET_EXEC))
	order.PutUint16(buf[18:], uint16(target.machine))
	order.PutUint32(buf[20:], 1)
	order.PutUint32(buf[24:], uint32(entry))
	order.PutUint32(buf[28:], 52)
	order.PutUint16(buf[40:], 52)
	order.PutUint16(buf[42:], 32)
	order.PutUint16(buf[44:], 1)
	ph := buf[52:84]
	order.PutUint32(ph[0:], uint32(elf.PT_LOAD))
	order.PutUint32(ph[4:], 84)
	order.PutUint32(ph[8:], uint32(entry))
	order.PutUint32(ph[12:], uint32(entry))
	order.PutUint32(ph[16:], codeBytes)
	order.PutUint32(ph[20:], codeBytes)
	order.PutUint32(ph[24:], uint32(elf.PF_R|elf.PF_X))
	order.PutUint32(ph[28:], 1)
	return buf
}

func orderLittleEndian(order binary.ByteOrder) int {
	if order == binary.BigEndian {
		return 2
	}
	return 1
}

func publishAcquisitionPayload(t *testing.T, rw fileio.ReadWriter, cache fileio.Anchor, m *Manifest, d *policy.ReleaseDescriptor, binding policy.Binding, attemptID string) Pin {
	t.Helper()
	data := staticUpdaterBinary(t)
	require.NoError(t, rw.MkdirAll("/source/updater/payload", 0o700))
	source, err := rw.OpenAnchor("/source", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, source.Close()) })
	bundle, err := source.OpenDir("updater", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, bundle.Close()) })
	payload, err := bundle.OpenDir("payload", fileio.DirOptions{Trusted: true})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, payload.Close()) })
	require.NoError(t, payload.WriteFileExclusive("updater", data, 0o700))

	m.APIVersion, m.Entrypoint = ManifestAPIVersion, "payload/updater"
	m.Dependencies = []policy.RuntimeDependency{}
	m.Files = []ManifestFile{{
		Path: m.Entrypoint, Size: int64(len(data)), SHA256: strings.TrimPrefix(policy.Hash(data), "sha256:"), Executable: true,
	}}
	raw, err := json.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, bundle.WriteFileExclusive("manifest.json", raw, 0o600))
	limits := policy.ExtractionLimits{
		MaxExtractedManifestBytes: 16384, MaxExtractedFiles: 1,
		MaxExtractedFileBytes: int64(len(data)), MaxExtractedTotalBytes: int64(len(data)),
		ExtractionScratchBytes: int64(len(data)) + 16384, MaxExtractionSeconds: 15,
	}
	staged, err := StageTree(t.Context(), source, cache, raw, m, limits, runtime.GOARCH)
	require.NoError(t, err)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, staged.Discard(ctx))
	}()
	name := strings.TrimPrefix(d.PackageDigest, "sha256:")
	_, err = staged.Publish(t.Context(), name)
	require.NoError(t, err)
	return Pin{
		AttemptID: attemptID, Role: PinRoleActive, Reference: d.PackageReference(),
		PackageDigest: d.PackageDigest, DescriptorDigest: binding.DescriptorDigest, ManifestDigest: policy.Hash(raw),
		PayloadDir: name, Limits: limits,
	}
}

func TestAcquisitionCoordinatorSelectsAndAcquiresInOneReconcile(t *testing.T) {
	dataDir := t.TempDir()
	require.NoError(t, os.Chmod(dataDir, 0o700), "the retention cache requires a directory that is not group writable")
	rw := fileio.NewReadWriter(fileio.NewReader(fileio.WithReaderRootDir(dataDir)), fileio.NewWriter(fileio.WithWriterRootDir(dataDir)))
	trustDir := filepath.Join(dataDir, "etc/pki/ca-trust/extracted/pem")
	require.NoError(t, os.MkdirAll(trustDir, 0o755))
	caPEM := fixtureCAPEM(t)
	require.NoError(t, os.WriteFile(filepath.Join(trustDir, "tls-ca-bundle.pem"), caPEM, 0o600))
	trust, err := rw.ReadFileLimited("/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", firmwaretransport.MaxSystemTrustBytes)
	require.NoError(t, err, "the runner reads the system trust bundle through its rooted reader")
	require.Equal(t, caPEM, trust)

	m, d, _ := phaseProtocolFixture(t)
	d.Name, d.Version = "orin-firmware", "1.0.0"
	m.Name, m.Version = d.Name, d.Version
	configSchema := phaseSchemaFixture(`{"type":"object","required":["intent","value"],"additionalProperties":false,"properties":{"intent":{"type":"object"},"value":{"type":"number"}}}`)
	d.Schemas.Config, m.Schemas.Config = configSchema, configSchema.Digest
	d.AcquisitionContinuation = true
	catalog, err := firmwarecatalog.New()
	require.NoError(t, err)
	publisher, err := json.Marshal(catalog.Releases[0].Publisher)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(publisher, &d.Publisher))
	d.Access = &policy.PhaseAccess{
		Prepare: &policy.AccessGrant{WorkspaceWrite: true, NetworkRepositories: []string{"orin-firmware"}},
		Apply:   &policy.AccessGrant{}, Verify: &policy.AccessGrant{},
	}
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	binding := policy.Binding{Name: d.Name, Version: d.Version, Descriptor: raw, DescriptorDigest: policy.Hash(raw)}

	workspaceDir := t.TempDir()
	ready := &acquisitionReadiness{
		qualification: acquisitionQualification{WorkspaceRoot: workspaceDir, LauncherDigest: "sha256:qualified", Evidence: json.RawMessage(`{"board":"orin"}`),
			Updater: acquisitionRelease{Name: d.Name, Version: d.Version, DescriptorDigest: binding.DescriptorDigest}},
		binding: binding, descriptor: d,
	}
	target := &api.Device{Spec: &api.DeviceSpec{Firmware: &api.FirmwareSpec{Updater: api.FirmwareUpdaterSpec{
		Name: d.Name, Version: d.Version,
		Config: map[string]any{"intent": map[string]any{"board": "orin"}, "value": 1.0},
	}}}}
	transportBinding := firmwaretransport.Binding{APIVersion: firmwaretransport.Version,
		Sources: []firmwaretransport.Source{{Repository: "orin-firmware", URL: "https://192.0.2.10/firmware"}}}
	resources, err := firmwaretransport.ConfigResources(transportBinding, target.Spec.Firmware, binding.DescriptorDigest)
	require.NoError(t, err)
	target.Spec.ConfigResources = &resources
	input, err := identifyAcquisitionTarget(target, ready)
	require.NoError(t, err)

	retention := NewRetention("/", rw, log.NewPrefixLogger("test"))
	cache, err := retention.openCache(true)
	require.NoError(t, err)
	t.Cleanup(cache.Close)
	pin := publishAcquisitionPayload(t, rw, cache.updaters, m, d, binding, input.key+"-fixture")
	pin.WorkspaceDir = workspaceDir
	require.NoError(t, retention.Pin(pin))

	access := config.UpdaterAccessPolicy{Prepare: config.UpdaterAccessGrant{NetworkRepositories: []string{"orin-firmware"}, WorkspaceWrite: true}}
	fetcher := &Fetcher{}
	fetcher.settings.Store(&settings{access: access})
	launcher := filepath.Join(t.TempDir(), "phase-launcher")
	require.NoError(t, os.WriteFile(launcher, []byte("launcher"), 0o600))

	fake := &recordingPhaseExecutor{readFile: rw.ReadFile}
	coordinator := &AcquisitionCoordinator{
		readiness: &ReadinessManager{}, retention: retention, fetcher: fetcher,
		admission: func(context.Context) *acquisitionReadiness { return ready },
		newRunner: func(*acquisitionReadiness) *phaseRunner {
			return &phaseRunner{
				approval: newPhaseBoundaryApproval(t, "/", rw, binding), retention: retention,
				executor: fake, rw: rw, launcherPath: launcher, qualifiedLauncherDigest: ready.qualification.LauncherDigest,
				selfContainedCheckpoints: true, acquisitionWorkspace: workspaceDir, access: access,
				workspaceCheck: func(string) error { return nil },
				namespaces: func() (executer.PhaseNamespaceIdentity, executer.PhaseNamespaceIdentity, error) {
					var identity executer.PhaseNamespaceIdentity
					return identity, identity, nil
				},
			}
		},
	}

	hold, message := coordinator.Reconcile(t.Context(), target, true)
	require.True(t, hold)
	require.Equal(t, "FirmwareLifecycleUnavailable", message)

	require.Len(t, fake.jobs, 2, "the coordinator should dispatch selection and then acquisition")
	selection, acquisition := fake.jobs[0], fake.jobs[1]
	require.True(t, selection.request.Identity.AcquisitionSelection)
	require.Nil(t, selection.spec.Acquisition)
	require.Nil(t, selection.spec.SourceFD)
	require.False(t, acquisition.request.Identity.AcquisitionSelection)
	require.NotNil(t, acquisition.spec.Acquisition)
	require.NotNil(t, acquisition.spec.SourceFD)
	require.NotEmpty(t, acquisition.request.Identity.SourceIdentityDigest)
	require.NotEmpty(t, acquisition.request.Identity.SelectionInputDigest)
	require.Equal(t, int64(2), acquisition.request.Checkpoint.Revision, "acquisition should continue from the durably selected checkpoint")

	record, err := (phaseRecordStore{dir: cache.firmware, attemptID: pin.AttemptID}).load()
	require.NoError(t, err)
	require.EqualValues(t, 2, record.Dispatches)
	require.NotNil(t, record.Acquisition)
	require.True(t, record.Acquisition.Complete)
	require.Equal(t, int64(3), record.Checkpoint.Revision)
}
