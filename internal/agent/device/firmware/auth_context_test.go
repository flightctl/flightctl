package firmware

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/stretchr/testify/require"
)

func ctxDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// buildAuthContextFixture creates a valid phaseRecord with correct input/output
// digest split: acceptedIdentity carries INPUT rev2 digest; Checkpoint.Digest
// is the OUTPUT rev3 content digest = SHA256(Checkpoint.Bytes).
func buildAuthContextFixture(t *testing.T) phaseRecord {
	t.Helper()
	hw0 := uint64(0)
	d1 := ctxDigest([]byte("capsule-1"))
	d2 := ctxDigest([]byte("capsule-2"))
	guid1 := "04030201-0605-0807-090a-0b0c0d0e0f10"
	guid2 := "05040302-0706-0908-0a0b-0c0d0e0f1011"

	pin := &admittedPlatform{
		InstalledBuild: "build-ctx", BoardEvidence: "board-ctx",
		BoardCompatible: []string{"board-compat-1", "board-compat-2"},
		Carrier:         "carrier-ctx", SKU: "sku-ctx",
		VerifierIdentity: "verifier-ctx", Mode: "edk2-fmp-pkcs7-v1",
		QualificationDigest: ctxDigest([]byte("qual")),
		TrustFingerprint:    "trust-fp-ctx",
	}

	authExp := &AuthExpectation{
		Version: authExpectationVersion, Format: "nvidia-orin-selection/v1",
		Rev2Digest: ctxDigest([]byte("rev2")), SelectionDigest: ctxDigest([]byte("selection")),
		AttemptBinding: "attempt-ctx-1", CallID: "call-ctx-1",
		AuthInputDigest: ctxDigest([]byte("auth-input")),
		ExpectedDigests: map[string]ExpectedPayloadSet{
			d1: {Payloads: []ExpectedPayload{{
				Component: "bootloader", TargetGUID: guid1,
				UpdateImageIndex: 0, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.0",
			}}},
			d2: {Payloads: []ExpectedPayload{{
				Component: "system", TargetGUID: guid2,
				UpdateImageIndex: 0, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.0",
			}}},
		},
		AdmittedPlatform: pin,
	}

	receipt := &AuthReceipt{
		AttemptID: "attempt-ctx-1", SelectionDigest: ctxDigest([]byte("selection")),
		TrustContentFingerprint: "trust-fp-ctx", QualificationDigest: ctxDigest([]byte("qual")),
		InstalledBuild: "build-ctx", BoardEvidence: "board-ctx",
		VerifierIdentity: "verifier-ctx", Mode: "edk2-fmp-pkcs7-v1",
		AnchorFingerprints: []string{"anchor-fp"}, SignerFingerprints: []string{"signer-fp"},
		CapsulesByDigest: map[string]ReceiptPayloadSet{
			d1: {Payloads: []ReceiptPayload{{
				Component: "bootloader", TargetGUID: guid1,
				UpdateImageIndex: 0, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.0",
			}}},
			d2: {Payloads: []ReceiptPayload{{
				Component: "system", TargetGUID: guid2,
				UpdateImageIndex: 0, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.0",
			}}},
		},
	}

	receiptBytes, err := json.Marshal(receipt)
	require.NoError(t, err)
	outputDigest := policy.Hash(receiptBytes) // OUTPUT rev3 digest

	rev3CP := &phaseCheckpoint{
		Format: "nvidia-orin-selection/v1", Revision: 3,
		Bytes: receiptBytes, Digest: outputDigest,
	}
	rev3CPRaw, err := json.Marshal(rev3CP)
	require.NoError(t, err)

	// INPUT identity: carries rev2 input digests, NOT rev3 output.
	inputRev2Digest := ctxDigest([]byte("rev2"))
	identity := phaseIdentity{
		Protocol: 1, Action: phasePrepare, AttemptID: "attempt-ctx-1",
		CallID: "call-ctx-1", Name: "test-updater", Version: "1.0.0",
		DescriptorDigest: ctxDigest([]byte("descriptor")),
		PackageDigest:    ctxDigest([]byte("package")), ManifestDigest: ctxDigest([]byte("manifest")),
		ConfigDigest: ctxDigest([]byte("config")), IntentDigest: ctxDigest([]byte("intent")),
		GrantDigest:     ctxDigest([]byte("grant")),
		AuthInputDigest: ctxDigest([]byte("auth-input")),
		// INPUT rev2 checkpoint identity — not output rev3.
		CheckpointDigest: inputRev2Digest, CheckpointFormat: "nvidia-orin-selection/v1",
		CheckpointRevision: 2, AuthenticatedOperation: true,
	}
	acceptedResult := phaseResult{Identity: identity, Kind: phaseCheckpointResult, Checkpoint: rev3CP}
	acceptedRaw, err := json.Marshal(acceptedResult)
	require.NoError(t, err)

	return phaseRecord{
		Version: phaseRecordVersion, AttemptID: "attempt-ctx-1", Dispatches: 2,
		Binding: phaseBinding(identity), Accepted: acceptedRaw,
		CheckpointRaw: rev3CPRaw, Checkpoint: rev3CP, AuthExpect: authExp,
		acceptedIdentity: identity,
	}
}

func makeAuthCtxStore(t *testing.T, attemptID string) phaseRecordStore {
	t.Helper()
	dir := t.TempDir()
	storeDir := filepath.Join(dir, "store")
	require.NoError(t, os.MkdirAll(storeDir, 0o755))
	rw := fileio.NewReadWriter(
		fileio.NewReader(fileio.WithReaderRootDir(dir)),
		fileio.NewWriter(fileio.WithWriterRootDir(dir)),
	)
	anchor, err := rw.OpenAnchor("store", fileio.DirOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { anchor.Close() })
	return phaseRecordStore{dir: anchor, attemptID: attemptID}
}

func TestBuildExpectedAuthContextValid(t *testing.T) {
	record := buildAuthContextFixture(t)
	ctx := record.buildExpectedAuthContext()
	require.NotNil(t, ctx)
	require.Equal(t, "attempt-ctx-1", ctx.AttemptID())
	require.Equal(t, "call-ctx-1", ctx.CallID())
	require.Equal(t, "build-ctx", ctx.InstalledBuild(), "from pin, not receipt")
	require.Equal(t, "board-ctx", ctx.BoardEvidence(), "from pin, not receipt")
	require.Equal(t, "verifier-ctx", ctx.VerifierIdentity(), "from pin, not receipt")
	require.Len(t, ctx.CapsuleDigests(), 2)
	require.Len(t, ctx.BoardCompatible(), 2)

	// Output checkpoint digest != input rev2 digest.
	receiptBytes, _ := json.Marshal(record.Checkpoint.Bytes)
	_ = receiptBytes
	require.Equal(t, record.Checkpoint.Digest, ctx.CheckpointDigest(), "must be OUTPUT rev3 digest")
	require.NotEqual(t, record.acceptedIdentity.CheckpointDigest, ctx.CheckpointDigest(),
		"output digest must differ from input rev2 digest")
}

func TestBuildExpectedAuthContextNoPin(t *testing.T) {
	record := buildAuthContextFixture(t)
	record.AuthExpect.AdmittedPlatform = nil // legacy, no pin
	require.Nil(t, record.buildExpectedAuthContext(), "nil pin cannot authorize revalidation")
}

func TestBuildExpectedAuthContextWrongOutputDigest(t *testing.T) {
	record := buildAuthContextFixture(t)
	record.Checkpoint.Digest = "sha256:tampered" // output digest doesn't match bytes
	require.Nil(t, record.buildExpectedAuthContext())
}

func TestBuildExpectedAuthContextReceiptBuildMismatch(t *testing.T) {
	record := buildAuthContextFixture(t)
	// Corrupt receipt to have different build than pin.
	receipt := &AuthReceipt{}
	require.NoError(t, json.Unmarshal(record.Checkpoint.Bytes, receipt))
	receipt.InstalledBuild = "different-build"
	raw, _ := json.Marshal(receipt)
	record.Checkpoint.Bytes = raw
	record.Checkpoint.Digest = policy.Hash(raw)
	require.Nil(t, record.buildExpectedAuthContext(), "receipt build != pin build rejects")
}

func TestBuildExpectedAuthContextWrongAttempt(t *testing.T) {
	record := buildAuthContextFixture(t)
	receipt := &AuthReceipt{}
	require.NoError(t, json.Unmarshal(record.Checkpoint.Bytes, receipt))
	receipt.AttemptID = "foreign-attempt"
	raw, _ := json.Marshal(receipt)
	record.Checkpoint.Bytes = raw
	record.Checkpoint.Digest = policy.Hash(raw)
	require.Nil(t, record.buildExpectedAuthContext())
}

func TestLoadAcceptedAuthContextRoundTrip(t *testing.T) {
	record := buildAuthContextFixture(t)
	store := makeAuthCtxStore(t, record.AttemptID)
	require.NoError(t, store.save(record))

	ctx := store.LoadAcceptedAuthContext("attempt-ctx-1")
	require.NotNil(t, ctx)
	require.Equal(t, "attempt-ctx-1", ctx.AttemptID())
	require.Equal(t, "build-ctx", ctx.InstalledBuild())
	require.Equal(t, record.Checkpoint.Digest, ctx.CheckpointDigest())
	require.Nil(t, store.LoadAcceptedAuthContext("other-attempt"))
}

func TestExpectedAuthContextMembership(t *testing.T) {
	record := buildAuthContextFixture(t)
	ctx := record.buildExpectedAuthContext()
	require.NotNil(t, ctx)

	d1 := ctxDigest([]byte("capsule-1"))
	ep1, ok := ctx.ExpectedPayloads(d1)
	require.True(t, ok)
	require.NotNil(t, ep1.Payloads[0].UpdateHardwareInstance)
	require.Equal(t, uint64(0), *ep1.Payloads[0].UpdateHardwareInstance)

	_, ok = ctx.ExpectedPayloads("sha256:nonexistent")
	require.False(t, ok)
}

func TestExpectedAuthContextZeroValueFailsClosed(t *testing.T) {
	var ctx ExpectedAuthContext
	require.Equal(t, "", ctx.AttemptID())
	require.Nil(t, ctx.CapsuleDigests())
	_, ok := ctx.ExpectedPayloads("any")
	require.False(t, ok)
}

func TestExpectedAuthContextDefensiveCopy(t *testing.T) {
	record := buildAuthContextFixture(t)
	ctx := record.buildExpectedAuthContext()
	require.NotNil(t, ctx)

	// Mutating original doesn't affect context.
	record.AuthExpect.AttemptBinding = "tampered"
	require.Equal(t, "attempt-ctx-1", ctx.AttemptID())

	// Returned board compatible is a copy.
	bc := ctx.BoardCompatible()
	require.Len(t, bc, 2)
	bc[0] = "tampered"
	require.NotEqual(t, "tampered", ctx.BoardCompatible()[0])
}

func TestValidateAuthProofPinMismatch(t *testing.T) {
	record := buildAuthContextFixture(t)
	receipt := &AuthReceipt{}
	require.NoError(t, json.Unmarshal(record.Checkpoint.Bytes, receipt))

	t.Run("When receipt verifier mismatches pin it should reject", func(t *testing.T) {
		bad := *receipt
		bad.VerifierIdentity = "wrong-verifier"
		err := validateAuthProof(&bad, record.AuthExpect, record.acceptedIdentity, record.Binding)
		require.Error(t, err)
		require.Contains(t, err.Error(), "verifier identity does not match admitted pin")
	})
	t.Run("When receipt mode mismatches pin it should reject", func(t *testing.T) {
		bad := *receipt
		bad.Mode = "wrong-mode"
		err := validateAuthProof(&bad, record.AuthExpect, record.acceptedIdentity, record.Binding)
		require.Error(t, err)
		require.Contains(t, err.Error(), "verifier mode does not match admitted pin")
	})
	t.Run("When receipt board mismatches pin it should reject", func(t *testing.T) {
		bad := *receipt
		bad.BoardEvidence = "wrong-board"
		err := validateAuthProof(&bad, record.AuthExpect, record.acceptedIdentity, record.Binding)
		require.Error(t, err)
		require.Contains(t, err.Error(), "board evidence does not match admitted pin")
	})
	t.Run("When receipt qualification mismatches pin it should reject", func(t *testing.T) {
		bad := *receipt
		bad.QualificationDigest = "sha256:wrong"
		err := validateAuthProof(&bad, record.AuthExpect, record.acceptedIdentity, record.Binding)
		require.Error(t, err)
		require.Contains(t, err.Error(), "qualification digest does not match admitted pin")
	})
	t.Run("When no pin legacy records pass proof without pin check", func(t *testing.T) {
		legacyExp := *record.AuthExpect
		legacyExp.AdmittedPlatform = nil
		err := validateAuthProof(receipt, &legacyExp, record.acceptedIdentity, record.Binding)
		require.NoError(t, err, "legacy records without pin must still pass proof")
	})
}

// TestDurableAuthContextWithOverlayEvidence exercises the durable binding
// through real store save/reload, complete two-capsule/per-target membership
// including overlay evidence, and fail-closed behavior for missing, extra,
// wrong selection, and wrong board/build.
func TestDurableAuthContextWithOverlayEvidence(t *testing.T) {
	hw0 := uint64(0)
	d1 := ctxDigest([]byte("capsule-1-ov"))
	d2 := ctxDigest([]byte("capsule-2-ov"))
	guid1 := "04030201-0605-0807-090a-0b0c0d0e0f10"
	guid2 := "05040302-0706-0908-0a0b-0c0d0e0f1011"

	pin := &admittedPlatform{
		InstalledBuild: "build-ov", BoardEvidence: "board-ov",
		BoardCompatible: []string{"compat-1"}, Carrier: "carrier-ov", SKU: "sku-ov",
		VerifierIdentity: "verifier-ov", Mode: "edk2-fmp-pkcs7-v1",
		QualificationDigest: ctxDigest([]byte("qual-ov")),
		TrustFingerprint:    "trustfp-ov",
	}

	overlayDigest := ctxDigest([]byte("overlay-member-bytes"))
	expectedOverlays := []ExpectedOverlayBinding{{
		Name: "bpmp-dtb", Component: "bpmp-fw", CapsuleDigest: d2,
		TargetGUID: guid2, UpdateImageIndex: 0, UpdateHardwareInstance: &hw0,
		PayloadRevision: 5, MemberPath: "bpmp-dtb.dtb",
		Format: "signed-container-v1", ExpectedDigest: overlayDigest,
	}}

	authExp := &AuthExpectation{
		Version: authExpectationVersion, Format: "nvidia-orin-selection/v1",
		Rev2Digest: ctxDigest([]byte("rev2-ov")), SelectionDigest: ctxDigest([]byte("sel-ov")),
		AttemptBinding: "attempt-ov", CallID: "call-ov",
		AuthInputDigest: ctxDigest([]byte("ai-ov")),
		ExpectedDigests: map[string]ExpectedPayloadSet{
			d1: {Payloads: []ExpectedPayload{{
				Component: "bootloader", TargetGUID: guid1,
				UpdateImageIndex: 1, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4",
			}}},
			d2: {Payloads: []ExpectedPayload{{
				Component: "bpmp-fw", TargetGUID: guid2,
				UpdateImageIndex: 0, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4",
			}}},
		},
		AdmittedPlatform: pin,
		ExpectedOverlays: expectedOverlays,
	}

	receipt := &AuthReceipt{
		AttemptID: "attempt-ov", SelectionDigest: ctxDigest([]byte("sel-ov")),
		TrustContentFingerprint: "trustfp-ov", QualificationDigest: ctxDigest([]byte("qual-ov")),
		InstalledBuild: "build-ov", BoardEvidence: "board-ov",
		VerifierIdentity: "verifier-ov", Mode: "edk2-fmp-pkcs7-v1",
		AnchorFingerprints: []string{"anchor-fp-ov"}, SignerFingerprints: []string{"signer-fp-ov"},
		CapsulesByDigest: map[string]ReceiptPayloadSet{
			d1: {Payloads: []ReceiptPayload{{
				Component: "bootloader", TargetGUID: guid1,
				UpdateImageIndex: 1, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4",
			}}},
			d2: {Payloads: []ReceiptPayload{{
				Component: "bpmp-fw", TargetGUID: guid2,
				UpdateImageIndex: 0, UpdateHardwareInstance: &hw0, BSPVersion: "36.4.4",
			}}},
		},
		OverlayEvidence: []ReceiptOverlayEvidence{{
			Name: "bpmp-dtb", Component: "bpmp-fw", CapsuleDigest: d2,
			MemberPath: "bpmp-dtb.dtb", SignedRevision: 5, MemberDigest: overlayDigest,
			TargetGUID: guid2, ImageIndex: 0, UpdateHardwareInstance: &hw0,
		}},
	}

	receiptBytes, _ := json.Marshal(receipt)
	outputDigest := policy.Hash(receiptBytes)
	rev3CP := &phaseCheckpoint{
		Format: "nvidia-orin-selection/v1", Revision: 3,
		Bytes: receiptBytes, Digest: outputDigest,
	}
	rev3CPRaw, _ := json.Marshal(rev3CP)

	identity := phaseIdentity{
		Protocol: 1, Action: phasePrepare, AttemptID: "attempt-ov",
		CallID: "call-ov", Name: "test-updater", Version: "1.0.0",
		DescriptorDigest: ctxDigest([]byte("desc")), PackageDigest: ctxDigest([]byte("pkg")),
		ManifestDigest: ctxDigest([]byte("man")), ConfigDigest: ctxDigest([]byte("cfg")),
		IntentDigest: ctxDigest([]byte("intent")), GrantDigest: ctxDigest([]byte("grant")),
		AuthInputDigest:  ctxDigest([]byte("ai-ov")),
		CheckpointDigest: ctxDigest([]byte("rev2-ov")), CheckpointFormat: "nvidia-orin-selection/v1",
		CheckpointRevision: 2, AuthenticatedOperation: true,
	}
	acceptedResult := phaseResult{Identity: identity, Kind: phaseCheckpointResult, Checkpoint: rev3CP}
	acceptedRaw, _ := json.Marshal(acceptedResult)

	record := phaseRecord{
		Version: phaseRecordVersion, AttemptID: "attempt-ov", Dispatches: 2,
		Binding: phaseBinding(identity), Accepted: acceptedRaw,
		CheckpointRaw: rev3CPRaw, Checkpoint: rev3CP, AuthExpect: authExp,
		acceptedIdentity: identity,
	}

	t.Run("When complete receipt with overlay evidence round-trips through store", func(t *testing.T) {
		store := makeAuthCtxStore(t, record.AttemptID)
		require.NoError(t, store.save(record))

		// Reload via production owner path.
		ctx := store.LoadAcceptedAuthContext("attempt-ov")
		require.NotNil(t, ctx)
		require.Equal(t, "attempt-ov", ctx.AttemptID())
		require.Equal(t, "build-ov", ctx.InstalledBuild())
		require.Equal(t, "board-ov", ctx.BoardEvidence())
		require.Equal(t, "carrier-ov", ctx.Carrier())
		require.Equal(t, "sku-ov", ctx.SKU())
		require.Equal(t, "verifier-ov", ctx.VerifierIdentity())
		require.Equal(t, outputDigest, ctx.CheckpointDigest())
		require.NotEqual(t, ctxDigest([]byte("rev2-ov")), ctx.CheckpointDigest(),
			"output rev3 digest must differ from input rev2")

		// Complete capsule set.
		digests := ctx.CapsuleDigests()
		require.Len(t, digests, 2)
		ep1, ok := ctx.ExpectedPayloads(d1)
		require.True(t, ok)
		require.Equal(t, "bootloader", ep1.Payloads[0].Component)
		require.Equal(t, guid1, ep1.Payloads[0].TargetGUID)
		require.Equal(t, uint8(1), ep1.Payloads[0].UpdateImageIndex)
		require.NotNil(t, ep1.Payloads[0].UpdateHardwareInstance)
		require.Equal(t, uint64(0), *ep1.Payloads[0].UpdateHardwareInstance)
		ep2, ok := ctx.ExpectedPayloads(d2)
		require.True(t, ok)
		require.Equal(t, "bpmp-fw", ep2.Payloads[0].Component)
		require.Equal(t, guid2, ep2.Payloads[0].TargetGUID)

		// Overlay evidence preserved.
		ov, ok := ctx.OverlayEvidence("bpmp-dtb")
		require.True(t, ok, "overlay evidence must be preserved through store round-trip")
		require.Equal(t, "bpmp-fw", ov.Component)
		require.Equal(t, d2, ov.CapsuleDigest)
		require.Equal(t, "bpmp-dtb.dtb", ov.MemberPath)
		require.Equal(t, uint32(5), ov.SignedRevision)
		require.Equal(t, overlayDigest, ov.MemberDigest)
		require.Equal(t, guid2, ov.TargetGUID)
		require.Equal(t, uint8(0), ov.ImageIndex)
		require.NotNil(t, ov.UpdateHardwareInstance)
		require.Equal(t, uint64(0), *ov.UpdateHardwareInstance)

		// Expected overlays preserved.
		eov := ctx.ExpectedOverlays()
		require.Len(t, eov, 1)
		require.Equal(t, "bpmp-dtb", eov[0].Name)
		require.Equal(t, overlayDigest, eov[0].ExpectedDigest)

		// Missing overlay evidence must fail.
		_, notFound := ctx.OverlayEvidence("nonexistent")
		require.False(t, notFound)

		// Wrong attempt must return nil.
		require.Nil(t, store.LoadAcceptedAuthContext("wrong-attempt"))
	})

	// copyReceipt returns a deep copy of receipt with independent maps.
	copyReceipt := func() AuthReceipt {
		r := *receipt
		r.CapsulesByDigest = make(map[string]ReceiptPayloadSet, len(receipt.CapsulesByDigest))
		for k, v := range receipt.CapsulesByDigest {
			payloads := make([]ReceiptPayload, len(v.Payloads))
			copy(payloads, v.Payloads)
			r.CapsulesByDigest[k] = ReceiptPayloadSet{Payloads: payloads}
		}
		if receipt.OverlayEvidence != nil {
			r.OverlayEvidence = make([]ReceiptOverlayEvidence, len(receipt.OverlayEvidence))
			copy(r.OverlayEvidence, receipt.OverlayEvidence)
		}
		return r
	}

	t.Run("When receipt is missing capsule set member it should reject", func(t *testing.T) {
		incomplete := copyReceipt()
		delete(incomplete.CapsulesByDigest, d2)
		err := validateAuthProof(&incomplete, authExp, identity, record.Binding)
		require.Error(t, err)
	})

	t.Run("When receipt has extra capsule not in expectation it should reject", func(t *testing.T) {
		extra := copyReceipt()
		extra.CapsulesByDigest[ctxDigest([]byte("extra"))] = ReceiptPayloadSet{
			Payloads: []ReceiptPayload{{Component: "extra", TargetGUID: "x", BSPVersion: "1.0"}},
		}
		err := validateAuthProof(&extra, authExp, identity, record.Binding)
		require.Error(t, err)
	})

	t.Run("When receipt has wrong selection digest it should reject", func(t *testing.T) {
		bad := copyReceipt()
		bad.SelectionDigest = "sha256:wrong"
		err := validateAuthProof(&bad, authExp, identity, record.Binding)
		require.Error(t, err)
		require.Contains(t, err.Error(), "selection digest")
	})

	t.Run("When receipt has wrong board evidence it should reject", func(t *testing.T) {
		bad := copyReceipt()
		bad.BoardEvidence = "wrong-board"
		err := validateAuthProof(&bad, authExp, identity, record.Binding)
		require.Error(t, err)
		require.Contains(t, err.Error(), "board evidence")
	})

	t.Run("When receipt has wrong build it should reject", func(t *testing.T) {
		bad := copyReceipt()
		bad.InstalledBuild = "wrong-build"
		err := validateAuthProof(&bad, authExp, identity, record.Binding)
		require.Error(t, err)
		require.Contains(t, err.Error(), "installed build")
	})

	t.Run("When receipt overlay evidence mismatches expected it should reject", func(t *testing.T) {
		bad := copyReceipt()
		bad.OverlayEvidence = []ReceiptOverlayEvidence{{
			Name: "bpmp-dtb", Component: "bpmp-fw", CapsuleDigest: d2,
			MemberPath: "wrong-path.dtb", SignedRevision: 5, MemberDigest: overlayDigest,
			TargetGUID: guid2, ImageIndex: 0, UpdateHardwareInstance: &hw0,
		}}
		err := validateAuthProof(&bad, authExp, identity, record.Binding)
		require.Error(t, err)
		require.Contains(t, err.Error(), "overlay")
	})

	t.Run("When receipt has missing pin build context rejects", func(t *testing.T) {
		badRecord := record
		badPin := *pin
		badPin.InstalledBuild = ""
		badExp := *authExp
		badExp.AdmittedPlatform = &badPin
		badRecord.AuthExpect = &badExp
		require.Nil(t, badRecord.buildExpectedAuthContext(),
			"empty build in pin must reject")
	})
}
