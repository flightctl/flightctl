package renderer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/renderercapability"
	"github.com/flightctl/flightctl/pkg/template"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// rendererConfigUnits are the quadlet units of the services that parse or
// render fleet templates. Every one of them has to be configured for the
// capability gate, or the ones that are would be deciding on an inventory
// the others never report into.
var rendererConfigUnits = map[renderercapability.Role]string{
	renderercapability.RoleAPI:         "flightctl-api",
	renderercapability.RoleWorker:      "flightctl-worker",
	renderercapability.RolePeriodic:    "flightctl-periodic",
	renderercapability.RoleDeltaWorker: "flightctl-delta-worker",
}

// TestRendererCapabilityPodmanRendering exercises the real quadlet
// configuration templates on the single-host deployment path, so a change
// that stops a service from being configured for the gate fails here rather
// than on a host.
func TestRendererCapabilityPodmanRendering(t *testing.T) {
	t.Run("When nothing is configured it should still declare the topology", func(t *testing.T) {
		for role, unit := range rendererConfigUnits {
			rendered := renderUnitConfig(t, unit, baseServiceConfig(t, nil))

			parsed := parseRenderedConfig(t, rendered)
			require.NotNil(t, parsed.RendererCapability, "%s must be configured for the gate", role)
			require.Equal(t, config.RendererTopologySingleHost, parsed.RendererCapability.ResolvedTopology(),
				"%s must know how its running renderers are enumerated", role)
			require.False(t, parsed.RendererCapability.PlannedDowngrade,
				"an ordinary install must not withhold capabilities")
		}
	})

	t.Run("When a planned downgrade is configured it should render it", func(t *testing.T) {
		rendered := renderUnitConfig(t, "flightctl-worker", baseServiceConfig(t, map[string]any{
			"plannedDowngrade": true,
			"reportInterval":   "20s",
			"cacheTTL":         "15s",
		}))

		parsed := parseRenderedConfig(t, rendered)
		require.True(t, parsed.RendererCapability.PlannedDowngrade)
		require.Equal(t, "20s", parsed.RendererCapability.ReportInterval.String())
		require.Equal(t, "15s", parsed.RendererCapability.CacheTTL.String())
	})

	t.Run("When the rendered roster is defaulted it should cover every renderer", func(t *testing.T) {
		rendered := renderUnitConfig(t, "flightctl-api", baseServiceConfig(t, nil))
		parsed := parseRenderedConfig(t, rendered)

		source := renderercapability.NewMembershipSource(*parsed.RendererCapability, nil)
		members, err := source.Members(t.Context())
		require.NoError(t, err)
		require.Len(t, members, len(renderercapability.RendererRoles()),
			"an unset roster means every renderer, not none")
	})
}

// baseServiceConfig is the service configuration this repository ships for a
// single-host install, so the templates are exercised against the input an
// operator actually gets rather than a hand-built stand-in.
func baseServiceConfig(t *testing.T, rendererCapability map[string]any) map[string]any {
	t.Helper()
	shipped, err := os.ReadFile(filepath.Join(repositoryRoot(t), "deploy", "podman", "service-config.yaml"))
	require.NoError(t, err)

	data := map[string]any{}
	require.NoError(t, yaml.Unmarshal(shipped, &data))
	if rendererCapability != nil {
		data["rendererCapability"] = rendererCapability
	}
	return data
}

func renderUnitConfig(t *testing.T, unit string, data map[string]any) string {
	t.Helper()
	templatePath := filepath.Join(repositoryRoot(t), "deploy", "podman",
		unit, unit+"-config", "config.yaml.template")
	outputPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, template.RenderWithData(data, templatePath, outputPath))

	contents, err := os.ReadFile(outputPath)
	require.NoError(t, err)
	return string(contents)
}

func parseRenderedConfig(t *testing.T, rendered string) config.Config {
	t.Helper()
	var parsed config.Config
	require.NoError(t, yaml.Unmarshal([]byte(rendered), &parsed),
		"what is rendered must be configuration the service accepts")
	return parsed
}
