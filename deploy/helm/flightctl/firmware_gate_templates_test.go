package flightctl_test

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func firmwareGateChart(t *testing.T, enabled *bool) map[string]map[string]any {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	args := []string{
		"template", "flightctl", filepath.Dir(file),
		"--namespace", "public",
		"--kube-version", "1.32.0",
		"--set-string", "global.enableOpenShiftExtensions=false",
		"--set-string", "global.exposeServicesMethod=none",
		"--set-string", "global.auth.type=none",
		"--set-string", "global.generateCertificates=none",
		"--set-string", "global.baseDomain=example.test",
	}
	if enabled != nil {
		args = append(args, "--set", fmt.Sprintf("firmware.enabled=%t", *enabled))
	}
	output, err := exec.Command("helm", args...).CombinedOutput()
	require.NoError(t, err, string(output))
	return catalogDocuments(t, string(output))
}

func TestFirmwareGateConfiguration(t *testing.T) {
	boolPtr := func(value bool) *bool { return &value }
	for _, tc := range []struct {
		name    string
		enabled *bool
		want    bool
	}{
		{name: "When omitted it should render the firmware runtime disabled", want: false},
		{name: "When enabled it should render the firmware runtime enabled", enabled: boolPtr(true), want: true},
		{name: "When disabled it should render the firmware runtime disabled", enabled: boolPtr(false), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := firmwareGateChart(t, tc.enabled)
			for _, component := range []string{"api", "worker", "periodic"} {
				config := runtimeConfig(t, docs, "ConfigMap/flightctl-"+component+"-config")
				firmware, ok := config["firmware"].(map[string]any)
				require.True(t, ok, component)
				require.Equal(t, tc.want, firmware["enabled"], component)
			}
		})
	}
}
