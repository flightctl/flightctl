package nvidia_test

import (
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
	profile := nvidia.Profile{
		Name: "fixture", DMIResourceGUID: guid, Identity: nvidia.PlatformIdentity{Module: "orin", Carrier: "devkit", SKU: "test", OS: "test-os", BSP: "test-bsp", BootChain: "A"},
		DMIVersions: map[string]string{"test-build": "36.4.9"},
		Resources:   map[string]nvidia.ResourceProfile{guid: {Versions: map[uint32]string{9: "36.4.9", 8: "36.4.8"}}},
	}
	for _, tc := range []struct {
		name string
		edit func(*nvidia.PlatformEvidence)
		ok   bool
	}{
		{"When evidence matches it should resolve the resource", func(*nvidia.PlatformEvidence) {}, true},
		{"When GUID is duplicated it should reject", func(e *nvidia.PlatformEvidence) { e.ESRT = append(e.ESRT, e.ESRT[0]) }, false},
		{"When DMI disagrees with ESRT it should reject", func(e *nvidia.PlatformEvidence) { e.ESRT[0].Current = 8 }, false},
		{"When OS differs it should reject", func(e *nvidia.PlatformEvidence) { e.Identity.OS = "other" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := nvidia.PlatformEvidence{Identity: profile.Identity, DMI: "test-build", ESRT: []nvidia.ESRTResource{{GUID: guid, Current: 9, Floor: 8}}}
			tc.edit(&e)
			platform, err := nvidia.ResolvePlatform(profile, e)
			if tc.ok {
				require.NoError(t, err)
				require.Equal(t, "36.4.9", platform.Resources[guid].Installed.String())
			} else {
				require.Error(t, err)
			}
		})
	}
}
