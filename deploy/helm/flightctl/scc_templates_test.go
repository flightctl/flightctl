package flightctl_test

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func sccChart(t *testing.T, namespace string, settings ...string) (string, error) {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	args := []string{"template", "flightctl", filepath.Dir(file), "--namespace", namespace, "--kube-version", "1.32.0", "--set-string", "global.enableOpenShiftExtensions=true", "--set-string", "global.exposeServicesMethod=none", "--set-string", "global.auth.type=none", "--set-string", "global.generateCertificates=none", "--set-string", "global.baseDomain=example.test"}
	for _, setting := range settings {
		args = append(args, "--set-string", setting)
	}
	output, err := exec.Command("helm", args...).CombinedOutput()
	return string(output), err
}

func TestSCCNamespaceSeparation(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required to render the chart")
	}
	for _, ns := range []string{"fc-e2e-a", "fc-e2e-b"} {
		t.Run("When installed in "+ns+" it should scope SCC names and users", func(t *testing.T) {
			output, err := sccChart(t, ns)
			require.NoError(t, err, output)
			docs := catalogDocuments(t, output)

			for _, component := range []string{"delta-worker", "imagebuilder-worker"} {
				scc := docs["SecurityContextConstraints/flightctl-"+component+"-"+ns]
				require.NotNilf(t, scc, "SCC flightctl-%s-%s should exist", component, ns)

				users := scc["users"].([]any)
				require.Equalf(t, "system:serviceaccount:"+ns+":flightctl-"+component, users[0],
					"SCC users should reference the service account in namespace %s", ns)
			}
		})
	}
}
