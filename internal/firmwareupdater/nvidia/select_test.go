package nvidia_test

import (
	"strings"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/firmwareupdater/nvidia"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

func TestSelect(t *testing.T) {
	installed, err := nvidia.ParseVersion("36.4.9")
	require.NoError(t, err)
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		name                            string
		exact, min, max, pin            *string
		latest, variant, noChange       bool
		verified                        string
		wantVersion, wantDigest, reason string
	}{
		{name: "When bounds apply together it should choose the numeric maximum", min: ptr.To("36.4.9"), max: ptr.To("36.4.10"), latest: true, wantVersion: "36.4.10", wantDigest: digestA},
		{name: "When bounds conflict it should reject", exact: ptr.To("36.4.9"), min: ptr.To("36.4.10"), reason: "InvalidVersionConstraints"},
		{name: "When only older versions qualify it should reject", max: ptr.To("36.4.8"), reason: "NoCompatibleArtifact"},
		{name: "When two winning variants tie it should reject", latest: true, variant: true, reason: "AmbiguousArtifact"},
		{name: "When pinned it should select the matching variant", latest: true, variant: true, pin: &digestB, wantVersion: "36.4.10", wantDigest: digestB},
		{name: "When current identity is verified it should retain a compliant version", min: ptr.To("36.4.9"), verified: digestB, wantVersion: "36.4.9", wantDigest: digestB, noChange: true},
		{name: "When only a compatible maximum is set it should retain current firmware", max: ptr.To("36.4.10"), verified: digestB, wantVersion: "36.4.9", wantDigest: digestB, noChange: true},
		{name: "When the matching installed version has no verified digest it should reject a missing pin", exact: ptr.To("36.4.9"), pin: &digestA, reason: "NoCompatibleArtifact"},
		{name: "When current version matches but its digest differs it should reject a missing pin", exact: ptr.To("36.4.9"), pin: &digestA, verified: digestB, reason: "NoCompatibleArtifact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := fixtureConfig()
			if tc.variant {
				second := config.Releases[0]
				second.Artifact.Digest = digestB
				config.Releases = append(config.Releases, second)
			}
			intent := nvidia.SelectionIntent{Profile: "fixture", Components: []api.FirmwareComponentSpec{{
				Name: "system", ArtifactDigest: tc.pin,
				Version: api.FirmwareVersionConstraints{Exact: tc.exact, Minimum: tc.min, Maximum: tc.max, Latest: ptr.To(tc.latest)},
			}}}
			platform := nvidia.Platform{Profile: "fixture", Resources: map[string]nvidia.Resource{resourceGUID: {Installed: installed, VerifiedDigest: tc.verified}}}
			got, err := nvidia.Select(intent, config, platform)
			if tc.reason != "" {
				var selectionErr *nvidia.SelectionError
				require.ErrorAs(t, err, &selectionErr)
				require.Equal(t, tc.reason, selectionErr.Reason)
				return
			}
			require.NoError(t, err)
			require.Len(t, got.Artifacts, 1)
			require.Equal(t, tc.wantVersion, got.Artifacts[0].Version)
			require.Equal(t, tc.wantDigest, got.Artifacts[0].Digest)
			require.Equal(t, !tc.noChange, got.Changed)
		})
	}
}

func TestSelectRequiredOverlay(t *testing.T) {
	config := fixtureConfig()
	digest := config.Releases[0].Artifact.Digest
	config.Overlays = []nvidia.Overlay{{Name: "extra", CapsuleRef: "system"}}
	intent := nvidia.SelectionIntent{Profile: "fixture", Components: []api.FirmwareComponentSpec{{Name: "system", Version: api.FirmwareVersionConstraints{Latest: ptr.To(true)}}},
		Overlays: []api.FirmwareOverlaySpec{{Name: "extra", CompatibleFirmware: []api.FirmwareOverlayCompatibility{{Component: "system", Minimum: ptr.To("36.4.10")}}}}}
	platform := nvidia.Platform{Profile: "fixture", Resources: map[string]nvidia.Resource{resourceGUID: {Installed: nvidia.Version{36, 4, 9}}}}
	_, err := nvidia.Select(intent, config, platform)
	require.ErrorContains(t, err, "NoCompatibleArtifact")
	config.Releases[0].IncludedOverlays = []nvidia.IncludedOverlay{{Name: "extra", Digest: digest}}
	got, err := nvidia.Select(intent, config, platform)
	require.NoError(t, err)
	require.True(t, got.Changed)
	require.Len(t, got.Artifacts, 2)
	require.Equal(t, "extra", got.Artifacts[1].Name)
	require.Equal(t, digest, got.Artifacts[1].Digest)
}

func TestSelectRejectsConflictingPremergedTrees(t *testing.T) {
	config := fixtureConfig()
	first := config.Releases[0].Artifact
	second := first
	second.Digest = "sha256:" + strings.Repeat("b", 64)
	config.Overlays = []nvidia.Overlay{
		{Name: "a", Artifact: &first, Signature: &first, ArtifactFormat: "dtb"},
		{Name: "b", Artifact: &second, Signature: &first, ArtifactFormat: "dtb"},
	}
	compatibility := []api.FirmwareOverlayCompatibility{{Component: "system"}}
	intent := nvidia.SelectionIntent{Profile: "fixture",
		Components: []api.FirmwareComponentSpec{{Name: "system", Version: api.FirmwareVersionConstraints{Latest: ptr.To(true)}}},
		Overlays:   []api.FirmwareOverlaySpec{{Name: "a", CompatibleFirmware: compatibility}, {Name: "b", CompatibleFirmware: compatibility}},
	}
	platform := nvidia.Platform{Profile: "fixture", Resources: map[string]nvidia.Resource{resourceGUID: {Installed: nvidia.Version{36, 4, 9}}}}
	_, err := nvidia.Select(intent, config, platform)
	require.ErrorContains(t, err, "NoCompatibleArtifact")
}

func TestSelectRejectsKnownProfileRestriction(t *testing.T) {
	config := fixtureConfig()
	intent := nvidia.SelectionIntent{Profile: "fixture", Components: []api.FirmwareComponentSpec{{Name: "system", Version: api.FirmwareVersionConstraints{Latest: ptr.To(true)}}}}
	platform := nvidia.Platform{Profile: "fixture", Resources: map[string]nvidia.Resource{resourceGUID: {
		Installed: nvidia.Version{36, 4, 9}, Denied: map[nvidia.Version]bool{{36, 4, 10}: true},
	}}}
	_, err := nvidia.Select(intent, config, platform)
	require.ErrorContains(t, err, "NoCompatibleArtifact")
}
