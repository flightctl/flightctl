package nvidia_test

import (
	"strings"
	"testing"

	"github.com/flightctl/flightctl/updaters/nvidia"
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
		{name: "When the minimum version is malformed it should reject", min: ptr.To("invalid"), reason: "InvalidVersionConstraints"},
		{name: "When the maximum version is malformed it should reject", max: ptr.To("invalid"), reason: "InvalidVersionConstraints"},
		{name: "When the exact version is malformed it should reject", exact: ptr.To("invalid"), reason: "InvalidVersionConstraints"},
		{name: "When no version constraint is supplied it should reject", reason: "InvalidVersionConstraints"},
		{name: "When only older versions qualify it should reject", max: ptr.To("36.4.8"), reason: "NoCompatibleArtifact"},
		{name: "When two winning variants tie it should reject", latest: true, variant: true, reason: "AmbiguousArtifact"},
		{name: "When pinned it should select the matching variant", latest: true, variant: true, pin: &digestB, wantVersion: "36.4.10", wantDigest: digestB},
		{name: "When current identity is verified it should retain a compliant version", min: ptr.To("36.4.9"), verified: digestB, wantVersion: "36.4.9", wantDigest: digestB, noChange: true},
		{name: "When verified installed firmware is below the minimum it should select a newer candidate", min: ptr.To("36.4.10"), verified: digestB, wantVersion: "36.4.10", wantDigest: digestA},
		{name: "When verified installed firmware is older than the exact version it should select the exact candidate", exact: ptr.To("36.4.10"), verified: digestB, wantVersion: "36.4.10", wantDigest: digestA},
		{name: "When no candidate meets the minimum it should reject verified installed firmware below it", min: ptr.To("36.4.11"), verified: digestB, reason: "NoCompatibleArtifact"},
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
			intent := nvidia.SelectionIntent{Profile: "fixture", Components: []nvidia.ComponentIntent{{
				Name: "system", ArtifactDigest: tc.pin,
				Version: nvidia.VersionConstraints{Exact: tc.exact, Minimum: tc.min, Maximum: tc.max, Latest: ptr.To(tc.latest)},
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
	intent := nvidia.SelectionIntent{Profile: "fixture", Components: []nvidia.ComponentIntent{{Name: "system", Version: nvidia.VersionConstraints{Latest: ptr.To(true)}}},
		Overlays: []nvidia.OverlayIntent{{Name: "extra", CompatibleFirmware: []nvidia.OverlayCompatibility{{Component: "system", Minimum: ptr.To("36.4.10")}}}}}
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
	compatibility := []nvidia.OverlayCompatibility{{Component: "system"}}
	intent := nvidia.SelectionIntent{Profile: "fixture",
		Components: []nvidia.ComponentIntent{{Name: "system", Version: nvidia.VersionConstraints{Latest: ptr.To(true)}}},
		Overlays:   []nvidia.OverlayIntent{{Name: "a", CompatibleFirmware: compatibility}, {Name: "b", CompatibleFirmware: compatibility}},
	}
	platform := nvidia.Platform{Profile: "fixture", Resources: map[string]nvidia.Resource{resourceGUID: {Installed: nvidia.Version{36, 4, 9}}}}
	_, err := nvidia.Select(intent, config, platform)
	require.ErrorContains(t, err, "NoCompatibleArtifact")
}

func TestSelectRejectsKnownProfileRestriction(t *testing.T) {
	config := fixtureConfig()
	intent := nvidia.SelectionIntent{Profile: "fixture", Components: []nvidia.ComponentIntent{{Name: "system", Version: nvidia.VersionConstraints{Latest: ptr.To(true)}}}}
	platform := nvidia.Platform{Profile: "fixture", Resources: map[string]nvidia.Resource{resourceGUID: {
		Installed: nvidia.Version{36, 4, 9}, Denied: map[nvidia.Version]bool{{36, 4, 10}: true},
	}}}
	_, err := nvidia.Select(intent, config, platform)
	require.ErrorContains(t, err, "NoCompatibleArtifact")
}

func TestSelectRejectsInvalidIntents(t *testing.T) {
	for _, tc := range []struct {
		name      string
		edit      func(*nvidia.SelectionIntent, *nvidia.Config, *nvidia.Platform)
		wantError string
	}{
		{name: "When updater config is invalid it should reject", edit: func(_ *nvidia.SelectionIntent, c *nvidia.Config, _ *nvidia.Platform) {
			c.Releases = nil
		}, wantError: "FirmwareNotSupported"},
		{name: "When requested profile differs from the resolved platform it should reject", edit: func(i *nvidia.SelectionIntent, _ *nvidia.Config, _ *nvidia.Platform) {
			i.Profile = "other"
		}, wantError: "FirmwareNotSupported"},
		{name: "When no component is requested it should reject", edit: func(i *nvidia.SelectionIntent, _ *nvidia.Config, _ *nvidia.Platform) {
			i.Components = nil
		}, wantError: "FirmwareNotSupported"},
		{name: "When a component has no trusted resource mapping it should reject", edit: func(i *nvidia.SelectionIntent, _ *nvidia.Config, _ *nvidia.Platform) {
			i.Components[0].Name = "unknown"
		}, wantError: "FirmwareNotSupported"},
		{name: "When a component is requested twice it should reject", edit: func(i *nvidia.SelectionIntent, _ *nvidia.Config, _ *nvidia.Platform) {
			i.Components = append(i.Components, i.Components[0])
		}, wantError: "FirmwareNotSupported"},
		{name: "When platform evidence lacks a mapped resource it should reject", edit: func(_ *nvidia.SelectionIntent, _ *nvidia.Config, p *nvidia.Platform) {
			p.Resources = nil
		}, wantError: "NoCompatibleArtifact"},
		{name: "When artifact digest syntax is invalid it should reject", edit: func(i *nvidia.SelectionIntent, _ *nvidia.Config, _ *nvidia.Platform) {
			i.Components[0].ArtifactDigest = ptr.To("raw-digest")
		}, wantError: "InvalidVersionConstraints"},
		{name: "When an overlay is not declared it should reject", edit: func(i *nvidia.SelectionIntent, _ *nvidia.Config, _ *nvidia.Platform) {
			i.Overlays = []nvidia.OverlayIntent{{Name: "missing", CompatibleFirmware: []nvidia.OverlayCompatibility{{Component: "system"}}}}
		}, wantError: "NoCompatibleArtifact"},
		{name: "When an overlay is requested twice it should reject", edit: func(i *nvidia.SelectionIntent, c *nvidia.Config, _ *nvidia.Platform) {
			c.Overlays = []nvidia.Overlay{{Name: "carrier", CapsuleRef: "system"}}
			overlay := nvidia.OverlayIntent{Name: "carrier", CompatibleFirmware: []nvidia.OverlayCompatibility{{Component: "system"}}}
			i.Overlays = []nvidia.OverlayIntent{overlay, overlay}
		}, wantError: "NoCompatibleArtifact"},
		{name: "When an overlay collides with a component name it should reject", edit: func(i *nvidia.SelectionIntent, c *nvidia.Config, _ *nvidia.Platform) {
			c.Overlays = []nvidia.Overlay{{Name: "system", CapsuleRef: "system"}}
			i.Overlays = []nvidia.OverlayIntent{{Name: "system", CompatibleFirmware: []nvidia.OverlayCompatibility{{Component: "system"}}}}
		}, wantError: "NoCompatibleArtifact"},
		{name: "When an overlay has no compatibility constraint it should reject", edit: func(i *nvidia.SelectionIntent, c *nvidia.Config, _ *nvidia.Platform) {
			c.Overlays = []nvidia.Overlay{{Name: "carrier", CapsuleRef: "system"}}
			i.Overlays = []nvidia.OverlayIntent{{Name: "carrier"}}
		}, wantError: "NoCompatibleArtifact"},
		{name: "When overlay compatibility names an unrequested component it should reject", edit: func(i *nvidia.SelectionIntent, c *nvidia.Config, _ *nvidia.Platform) {
			c.Overlays = []nvidia.Overlay{{Name: "carrier", CapsuleRef: "system"}}
			i.Overlays = []nvidia.OverlayIntent{{Name: "carrier", CompatibleFirmware: []nvidia.OverlayCompatibility{{Component: "other"}}}}
		}, wantError: "NoCompatibleArtifact"},
		{name: "When overlay version bounds conflict it should reject", edit: func(i *nvidia.SelectionIntent, c *nvidia.Config, _ *nvidia.Platform) {
			c.Overlays = []nvidia.Overlay{{Name: "carrier", CapsuleRef: "system"}}
			i.Overlays = []nvidia.OverlayIntent{{Name: "carrier", CompatibleFirmware: []nvidia.OverlayCompatibility{{Component: "system", Minimum: ptr.To("36.4.10"), Maximum: ptr.To("36.4.9")}}}}
		}, wantError: "InvalidVersionConstraints"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := fixtureConfig()
			intent := nvidia.SelectionIntent{Profile: "fixture", Components: []nvidia.ComponentIntent{{
				Name: "system", Version: nvidia.VersionConstraints{Latest: ptr.To(true)},
			}}}
			platform := nvidia.Platform{Profile: "fixture", Resources: map[string]nvidia.Resource{
				resourceGUID: {Installed: nvidia.Version{36, 4, 9}},
			}}
			tc.edit(&intent, &config, &platform)
			_, err := nvidia.Select(intent, config, platform)
			var selectionErr *nvidia.SelectionError
			require.ErrorAs(t, err, &selectionErr)
			require.Equal(t, tc.wantError, selectionErr.Reason)
		})
	}
}

func TestSelectExternalOverlaysInStableOrder(t *testing.T) {
	config := fixtureConfig()
	artifact := config.Releases[0].Artifact
	signature := artifact
	config.Overlays = []nvidia.Overlay{
		{Name: "z-carrier", Artifact: &artifact, Signature: &signature, ArtifactFormat: "dtbo"},
		{Name: "a-carrier", Artifact: &artifact, Signature: &signature, ArtifactFormat: "dtbo"},
	}
	compatibility := []nvidia.OverlayCompatibility{{Component: "system"}}
	intent := nvidia.SelectionIntent{Profile: "fixture",
		Components: []nvidia.ComponentIntent{{Name: "system", Version: nvidia.VersionConstraints{Latest: ptr.To(true)}}},
		Overlays: []nvidia.OverlayIntent{
			{Name: "z-carrier", CompatibleFirmware: compatibility},
			{Name: "a-carrier", CompatibleFirmware: compatibility},
		},
	}
	platform := nvidia.Platform{Profile: "fixture", Resources: map[string]nvidia.Resource{
		resourceGUID: {Installed: nvidia.Version{36, 4, 9}},
	}}
	got, err := nvidia.Select(intent, config, platform)
	require.NoError(t, err)
	require.True(t, got.Changed)
	require.Len(t, got.Artifacts, 3)
	require.Equal(t, "system", got.Artifacts[0].Name)
	require.Equal(t, "a-carrier", got.Artifacts[1].Name)
	require.Equal(t, "z-carrier", got.Artifacts[2].Name)
	require.Equal(t, artifact.Digest, got.Artifacts[1].Digest)
	require.Equal(t, signature.Digest, got.Artifacts[1].Signature.Digest)
}

func TestSelectComparesCurrentCapsuleOverlayIdentity(t *testing.T) {
	for _, tc := range []struct {
		name       string
		active     string
		wantChange bool
	}{
		{name: "When the active digest matches its release it should retain the current tree", active: "sha256:" + strings.Repeat("a", 64)},
		{name: "When the same-name overlay has another digest it should select the release tree", active: "sha256:" + strings.Repeat("c", 64), wantChange: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := fixtureConfig()
			firmwareDigest := "sha256:" + strings.Repeat("b", 64)
			overlayDigest := "sha256:" + strings.Repeat("a", 64)
			config.Releases[0].Version = "36.4.9"
			config.Releases[0].Artifact.Digest = firmwareDigest
			config.Releases[0].IncludedOverlays = []nvidia.IncludedOverlay{{Name: "carrier", Digest: overlayDigest}}
			config.Overlays = []nvidia.Overlay{{Name: "carrier", CapsuleRef: "system"}}
			intent := nvidia.SelectionIntent{Profile: "fixture",
				Components: []nvidia.ComponentIntent{{Name: "system", Version: nvidia.VersionConstraints{Minimum: ptr.To("36.4.9")}}},
				Overlays:   []nvidia.OverlayIntent{{Name: "carrier", CompatibleFirmware: []nvidia.OverlayCompatibility{{Component: "system"}}}},
			}
			platform := nvidia.Platform{Profile: "fixture", Resources: map[string]nvidia.Resource{
				resourceGUID: {Installed: nvidia.Version{36, 4, 9}, VerifiedDigest: firmwareDigest},
			}, ActiveOverlays: map[string]string{"carrier": tc.active}}
			got, err := nvidia.Select(intent, config, platform)
			require.NoError(t, err)
			require.Equal(t, tc.wantChange, got.Changed)
			require.Len(t, got.Artifacts, 2)
			require.Equal(t, overlayDigest, got.Artifacts[1].Digest)
		})
	}
}
