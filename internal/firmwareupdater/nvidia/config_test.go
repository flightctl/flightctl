package nvidia_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/firmwareupdater/nvidia"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/stretchr/testify/require"
)

const resourceGUID = "d1430cf6-c2c0-4634-b194-fde4368bfb21"

func fixtureConfig() nvidia.Config {
	return nvidia.Config{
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
