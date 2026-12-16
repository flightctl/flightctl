package firmware

import (
	"encoding/json"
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
			name: "When an artifact has multiple targets it should produce multiple payloads",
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
			Revision: 2,
			Bytes:    []byte(`{"objects":[{"role":"payload","digest":"sha256:cap-digest","path":"abcdef","bytes":1024}]}`),
		},
	}

	manifest := buildAuthInputManifest(qualResult, qualInput, selected, record, "attempt-1", "sha256:sel-digest")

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

	// Round-trip: the manifest should be valid JSON.
	data, err := json.Marshal(manifest)
	require.NoError(t, err)
	var roundtrip AuthInputManifest
	require.NoError(t, json.Unmarshal(data, &roundtrip))
	require.Equal(t, manifest, roundtrip)
}
