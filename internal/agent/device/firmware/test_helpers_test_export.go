package firmware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/pkg/executer"
)

// TestNewTrustAnchor creates a TrustAnchor with DER bytes for testing.
// Only available to test consumers; not part of the production API.
func TestNewTrustAnchor(fingerprint string, derBytes []byte) TrustAnchor {
	return TrustAnchor{Fingerprint: fingerprint, derBytes: derBytes}
}

// TestAdmittedPlatform creates an admittedPlatform for testing.
func TestAdmittedPlatform(build, board string, compat []string, carrier, sku, verifier, mode, qualDigest, trustFP string) *admittedPlatform {
	return &admittedPlatform{
		InstalledBuild: build, BoardEvidence: board,
		BoardCompatible: append([]string{}, compat...),
		Carrier:         carrier, SKU: sku,
		VerifierIdentity: verifier, Mode: mode,
		QualificationDigest: qualDigest, TrustFingerprint: trustFP,
	}
}

// TestBuildAuthContext creates an ExpectedAuthContext for testing from
// the given expectation and receipt bytes. This bypasses the phaseRecord
// owner path but validates the same constraints.
func TestBuildAuthContext(exp *AuthExpectation, receiptBytes []byte, cpDigest, verifierID string) *ExpectedAuthContext {
	receipt, err := decodeAuthReceipt(receiptBytes)
	if err != nil {
		return nil
	}
	pin := exp.AdmittedPlatform
	if pin == nil {
		return nil
	}
	expCopy := *exp
	digests := make(map[string]ExpectedPayloadSet, len(exp.ExpectedDigests))
	for k, v := range exp.ExpectedDigests {
		payloads := make([]ExpectedPayload, len(v.Payloads))
		for i, p := range v.Payloads {
			payloads[i] = p
			if p.UpdateHardwareInstance != nil {
				hw := *p.UpdateHardwareInstance
				payloads[i].UpdateHardwareInstance = &hw
			}
		}
		digests[k] = ExpectedPayloadSet{Payloads: payloads}
	}
	expCopy.ExpectedDigests = digests
	expCopy.AdmittedPlatform = nil

	ctx := &ExpectedAuthContext{
		attemptID:        exp.AttemptBinding,
		selectionDigest:  exp.SelectionDigest,
		rev2Digest:       exp.Rev2Digest,
		callID:           exp.CallID,
		authInputDigest:  exp.AuthInputDigest,
		checkpointDigest: cpDigest,
		installedBuild:   pin.InstalledBuild,
		boardEvidence:    pin.BoardEvidence,
		boardCompatible:  append([]string{}, pin.BoardCompatible...),
		carrier:          pin.Carrier,
		sku:              pin.SKU,
		verifierIdentity: verifierID,
		expectation:      &expCopy,
		receipt:          receipt,
	}
	if err := ctx.validate(); err != nil {
		return nil
	}
	return ctx
}

// VerifierModeEDK2FmpPKCS7V1 re-exports the verifier mode constant.
const VerifierModeEDK2FmpPKCS7V1Exported = VerifierModeEDK2FmpPKCS7V1

// TestComputeContentFingerprint computes the canonical trust content fingerprint
// using the same algorithm as the production trust loader.
func TestComputeContentFingerprint(anchors []TrustAnchor, guids, builds []string) string {
	return computeContentFingerprint(anchors, nil, guids, builds)
}

// TestComputeVerifierIdentity computes the canonical verifier identity
// from a single synthetic member using the exact same algorithm as
// observeVerifierIdentityWith in verifier_identity.go.
func TestComputeVerifierIdentity(relPath string, content []byte) string {
	// Hash the member content (same as hashTrustedMember).
	memberHash := sha256.Sum256(content)
	memberHashHex := hex.EncodeToString(memberHash[:])

	// Compute identity: sha256("verifier-identity:" + mode + \0 + path + ":" + hash + \0)
	identity := sha256.New()
	identity.Write([]byte("verifier-identity:"))
	identity.Write([]byte(VerifierModeEDK2FmpPKCS7V1Exported))
	identity.Write([]byte{0})
	identity.Write([]byte(relPath))
	identity.Write([]byte{':'})
	identity.Write([]byte(memberHashHex))
	identity.Write([]byte{0})
	return hex.EncodeToString(identity.Sum(nil))
}

// TestExecuteAndReopenAuthContext dispatches a rev3 receipt through
// real executeRecordedPhase with NVIDIA schema validation, then closes
// and reopens the store via production LoadAcceptedAuthContext.
func TestExecuteAndReopenAuthContext(t testing.TB, authExp *AuthExpectation, receiptBytes []byte) *ExpectedAuthContext {
	root := t.TempDir()
	m, d, req := testProtocolFixture(t, authExp)

	// Phase 1: save rev2-only record (no Accepted).
	store1 := testMakeStoreExport(root, req.Identity.AttemptID)
	cpRaw, _ := json.Marshal(req.Checkpoint)
	record := phaseRecord{
		Version: phaseRecordVersion, AttemptID: req.Identity.AttemptID,
		Dispatches: 2, Binding: phaseBinding(req.Identity),
		Checkpoint: req.Checkpoint, CheckpointRaw: cpRaw,
		Acquisition: &phaseAcquisitionRecord{
			SelectionInputDigest: req.Identity.SelectionInputDigest,
			Repositories:         []string{"artifacts"},
			SourceIdentityDigest: policy.Hash([]byte("source")),
			GrantDigest:          policy.Hash([]byte("grant")), Complete: true,
		},
		AuthExpect: authExp,
	}
	if err := store1.save(record); err != nil {
		t.Fatalf("save rev2 record: %v", err)
	}

	// Phase 2: dispatch through real executeRecordedPhase.
	rev3CP := &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 3,
		Bytes: receiptBytes, Digest: policy.Hash(receiptBytes)}
	validation, err := newPhaseValidationContext(m, d, req, nil)
	if err != nil {
		t.Fatalf("newPhaseValidationContext: %v", err)
	}
	ctx := context.Background()
	job := &testExportJob{result: func() phaseResult {
		return phaseResult{Identity: req.Identity, Kind: phaseCheckpointResult, Checkpoint: rev3CP}
	}}
	got, err := executeRecordedPhase(ctx, store1, &testExportApproval{}, job, validation, 3)
	if err != nil {
		t.Fatalf("executeRecordedPhase: %v", err)
	}
	if got.Kind != phaseCheckpointResult || got.Checkpoint.Revision != 3 {
		t.Fatalf("unexpected result: kind=%v rev=%d", got.Kind, got.Checkpoint.Revision)
	}
	store1.dir.Close()

	// Phase 3: reopen through production owner API.
	store2 := testMakeStoreExport(root, req.Identity.AttemptID)
	result := store2.LoadAcceptedAuthContext(req.Identity.AttemptID)
	store2.dir.Close()
	return result
}

// TestReopenMutatedRecord copies the runner-produced durable record from
// the original store to a separate temp store, changes exactly
// AuthExpect.SelectionDigest to a different valid digest (one semantic
// field), and returns (goodCtx, nilCtx). The unmodified original must
// reopen; the mutated copy must not. No configurable mutation surface.
func TestReopenMutatedRecord(t testing.TB, authExp *AuthExpectation, receiptBytes []byte) (good *ExpectedAuthContext, bad *ExpectedAuthContext) {
	root := t.TempDir()
	m, d, req := testProtocolFixture(t, authExp)
	attemptID := req.Identity.AttemptID

	// Save and dispatch exactly as TestExecuteAndReopenAuthContext.
	store1 := testMakeStoreExport(root, attemptID)
	cpRaw, _ := json.Marshal(req.Checkpoint)
	record := phaseRecord{
		Version: phaseRecordVersion, AttemptID: attemptID,
		Dispatches: 2, Binding: phaseBinding(req.Identity),
		Checkpoint: req.Checkpoint, CheckpointRaw: cpRaw,
		Acquisition: &phaseAcquisitionRecord{
			SelectionInputDigest: req.Identity.SelectionInputDigest,
			Repositories:         []string{"artifacts"},
			SourceIdentityDigest: policy.Hash([]byte("source")),
			GrantDigest:          policy.Hash([]byte("grant")), Complete: true,
		},
		AuthExpect: authExp,
	}
	if err := store1.save(record); err != nil {
		t.Fatalf("save rev2: %v", err)
	}
	rev3CP := &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 3,
		Bytes: receiptBytes, Digest: policy.Hash(receiptBytes)}
	validation, err := newPhaseValidationContext(m, d, req, nil)
	if err != nil {
		t.Fatalf("newPhaseValidationContext: %v", err)
	}
	job := &testExportJob{result: func() phaseResult {
		return phaseResult{Identity: req.Identity, Kind: phaseCheckpointResult, Checkpoint: rev3CP}
	}}
	if _, err := executeRecordedPhase(context.Background(), store1, &testExportApproval{}, job, validation, 3); err != nil {
		t.Fatalf("executeRecordedPhase: %v", err)
	}
	store1.dir.Close()

	// Read the persisted record file bytes.
	fname := testRecordFileName(attemptID)
	origBytes, err := os.ReadFile(filepath.Join(root, fname))
	if err != nil {
		t.Fatalf("read persisted record: %v", err)
	}

	// Reopen unmodified original — must succeed.
	goodStore := testMakeStoreExport(root, attemptID)
	good = goodStore.LoadAcceptedAuthContext(attemptID)
	goodStore.dir.Close()
	if good == nil {
		t.Fatalf("unmodified record must reopen")
	}

	// Copy to separate temp store; verify copy reopens before mutation.
	badRoot := t.TempDir()
	copyPath := filepath.Join(badRoot, fname)
	if err := os.WriteFile(copyPath, origBytes, 0o600); err != nil {
		t.Fatalf("copy record: %v", err)
	}
	copyStore := testMakeStoreExport(badRoot, attemptID)
	copyCtx := copyStore.LoadAcceptedAuthContext(attemptID)
	copyStore.dir.Close()
	if copyCtx == nil {
		t.Fatalf("unmodified copy must reopen before mutation")
	}

	// Mutate exactly AuthExpect.SelectionDigest in the copy.
	testMutateSelectionDigest(t, copyPath)

	// Verify only the selection digest changed, no other parsed fields.
	mutatedBytes, err := os.ReadFile(copyPath)
	if err != nil {
		t.Fatalf("read mutated copy: %v", err)
	}
	var origParsed, mutParsed map[string]json.RawMessage
	if err := json.Unmarshal(origBytes, &origParsed); err != nil {
		t.Fatalf("parse original: %v", err)
	}
	if err := json.Unmarshal(mutatedBytes, &mutParsed); err != nil {
		t.Fatalf("parse mutated: %v", err)
	}
	for k, v := range origParsed {
		if k == "authExpectation" {
			continue // the mutated field is inside this object
		}
		if string(v) != string(mutParsed[k]) {
			t.Fatalf("field %q changed unexpectedly in mutated copy", k)
		}
	}

	// Reopen mutated copy — must fail.
	badStore := testMakeStoreExport(badRoot, attemptID)
	bad = badStore.LoadAcceptedAuthContext(attemptID)
	badStore.dir.Close()
	return good, bad
}

func testRecordFileName(attemptID string) string {
	digest := sha256.Sum256([]byte(attemptID))
	return phaseRecordPrefix + hex.EncodeToString(digest[:]) + ".json"
}

// testMutateSelectionDigest reads the persisted record JSON, changes
// AuthExpect.SelectionDigest to a different valid digest, and writes back.
func testMutateSelectionDigest(t testing.TB, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read for mutation: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	var authExpRaw map[string]json.RawMessage
	if err := json.Unmarshal(raw["authExpectation"], &authExpRaw); err != nil {
		t.Fatalf("unmarshal authExpectation: %v", err)
	}
	// Change to a different syntactically valid digest.
	newDigest := policy.Hash([]byte("mutated-selection-for-negative-test"))
	authExpRaw["selectionDigest"], _ = json.Marshal(newDigest)
	raw["authExpectation"], _ = json.Marshal(authExpRaw)
	out, _ := json.Marshal(raw)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("write mutated record: %v", err)
	}
}

func testProtocolFixture(t testing.TB, authExp *AuthExpectation) (*Manifest, *policy.ReleaseDescriptor, phaseRequest) {
	sf := func(data string) policy.SchemaDocument {
		return policy.SchemaDocument{Digest: policy.Hash([]byte(data)), Bytes: data}
	}
	objectSchema := sf(`{"type":"object"}`)
	configSchema := sf(`{"type":"object","required":["value"],"additionalProperties":false,"properties":{"value":{"type":"number"}}}`)
	// Load real NVIDIA schemas — explicit error, no generic fallback.
	checkpointSchema := testLoadNVIDIASchema(t, "checkpoint.json")
	realRequestSchema := testLoadNVIDIASchema(t, "request.json")
	realResultSchema := testLoadNVIDIASchema(t, "result.json")

	d := &policy.ReleaseDescriptor{
		Name: "test-updater", Version: "1.0.0", Protocol: SupportedProtocol,
		PackageDigest: policy.Hash([]byte("package")),
		Schemas: policy.SchemaBundle{
			Request: realRequestSchema, Result: realResultSchema, Observation: objectSchema,
			Config: configSchema, Checkpoint: checkpointSchema,
		},
		Limits: policy.ExecutionLimits{
			MaxRequestBytes: 4096, MaxResultBytes: 16384, MaxCheckpointBytes: 8192,
			MaxStderrBytes: 256, MaxScratchBytes: 4096, MaxMemoryBytes: 1 << 20,
			MaxProcesses: 4, MaxInvocationSeconds: 5, MaxCycles: 2, MaxReboots: 1, MaxAttempts: 2,
		},
		AuthenticationContinuation: true,
	}
	m := &Manifest{Name: d.Name, Version: d.Version, Protocol: d.Protocol,
		Schemas: ManifestSchemas{
			Config: configSchema.Digest, Checkpoint: checkpointSchema.Digest,
			Observation: objectSchema.Digest, Request: realRequestSchema.Digest, Result: realResultSchema.Digest,
		},
	}
	cfg := []byte(`{"value":1.25}`)
	// Shared rev2 input bytes — same slice used for request, record and
	// independently expected Rev2Digest in authExp.
	rev2Bytes := []byte(`{"step": 2}`)
	rev2Digest := policy.Hash(rev2Bytes)
	if authExp.Rev2Digest != "" && authExp.Rev2Digest != rev2Digest {
		t.Fatalf("authExp.Rev2Digest %s does not match fixture rev2 bytes %s", authExp.Rev2Digest, rev2Digest)
	}
	input := &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2,
		Bytes: rev2Bytes, Digest: rev2Digest}
	req := phaseRequest{
		Identity: phaseIdentity{
			Protocol: SupportedProtocol, Action: phasePrepare, AttemptID: authExp.AttemptBinding,
			CallID: authExp.CallID, Cycle: 1,
			Name: d.Name, Version: d.Version, DescriptorDigest: policy.Hash([]byte("descriptor")),
			PackageDigest: d.PackageDigest, ManifestDigest: policy.Hash([]byte("manifest")),
			ConfigDigest: policy.Hash(cfg), IntentDigest: policy.Hash([]byte("intent")),
			GrantDigest:          policy.Hash([]byte("grant")),
			AuthInputDigest:      authExp.AuthInputDigest,
			SelectionInputDigest: authExp.SelectionDigest,
			CheckpointDigest:     input.Digest, CheckpointFormat: input.Format, CheckpointRevision: input.Revision,
			AuthenticatedOperation: true, Schemas: m.Schemas,
		},
		Config: cfg, Checkpoint: input,
	}
	return m, d, req
}

type testExportJob struct {
	result func() phaseResult
	starts int
}

func (j *testExportJob) Start(_ context.Context) error { j.starts++; return nil }
func (j *testExportJob) Wait(_ context.Context) (executer.PhaseExecOutput, error) {
	r := j.result()
	data, _ := json.Marshal(r)
	return executer.PhaseExecOutput{Result: data}, nil
}
func (j *testExportJob) Close() error { return nil }

type testExportApproval struct{}

func (a *testExportApproval) WithApprovedRelease(_ context.Context, _, _, _ string, fn func(policy.Receipt) error) error {
	return fn(policy.Receipt{})
}

func testMakeStoreExport(root, attemptID string) phaseRecordStore {
	rw := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(root)),
		fileio.NewWriter(fileio.WithWriterRootDir(root)),
	)
	anchor, _ := rw.OpenAnchor("/", fileio.DirOptions{Trusted: true})
	return phaseRecordStore{dir: anchor, attemptID: attemptID}
}

// testLoadNVIDIASchema loads a real NVIDIA schema from the repository.
// Uses source-relative path that works from both firmware and nvidia packages.
// Fails the test on error — no generic schema fallback.
func testLoadNVIDIASchema(t testing.TB, name string) policy.SchemaDocument {
	// Try paths relative to known package locations.
	candidates := []string{
		filepath.Join("..", "..", "..", "..", "updaters", "nvidia", "schemas", "v1", name), // from internal/agent/device/firmware
		filepath.Join("schemas", "v1", name),                                               // from updaters/nvidia
	}
	for _, p := range candidates {
		data, err := os.ReadFile(p)
		if err == nil {
			doc := policy.SchemaDocument{Digest: policy.Hash(data), Bytes: string(data)}
			return doc
		}
	}
	t.Fatalf("cannot load NVIDIA schema %s from any candidate path", name)
	return policy.SchemaDocument{}
}

var _ = policy.Hash // suppress unused import
