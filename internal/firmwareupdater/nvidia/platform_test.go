package nvidia_test

import (
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/firmwareupdater/nvidia"
	"github.com/stretchr/testify/require"
)

func TestParseVersion(t *testing.T) {
	for _, raw := range []string{"36.4", "36.4.1.2", "+36.4.1", "36..1", "36.4.1-dev", "36.4.4294967296"} {
		t.Run(raw, func(t *testing.T) {
			_, err := nvidia.ParseVersion(raw)
			require.Error(t, err)
		})
	}
	old, err := nvidia.ParseVersion("36.4.9")
	require.NoError(t, err)
	newer, err := nvidia.ParseVersion("36.4.10")
	require.NoError(t, err)
	require.Negative(t, old.Compare(newer))
}

func TestResolvePlatform(t *testing.T) {
	const guid = "d1430cf6-c2c0-4634-b194-fde4368bfb21"
	const otherGUID = "e1430cf6-c2c0-4634-b194-fde4368bfb22"
	for _, tc := range []struct {
		name      string
		edit      func(*nvidia.Profile, *nvidia.PlatformEvidence)
		wantError string
	}{
		{name: "When evidence matches it should resolve the resource"},
		{name: "When evidence includes an unrelated ESRT resource it should ignore it", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.ESRT = append(e.ESRT, nvidia.ESRTResource{GUID: otherGUID, Current: 1, Floor: 1})
		}},
		{name: "When verified overlay evidence matches it should retain the active identity", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.VerifiedOverlays = []nvidia.IncludedOverlay{{Name: "carrier", Digest: "sha256:" + strings.Repeat("a", 64)}}
		}},
		{name: "When a denied version is qualified it should record the restriction", edit: func(p *nvidia.Profile, _ *nvidia.PlatformEvidence) {
			mapping := p.Resources[guid]
			mapping.DeniedVersions = []string{"36.4.8"}
			p.Resources[guid] = mapping
		}},
		{name: "When platform identity is incomplete it should reject", wantError: "FirmwareNotSupported", edit: func(p *nvidia.Profile, _ *nvidia.PlatformEvidence) {
			p.Identity.Module = ""
		}},
		{name: "When the DMI resource GUID is malformed it should reject", wantError: "FirmwareNotSupported", edit: func(p *nvidia.Profile, _ *nvidia.PlatformEvidence) {
			p.DMIResourceGUID = "not-a-guid"
		}},
		{name: "When the DMI resource has no profile mapping it should reject", wantError: "FirmwareNotSupported", edit: func(p *nvidia.Profile, _ *nvidia.PlatformEvidence) {
			p.Resources = map[string]nvidia.ResourceProfile{}
		}},
		{name: "When DMI evidence has no qualified version it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.DMI = "unknown-build"
		}},
		{name: "When ESRT evidence is absent it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.ESRT = nil
		}},
		{name: "When observed ESRT has a malformed GUID it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.ESRT[0].GUID = "not-a-guid"
		}},
		{name: "When an observed ESRT GUID is nil it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.ESRT[0].GUID = "00000000-0000-0000-0000-000000000000"
		}},
		{name: "When GUID is duplicated it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.ESRT = append(e.ESRT, e.ESRT[0])
		}},
		{name: "When DMI disagrees with ESRT it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.ESRT[0].Current = 8
		}},
		{name: "When the current ESRT index is unmapped it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.ESRT[0].Current = 7
		}},
		{name: "When the floor ESRT index is unmapped it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.ESRT[0].Floor = 7
		}},
		{name: "When the floor is newer than installed firmware it should reject", wantError: "EvidenceUnavailable", edit: func(p *nvidia.Profile, e *nvidia.PlatformEvidence) {
			mapping := p.Resources[guid]
			mapping.Versions[10] = "36.4.10"
			p.Resources[guid] = mapping
			e.ESRT[0].Floor = 10
		}},
		{name: "When observed digest syntax is invalid it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.ESRT[0].VerifiedDigest = "raw-digest"
		}},
		{name: "When a denied version is malformed it should reject", wantError: "FirmwareNotSupported", edit: func(p *nvidia.Profile, _ *nvidia.PlatformEvidence) {
			mapping := p.Resources[guid]
			mapping.DeniedVersions = []string{"not-a-version"}
			p.Resources[guid] = mapping
		}},
		{name: "When a configured resource lacks evidence it should reject", wantError: "EvidenceUnavailable", edit: func(p *nvidia.Profile, _ *nvidia.PlatformEvidence) {
			p.Resources[otherGUID] = nvidia.ResourceProfile{Versions: map[uint32]string{1: "1.0.0"}}
		}},
		{name: "When a verified overlay digest is malformed it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			e.VerifiedOverlays = []nvidia.IncludedOverlay{{Name: "carrier", Digest: "raw-digest"}}
		}},
		{name: "When verified overlay evidence repeats a name it should reject", wantError: "EvidenceUnavailable", edit: func(_ *nvidia.Profile, e *nvidia.PlatformEvidence) {
			digest := "sha256:" + strings.Repeat("a", 64)
			e.VerifiedOverlays = []nvidia.IncludedOverlay{{Name: "carrier", Digest: digest}, {Name: "carrier", Digest: digest}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := nvidia.Profile{
				Name: "fixture", DMIResourceGUID: guid, Identity: nvidia.PlatformIdentity{Module: "orin", Carrier: "devkit", SKU: "test", OS: "test-os", BSP: "test-bsp", BootChain: "A"},
				DMIVersions: map[string]string{"test-build": "36.4.9"},
				Resources:   map[string]nvidia.ResourceProfile{guid: {Versions: map[uint32]string{9: "36.4.9", 8: "36.4.8"}}},
			}
			evidence := nvidia.PlatformEvidence{Identity: profile.Identity, DMI: "test-build", ESRT: []nvidia.ESRTResource{{GUID: guid, Current: 9, Floor: 8}}}
			if tc.edit != nil {
				tc.edit(&profile, &evidence)
			}
			platform, err := nvidia.ResolvePlatform(profile, evidence)
			if tc.wantError != "" {
				var selectionErr *nvidia.SelectionError
				require.ErrorAs(t, err, &selectionErr)
				require.Equal(t, tc.wantError, selectionErr.Reason)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "36.4.9", platform.Resources[guid].Installed.String())
			if tc.name == "When a denied version is qualified it should record the restriction" {
				denied, denyErr := nvidia.ParseVersion("36.4.8")
				require.NoError(t, denyErr)
				require.True(t, platform.Resources[guid].Denied[denied])
			}
			if tc.name == "When verified overlay evidence matches it should retain the active identity" {
				require.Equal(t, "sha256:"+strings.Repeat("a", 64), platform.ActiveOverlays["carrier"])
			}
		})
	}
}

func TestSelectionErrorSanitized(t *testing.T) {
	valid := &nvidia.SelectionError{Reason: "NoCompatibleArtifact", Component: "system", Message: "safe detail"}
	require.Equal(t, "system: NoCompatibleArtifact: safe detail", valid.Error())
	require.Equal(t, "system", valid.Sanitized().Component)

	unsafe := &nvidia.SelectionError{Reason: "EvidenceUnavailable", Component: "system/raw-dump", Message: "safe detail"}
	sanitized := unsafe.Sanitized()
	require.Empty(t, sanitized.Component)
	require.Equal(t, "EvidenceUnavailable: safe detail", sanitized.Error())
	require.Equal(t, "EvidenceUnavailable", (&nvidia.SelectionError{Reason: "EvidenceUnavailable"}).Error())
}
