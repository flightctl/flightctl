package nvidia_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/updaters/nvidia"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/stretchr/testify/require"
)

const resourceGUID = "d1430cf6-c2c0-4634-b194-fde4368bfb21"

func fixtureConfig() nvidia.Config {
	return nvidia.Config{
		Intent:    json.RawMessage(`{"profile":"fixture","components":[{"name":"system","version":{"latest":true}}],"overlays":[]}`),
		Resources: []nvidia.ResourceMapping{{Component: "system", TargetGUID: resourceGUID}},
		Releases: []nvidia.Release{{
			Component: "system", Version: "36.4.10", VersionFormat: nvidia.VersionFormat,
			Profiles: []string{"fixture"},
			Artifact: nvidia.Artifact{Digest: "sha256:" + strings.Repeat("a", 64),
				Source: nvidia.Source{Type: "http", Repository: "fixture", Suffix: "capsule"}},
		}},
		Overlays: []nvidia.Overlay{},
	}
}

func TestConfigContract(t *testing.T) {
	schema, err := jsonschema.Compile("schemas/v1/config.json")
	require.NoError(t, err)
	config := fixtureConfig()
	raw, err := json.Marshal(config)
	require.NoError(t, err)
	var document map[string]any
	require.NoError(t, json.Unmarshal(raw, &document))
	require.NoError(t, schema.Validate(document))
	require.NoError(t, config.Validate())
	document["transportOverride"] = true
	require.Error(t, schema.Validate(document))
	config.Resources = append(config.Resources, nvidia.ResourceMapping{Component: "other", TargetGUID: strings.ToUpper(resourceGUID)})
	require.Error(t, config.Validate())
}

func TestConfigValidateRejectsInvalidReleaseContracts(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*nvidia.Config)
	}{
		{name: "When no resource mapping is supplied it should reject", edit: func(c *nvidia.Config) { c.Resources = nil }},
		{name: "When no release is supplied it should reject", edit: func(c *nvidia.Config) { c.Releases = nil }},
		{name: "When a release version is malformed it should reject", edit: func(c *nvidia.Config) { c.Releases[0].Version = "36.4" }},
		{name: "When a release uses another version format it should reject", edit: func(c *nvidia.Config) { c.Releases[0].VersionFormat = "semver" }},
		{name: "When a release references an unmapped component it should reject", edit: func(c *nvidia.Config) { c.Releases[0].Component = "other" }},
		{name: "When a release has no supported profile it should reject", edit: func(c *nvidia.Config) { c.Releases[0].Profiles = nil }},
		{name: "When a release artifact digest is invalid it should reject", edit: func(c *nvidia.Config) { c.Releases[0].Artifact.Digest = "raw" }},
		{name: "When an included overlay has no name it should reject", edit: func(c *nvidia.Config) {
			c.Releases[0].IncludedOverlays = []nvidia.IncludedOverlay{{Digest: "sha256:" + strings.Repeat("a", 64)}}
		}},
		{name: "When included overlay identities repeat it should reject", edit: func(c *nvidia.Config) {
			digest := "sha256:" + strings.Repeat("a", 64)
			c.Releases[0].IncludedOverlays = []nvidia.IncludedOverlay{{Name: "carrier", Digest: digest}, {Name: "carrier", Digest: digest}}
		}},
		{name: "When an included overlay digest is invalid it should reject", edit: func(c *nvidia.Config) {
			c.Releases[0].IncludedOverlays = []nvidia.IncludedOverlay{{Name: "carrier", Digest: "raw"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := fixtureConfig()
			tc.edit(&config)
			require.ErrorContains(t, config.Validate(), "FirmwareNotSupported")
		})
	}
}

func TestConfigValidateRejectsInvalidOverlayContracts(t *testing.T) {
	artifact := fixtureConfig().Releases[0].Artifact
	for _, tc := range []struct {
		name string
		edit func(*nvidia.Config)
	}{
		{name: "When an overlay has no name it should reject", edit: func(c *nvidia.Config) {
			c.Overlays = []nvidia.Overlay{{CapsuleRef: "system"}}
		}},
		{name: "When overlay names repeat it should reject", edit: func(c *nvidia.Config) {
			c.Overlays = []nvidia.Overlay{{Name: "carrier", CapsuleRef: "system"}, {Name: "carrier", CapsuleRef: "system"}}
		}},
		{name: "When a capsule overlay references an unmapped component it should reject", edit: func(c *nvidia.Config) {
			c.Overlays = []nvidia.Overlay{{Name: "carrier", CapsuleRef: "other"}}
		}},
		{name: "When an external overlay has no artifact it should reject", edit: func(c *nvidia.Config) {
			c.Overlays = []nvidia.Overlay{{Name: "carrier", Signature: &artifact, ArtifactFormat: "dtbo"}}
		}},
		{name: "When an external overlay format is unsupported it should reject", edit: func(c *nvidia.Config) {
			c.Overlays = []nvidia.Overlay{{Name: "carrier", Artifact: &artifact, Signature: &artifact, ArtifactFormat: "capsule"}}
		}},
		{name: "When an external overlay signature is invalid it should reject", edit: func(c *nvidia.Config) {
			invalid := artifact
			invalid.Digest = "raw"
			c.Overlays = []nvidia.Overlay{{Name: "carrier", Artifact: &artifact, Signature: &invalid, ArtifactFormat: "dtbo"}}
		}},
		{name: "When capsule and external overlay fields conflict it should reject", edit: func(c *nvidia.Config) {
			c.Overlays = []nvidia.Overlay{{Name: "carrier", Artifact: &artifact, Signature: &artifact, CapsuleRef: "system", ArtifactFormat: "dtbo"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := fixtureConfig()
			tc.edit(&config)
			require.ErrorContains(t, config.Validate(), "FirmwareNotSupported")
		})
	}
}
