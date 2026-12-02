package flightctl_test

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// externalDBChart is like catalogChart but uses --set, so booleans keep their type.
func externalDBChart(t *testing.T, settings ...string) (string, error) {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	args := []string{"template", "flightctl", filepath.Dir(file), "--namespace", "public", "--set-string", "global.enableOpenShiftExtensions=false", "--set-string", "global.exposeServicesMethod=none", "--set-string", "global.auth.type=none", "--set-string", "global.generateCertificates=none", "--set-string", "global.baseDomain=example.test"}
	for _, setting := range settings {
		args = append(args, "--set", setting)
	}
	output, err := exec.Command("helm", args...).CombinedOutput()
	return string(output), err
}

func TestExternalDBService(t *testing.T) {
	tests := []struct {
		name         string
		settings     []string
		rendered     bool
		externalName string
	}{
		{
			name:     "When the database is builtin it should keep its own Service",
			rendered: true,
		},
		{
			name:         "When the database is external it should render the ExternalName Service by default",
			settings:     []string{"db.type=external", "db.external.hostname=db.example.test"},
			rendered:     true,
			externalName: "db.example.test",
		},
		{
			name:     "When the external database Service is disabled it should not render it",
			settings: []string{"db.type=external", "db.external.hostname=db.example.test", "db.external.service.enabled=false"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			output, err := externalDBChart(t, tc.settings...)
			require.NoError(t, err, output)
			service, rendered := catalogDocuments(t, output)["Service/flightctl-db"]
			require.Equal(t, tc.rendered, rendered)
			if !rendered {
				return
			}
			spec := service["spec"].(map[string]any)
			if tc.externalName == "" {
				require.NotEqual(t, "ExternalName", spec["type"])
				return
			}
			require.Equal(t, "ExternalName", spec["type"])
			require.Equal(t, tc.externalName, spec["externalName"])
		})
	}
}
