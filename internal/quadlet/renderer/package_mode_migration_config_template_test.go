package renderer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/pkg/template"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestPackageModeTemplateMigrationPodmanRendering(t *testing.T) {
	tests := []struct {
		name     string
		settings map[string]any
		want     string
	}{
		{
			name: "When the task is not configured it should render nothing",
			want: "",
		},
		{
			name:     "When the task is disabled it should render the switch",
			settings: map[string]any{"enabled": false},
			want:     "enabled: false",
		},
		{
			name:     "When the task is explicitly enabled it should render the switch",
			settings: map[string]any{"enabled": true},
			want:     "enabled: true",
		},
		{
			name:     "When only bounds are configured it should not render the switch",
			settings: map[string]any{"pageSize": 25},
			want:     "pageSize: 25",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			periodic := map[string]any{}
			if tt.settings != nil {
				periodic["tasks"] = map[string]any{"packageModeTemplateMigration": tt.settings}
			}
			data := map[string]any{
				"db":                     map[string]any{"type": "builtin"},
				"deltaGeneration":        map[string]any{},
				"periodic":               periodic,
				"vulnerabilityReporting": map[string]any{},
			}

			rendered := renderPeriodicConfig(t, data)
			if tt.want == "" {
				require.NotContains(t, rendered, "packageModeTemplateMigration")
			} else {
				require.Contains(t, rendered, "packageModeTemplateMigration")
				require.Contains(t, rendered, tt.want)
			}

			// Whatever is rendered must be configuration the service accepts.
			var parsed config.Config
			require.NoError(t, yaml.Unmarshal([]byte(rendered), &parsed))
		})
	}
}

func renderPeriodicConfig(t *testing.T, data map[string]any) string {
	t.Helper()
	templatePath := filepath.Join(repositoryRoot(t), "deploy", "podman",
		"flightctl-periodic", "flightctl-periodic-config", "config.yaml.template")
	outputPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, template.RenderWithData(data, templatePath, outputPath))

	contents, err := os.ReadFile(outputPath)
	require.NoError(t, err)
	return string(contents)
}
