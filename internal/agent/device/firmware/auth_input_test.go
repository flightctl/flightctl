package firmware

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBuildExpectedDigests(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sel     []selectedArtifactSummary
		targets []SelectedTarget
		wantErr bool
		check   func(*testing.T, map[string]ExpectedPayloadSet)
	}{
		{
			name:    "When no selected artifacts it should return an error",
			sel:     nil,
			targets: nil,
			wantErr: true,
		},
		{
			name:    "When selected artifact has empty digest it should return an error",
			sel:     []selectedArtifactSummary{{Component: "bl", ResourceGUID: "guid-1"}},
			targets: []SelectedTarget{{TargetGUID: "guid-1", UpdateImageIndex: 0}},
			wantErr: true,
		},
		{
			name:    "When no qualified target matches it should return an error",
			sel:     []selectedArtifactSummary{{Component: "bl", ResourceGUID: "guid-1", Digest: "sha256:aaa", Version: "1.0"}},
			targets: []SelectedTarget{{TargetGUID: "guid-other", UpdateImageIndex: 0}},
			wantErr: true,
		},
		{
			name:    "When a single artifact matches a single target it should produce one entry",
			sel:     []selectedArtifactSummary{{Component: "bootloader", ResourceGUID: "guid-1", Digest: "sha256:abc123", Version: "36.4.0"}},
			targets: []SelectedTarget{{TargetGUID: "guid-1", UpdateImageIndex: 0}},
			check: func(t *testing.T, result map[string]ExpectedPayloadSet) {
				require.Len(t, result, 1)
				ps, ok := result["sha256:abc123"]
				require.True(t, ok)
				require.Len(t, ps.Payloads, 1)
				require.Equal(t, "bootloader", ps.Payloads[0].Component)
				require.Equal(t, "guid-1", ps.Payloads[0].TargetGUID)
				require.Equal(t, "36.4.0", ps.Payloads[0].BSPVersion)
			},
		},
		{
			name: "When an artifact has unique approved capsule target it should produce multiple payloads",
			sel:  []selectedArtifactSummary{{Component: "bl", ResourceGUID: "guid-1", Digest: "sha256:aaa", Version: "1.0"}},
			targets: []SelectedTarget{
				{TargetGUID: "guid-1", UpdateImageIndex: 0},
				{TargetGUID: "guid-1", UpdateImageIndex: 1},
			},
			check: func(t *testing.T, result map[string]ExpectedPayloadSet) {
				require.Len(t, result, 1)
				ps := result["sha256:aaa"]
				require.Len(t, ps.Payloads, 2)
				require.Equal(t, uint8(0), ps.Payloads[0].UpdateImageIndex)
				require.Equal(t, uint8(1), ps.Payloads[1].UpdateImageIndex)
			},
		},
		{
			name: "When duplicate digest exists it should return an error",
			sel: []selectedArtifactSummary{
				{Component: "a", ResourceGUID: "g1", Digest: "sha256:dup", Version: "1.0"},
				{Component: "b", ResourceGUID: "g2", Digest: "sha256:dup", Version: "2.0"},
			},
			targets: []SelectedTarget{
				{TargetGUID: "g1", UpdateImageIndex: 0},
				{TargetGUID: "g2", UpdateImageIndex: 0},
			},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := buildExpectedDigests(tc.sel, tc.targets)
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			if tc.check != nil {
				tc.check(t, result)
			}
		})
	}
}

func TestBuildAuthInputManifest(t *testing.T) {
	qualResult := &AuthQualificationResult{
		Approval: &ValidatedApproval{
			Binding: QualificationBinding{
				AnchorFingerprints: []string{"fp-anchor-1", "fp-anchor-2"},
			},
		},
		Policy: &TrustPolicy{
			ID:                 "policy-1",
			Profile:            "test-profile",
			Revision:           3,
			ContentFingerprint: "trust-fp-hex",
			DeniedCerts: []CertFingerprint{
				{Fingerprint: "denied-1"},
				{Fingerprint: "denied-2"},
			},
		},
		QualificationDigest: "sha256:qual-digest",
	}
	qualInput := AuthQualificationInput{
		ExpectedRole:     "edk2-fmp-pkcs7-v1",
		VerifierIdentity: "verifier-id-hex",
		CurrentBootID:    "test-boot-id-abc",
		Observed: InstalledIdentityObservation{
			Build:           "build-123",
			BoardCompatible: []string{"nvidia,p3737-0000+p3701-0000", "nvidia,p3737-0000"},
			Carrier:         "carrier-board",
			SKU:             "sku-001",
		},
		SelectedTargets: []SelectedTarget{
			{TargetGUID: "guid-1", UpdateImageIndex: 0},
		},
	}
	selected := []selectedArtifactSummary{
		{Component: "bootloader", ResourceGUID: "guid-1", Digest: "sha256:cap-digest", Version: "36.4.0"},
	}
	record := phaseRecord{
		Checkpoint: &phaseCheckpoint{
			Format:   "nvidia-orin-selection/v1",
			Revision: 2,
			Bytes: []byte(`{"artifacts":[{"kind":"component","name":"bootloader","resourceGUID":"guid-1","digest":"sha256:cap-digest","version":"36.4.0"}],` +
				`"objects":[{"role":"payload","digest":"sha256:cap-digest","path":"abcdef","bytes":1024}]}`),
		},
	}

	manifest, err := buildAuthInputManifest(qualResult, qualInput, selected, record, "attempt-1", "sha256:sel-digest")
	require.NoError(t, err)

	require.Equal(t, 1, manifest.Version)
	require.Equal(t, "edk2-fmp-pkcs7-v1", manifest.Mode)
	require.Equal(t, "attempt-1", manifest.AttemptID)
	require.Equal(t, "sha256:sel-digest", manifest.SelectionDigest)
	require.Equal(t, "sha256:qual-digest", manifest.QualificationDigest)
	require.Equal(t, "verifier-id-hex", manifest.VerifierIdentity)
	require.Equal(t, "build-123", manifest.InstalledBuild)
	require.Equal(t, "carrier-board", manifest.BoardEvidence)
	require.Equal(t, []string{"nvidia,p3737-0000+p3701-0000", "nvidia,p3737-0000"}, manifest.BoardCompatible)
	require.Equal(t, "carrier-board", manifest.Carrier)
	require.Equal(t, "sku-001", manifest.SKU)
	require.Equal(t, "test-boot-id-abc", manifest.BootID)
	require.Equal(t, "test-profile", manifest.Profile)
	require.Equal(t, "policy-1", manifest.PolicyID)
	require.Equal(t, int64(3), manifest.PolicyRevision)
	require.Equal(t, "trust-fp-hex", manifest.TrustFingerprint)
	require.Equal(t, []string{"fp-anchor-1", "fp-anchor-2"}, manifest.AnchorFingerprints)
	require.Equal(t, []string{"denied-1", "denied-2"}, manifest.DeniedFingerprints)
	require.Len(t, manifest.Artifacts, 1)
	art := manifest.Artifacts[0]
	require.Equal(t, "bootloader", art.Component)
	require.Equal(t, "sha256:cap-digest", art.Digest)
	// Path should be canonical staged name: <hexDigest>.cap, not the workspace path.
	require.Equal(t, "cap-digest.cap", art.Path)
	require.Equal(t, int64(1024), art.Bytes)
	require.Len(t, art.Targets, 1)
	require.Equal(t, "guid-1", art.Targets[0].TargetGUID)
	require.Equal(t, "36.4.0", art.Targets[0].BSPVersion)

	// No overlay locators → no overlay requirements.
	require.Empty(t, manifest.OverlayRequirements, "no overlay locators should produce no requirements")

	// Round-trip: the manifest should be valid JSON.
	data, err := json.Marshal(manifest)
	require.NoError(t, err)
	var roundtrip AuthInputManifest
	require.NoError(t, json.Unmarshal(data, &roundtrip))
	require.Equal(t, manifest, roundtrip)
}

func TestBuildAuthInputManifestCheckpointGuard(t *testing.T) {
	minQual := &AuthQualificationResult{
		Approval: &ValidatedApproval{Binding: QualificationBinding{AnchorFingerprints: []string{"fp"}}},
		Policy:   &TrustPolicy{ID: "p", Profile: "test", Revision: 1, ContentFingerprint: "fp"},
	}
	minInput := AuthQualificationInput{
		ExpectedRole: "edk2-fmp-pkcs7-v1", VerifierIdentity: "v",
		CurrentBootID: "boot", Observed: InstalledIdentityObservation{Build: "b"},
		SelectedTargets: []SelectedTarget{{TargetGUID: "g", UpdateImageIndex: 0}},
	}
	minSel := []selectedArtifactSummary{{Component: "c", ResourceGUID: "g", Digest: "sha256:d", Version: "1"}}

	t.Run("When checkpoint is nil with zero locators it should return typed trust error", func(t *testing.T) {
		record := phaseRecord{Checkpoint: nil}
		_, err := buildAuthInputManifest(minQual, minInput, minSel, record, "a", "sha256:s")
		require.Error(t, err)
		var fe *FetchError
		require.ErrorAs(t, err, &fe, "must be typed FetchError")
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
		require.Contains(t, err.Error(), "accepted revision 2 checkpoint")
	})

	t.Run("When checkpoint has wrong format with zero locators it should return typed trust error", func(t *testing.T) {
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "wrong", Revision: 2, Bytes: []byte(`{}`)}}
		_, err := buildAuthInputManifest(minQual, minInput, minSel, record, "a", "sha256:s")
		require.Error(t, err)
		var fe *FetchError
		require.ErrorAs(t, err, &fe)
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})

	t.Run("When valid rev2 checkpoint has no overlay rows it should succeed with empty requirements", func(t *testing.T) {
		rev2 := `{"artifacts":[{"kind":"component","name":"c","resourceGUID":"g"}],"objects":[]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		manifest, err := buildAuthInputManifest(minQual, minInput, minSel, record, "a", "sha256:s")
		require.NoError(t, err)
		require.Empty(t, manifest.OverlayRequirements)
	})
}

func TestBuildAuthInputManifestWithOverlays(t *testing.T) {
	baseQual := func(locators []QualifiedOverlayLocator, targets []QualifiedTargetMapping) *AuthQualificationResult {
		if targets == nil {
			targets = []QualifiedTargetMapping{{TargetGUID: "guid-sys", UpdateImageIndex: 0, RawVersion: 100, BSPVersion: "1.0"}}
		}
		return &AuthQualificationResult{
			Approval: &ValidatedApproval{Binding: QualificationBinding{
				AnchorFingerprints: []string{"fp-1"},
				TargetMappings:     targets,
				OverlayLocators:    locators,
			}},
			Policy:              &TrustPolicy{ID: "p1", Profile: "test", Revision: 1, ContentFingerprint: "fp"},
			QualificationDigest: "sha256:qd",
		}
	}
	baseInput := AuthQualificationInput{
		ExpectedRole: "edk2-fmp-pkcs7-v1", VerifierIdentity: "v1",
		CurrentBootID: "boot1", Observed: InstalledIdentityObservation{Build: "b1", Carrier: "c1", SKU: "s1"},
		SelectedTargets: []SelectedTarget{{TargetGUID: "guid-sys", UpdateImageIndex: 0}},
	}
	sysDigest := "sha256:" + strings.Repeat("b", 64)
	baseSel := []selectedArtifactSummary{
		{Component: "system", ResourceGUID: "guid-sys", Digest: sysDigest, Version: "1.0"},
	}

	t.Run("When embedded overlay has complete approved locator it should populate full binding", func(t *testing.T) {
		hw := uint64(0)
		idx := uint8(0)
		locators := []QualifiedOverlayLocator{{
			Name: "carrier", Component: "system", Format: "dtbo", MemberPath: "overlay/carrier.dtbo",
			CapsuleDigest: sysDigest, TargetGUID: "guid-sys", UpdateImageIndex: &idx,
			UpdateHardwareInstance: &hw, PayloadRevision: ptrU32(100),
			ExpectedDigest: "sha256:" + strings.Repeat("a", 64),
		}}
		targets := []QualifiedTargetMapping{{
			TargetGUID: "guid-sys", UpdateImageIndex: 0, UpdateHardwareInstance: &hw,
			RawVersion: 100, BSPVersion: "1.0",
		}}
		input := baseInput
		input.SelectedTargets = []SelectedTarget{{TargetGUID: "guid-sys", UpdateImageIndex: 0, UpdateHardwareInstance: &hw}}
		rev2 := `{"artifacts":[{"kind":"component","name":"system","version":"1.0","digest":"` + sysDigest + `","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"carrier","resourceGUID":"guid-sys"}` +
			`],"objects":[{"role":"payload","digest":"` + sysDigest + `","path":"abc","bytes":100}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		manifest, err := buildAuthInputManifest(baseQual(locators, targets), input, baseSel, record, "a1", "sha256:sd")
		require.NoError(t, err)
		require.Len(t, manifest.OverlayRequirements, 1)
		ov := manifest.OverlayRequirements[0]
		require.Equal(t, "carrier", ov.Name)
		require.Equal(t, "system", ov.Component)
		require.Equal(t, sysDigest, ov.CapsuleDigest)
		require.Equal(t, "guid-sys", ov.TargetGUID)
		require.Equal(t, uint8(0), ov.UpdateImageIndex)
		require.NotNil(t, ov.UpdateHardwareInstance, "nil vs zero must be preserved")
		require.Equal(t, uint64(0), *ov.UpdateHardwareInstance)
		require.Equal(t, uint32(100), ov.PayloadRevision)
		require.Equal(t, "overlay/carrier.dtbo", ov.MemberPath)
		require.Equal(t, "dtbo", ov.Format)
		require.Equal(t, "sha256:"+strings.Repeat("a", 64), ov.ExpectedDigest)
	})

	t.Run("When embedded overlay has unmapped or unapproved it should return typed error", func(t *testing.T) {
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"carrier","resourceGUID":"guid-sys"}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		_, err := buildAuthInputManifest(baseQual(nil, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "unmapped or unapproved")
	})

	t.Run("When overlay has no GUID and no transport pair it should return typed error", func(t *testing.T) {
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"orphan"}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		_, err := buildAuthInputManifest(baseQual(nil, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "unmapped or unapproved")
	})

	t.Run("When overlay has incomplete transport pair it should return typed error", func(t *testing.T) {
		// Only artifact, no signature — needs at least one locator to trigger overlay processing
		dummyLocators := []QualifiedOverlayLocator{{Name: "partial", Component: "system", Format: "dtbo"}}
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"partial","artifact":{"source":{"type":"http","repository":"r","suffix":"s"},"digest":"sha256:d"}}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		_, err := buildAuthInputManifest(baseQual(dummyLocators, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid external overlay transport pair")
	})

	t.Run("When overlay has valid external pair it should not add requirement", func(t *testing.T) {
		validDigest := "sha256:" + strings.Repeat("a", 64)
		sigDigest := "sha256:" + strings.Repeat("b", 64)
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"ext","artifact":{"source":{"type":"http","repository":"r","suffix":"s"},"digest":"` + validDigest + `"},` +
			`"signature":{"source":{"type":"http","repository":"r","suffix":"s.sig"},"digest":"` + sigDigest + `"}}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		manifest, err := buildAuthInputManifest(baseQual(nil, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.NoError(t, err)
		require.Empty(t, manifest.OverlayRequirements, "external overlays excluded from requirements")
	})

	t.Run("When overlay has blank or duplicate it should return typed error", func(t *testing.T) {
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"","resourceGUID":"guid-sys"}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		_, err := buildAuthInputManifest(baseQual(nil, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "blank or duplicate")
	})

	t.Run("When overlay names are duplicated it should return typed error", func(t *testing.T) {
		locators := []QualifiedOverlayLocator{{
			Name: "dup", Component: "system", Format: "dtbo", MemberPath: "a",
			PayloadRevision: ptrU32(1), ExpectedDigest: "sha256:d",
		}}
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"dup","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"dup","resourceGUID":"guid-sys"}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		_, err := buildAuthInputManifest(baseQual(locators, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "unmapped or unapproved")
	})

	t.Run("When two distinct embedded overlays share one capsule it should produce both requirements", func(t *testing.T) {
		idx := uint8(0)
		locators := []QualifiedOverlayLocator{
			{Name: "carrier", Component: "system", Format: "dtbo", MemberPath: "carrier.dtbo",
				CapsuleDigest: sysDigest, TargetGUID: "guid-sys", UpdateImageIndex: &idx,
				PayloadRevision: ptrU32(100), ExpectedDigest: "sha256:" + strings.Repeat("c", 64)},
			{Name: "board", Component: "system", Format: "dtbo", MemberPath: "board.dtbo",
				CapsuleDigest: sysDigest, TargetGUID: "guid-sys", UpdateImageIndex: &idx,
				PayloadRevision: ptrU32(100), ExpectedDigest: "sha256:" + strings.Repeat("d", 64)},
		}
		rev2 := `{"artifacts":[{"kind":"component","name":"system","version":"1.0","digest":"` + sysDigest + `","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"carrier","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"board","resourceGUID":"guid-sys"}` +
			`],"objects":[{"role":"payload","digest":"` + sysDigest + `","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		manifest, err := buildAuthInputManifest(baseQual(locators, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.NoError(t, err)
		require.Len(t, manifest.OverlayRequirements, 2)
		names := map[string]bool{manifest.OverlayRequirements[0].Name: true, manifest.OverlayRequirements[1].Name: true}
		require.True(t, names["carrier"] && names["board"])
	})

	t.Run("When no overlays in rev2 it should produce no requirements", func(t *testing.T) {
		rev2 := `{"artifacts":[{"kind":"component","name":"system","version":"1.0","digest":"sha256:sys-digest","resourceGUID":"guid-sys"}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		manifest, err := buildAuthInputManifest(baseQual(nil, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.NoError(t, err)
		require.Empty(t, manifest.OverlayRequirements)
	})

	t.Run("When locator component unmapped or unapprovedes overlay GUID it should return typed error", func(t *testing.T) {
		locators := []QualifiedOverlayLocator{{
			Name: "carrier", Component: "other", Format: "dtbo", MemberPath: "a",
			PayloadRevision: ptrU32(1), ExpectedDigest: "sha256:d",
		}}
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"carrier","resourceGUID":"guid-sys"}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		_, err := buildAuthInputManifest(baseQual(locators, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "unmapped or unapproved")
	})

	t.Run("When duplicate approved locator names it should return typed error", func(t *testing.T) {
		locators := []QualifiedOverlayLocator{
			{Name: "carrier", Component: "system", Format: "dtbo", MemberPath: "a", PayloadRevision: ptrU32(1), ExpectedDigest: "sha256:d"},
			{Name: "carrier", Component: "system", Format: "dtbo", MemberPath: "b", PayloadRevision: ptrU32(2), ExpectedDigest: "sha256:e"},
		}
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"carrier","resourceGUID":"guid-sys"}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		_, err := buildAuthInputManifest(baseQual(locators, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "unmapped or unapproved")
	})

	t.Run("When external overlay has GUID it should return typed error", func(t *testing.T) {
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"bad","resourceGUID":"guid-sys",` +
			`"artifact":{"source":{"type":"http","repository":"r","suffix":"s"},"digest":"sha256:d"},` +
			`"signature":{"source":{"type":"http","repository":"r","suffix":"s.sig"},"digest":"sha256:ds"}}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		_, err := buildAuthInputManifest(baseQual(nil, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid external overlay transport pair")
	})

	t.Run("When external pair has invalid artifact descriptor it should return typed error", func(t *testing.T) {
		// Source.Suffix contains ".." which is rejected by validOverlayArtifactDescriptor.
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys"},` +
			`{"kind":"overlay","name":"bad-ext",` +
			`"artifact":{"source":{"type":"http","repository":"r","suffix":"foo/../bar"},"digest":"sha256:` + strings.Repeat("a", 64) + `"},` +
			`"signature":{"source":{"type":"http","repository":"r","suffix":"s.sig"},"digest":"sha256:` + strings.Repeat("b", 64) + `"}}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		_, err := buildAuthInputManifest(baseQual(nil, nil), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "invalid external overlay transport pair")
	})

	t.Run("When same-GUID targets differ by hardware instance nil vs explicit 0 it should reject multiple", func(t *testing.T) {
		hw0 := uint64(0)
		locators := []QualifiedOverlayLocator{{
			Name: "dtbo-carrier", Component: "system", Format: "test-dtbo",
			MemberPath: "carrier.dtbo", PayloadRevision: ptrU32(100), ExpectedDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		}}
		// Two targets on the same GUID with matching BSP: nil vs explicit-0 hardware instance.
		targets := []QualifiedTargetMapping{
			{TargetGUID: "guid-sys", UpdateImageIndex: 0, UpdateHardwareInstance: nil, RawVersion: 100, BSPVersion: "1.0"},
			{TargetGUID: "guid-sys", UpdateImageIndex: 1, UpdateHardwareInstance: &hw0, RawVersion: 100, BSPVersion: "1.0"},
		}
		rev2 := `{"artifacts":[{"kind":"component","name":"system","resourceGUID":"guid-sys","version":"1.0"},` +
			`{"kind":"overlay","name":"dtbo-carrier","resourceGUID":"guid-sys"}` +
			`],"objects":[{"role":"payload","digest":"sha256:sys-digest","path":"a","bytes":10}]}`
		record := phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: []byte(rev2)}}
		// Multiple targets match the same GUID with same BSP → rejected.
		_, err := buildAuthInputManifest(baseQual(locators, targets), baseInput, baseSel, record, "a1", "sha256:sd")
		require.Error(t, err)
		require.Contains(t, err.Error(), "unmapped or unapproved")
	})
}

func ptrU32(v uint32) *uint32 { return &v }
