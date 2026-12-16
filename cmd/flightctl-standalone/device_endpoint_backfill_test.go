package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/pkg/template"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestPodmanDeviceEndpointBackfillConfig(t *testing.T) {
	for _, tt := range []struct {
		name     string
		override string
		want     config.DeviceEndpointBackfillConfig
		interval time.Duration
		invalid  bool
	}{
		{name: "When all fields are provided it should render the overrides", override: `{schedule: {interval: 30s}, pageSize: 250, timeBudget: 15s}`, want: config.DeviceEndpointBackfillConfig{PageSize: 250, TimeBudget: 15 * time.Second}, interval: 30 * time.Second},
		{name: "When the schedule is omitted it should preserve the page size", override: `{pageSize: 25}`, want: config.DeviceEndpointBackfillConfig{PageSize: 25, TimeBudget: 10 * time.Second}},
		{name: "When page size is zero it should preserve the value for validation", override: `{pageSize: 0}`, invalid: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			contents, err := os.ReadFile("../../deploy/podman/service-config.yaml")
			require.NoError(t, err)
			var data map[string]any
			require.NoError(t, yaml.Unmarshal(contents, &data))
			require.NoError(t, yaml.Unmarshal([]byte("periodic:\n  tasks:\n    deviceEndpointBackfill: "+tt.override+"\n"), &data))
			output := filepath.Join(t.TempDir(), "config.yaml")
			input := "../../deploy/podman/flightctl-periodic/flightctl-periodic-config/config.yaml.template"
			require.NoError(t, template.RenderWithData(data, input, output, template.WithFuncMap(api.GetGoTemplateFuncMap())))
			rendered, err := os.ReadFile(output)
			require.NoError(t, err)
			var cfg config.Config
			require.NoError(t, yaml.Unmarshal(rendered, &cfg))
			settings := cfg.GetDeviceEndpointBackfillConfig()
			if tt.invalid {
				require.ErrorContains(t, settings.Validate(), "periodic.tasks.deviceEndpointBackfill.pageSize")
				return
			}
			require.NoError(t, settings.Validate())
			require.Equal(t, tt.want, settings)
			require.Equal(t, tt.interval, time.Duration(cfg.Periodic.Tasks.DeviceEndpointBackfill.Schedule.Interval))
		})
	}
}
