package renderer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/pkg/template"
	"github.com/stretchr/testify/require"
)

func TestWorkerEnrollmentRendering(t *testing.T) {
	input := filepath.Join(repositoryRoot(t), "deploy/podman/flightctl-worker/flightctl-worker.container")
	output := filepath.Join(t.TempDir(), "worker.container")
	require.NoError(t, template.RenderWithData(map[string]any{"Worker": map[string]any{"Image": "worker", "Tag": "test"}}, input, output))
	contents, err := os.ReadFile(output)
	require.NoError(t, err)
	unit := string(contents)
	for _, file := range []string{"client-signer.crt", "client-signer.key"} {
		require.Contains(t, unit, "Volume=/etc/flightctl/pki/flightctl-api/"+file+":/root/.flightctl/certs/enrollment/"+file+":ro,z")
	}
	require.NotContains(t, unit, "prepare-worker-enrollment")
	require.NotContains(t, unit, "/etc/flightctl/tpm-cas")
	require.Contains(t, unit, "After=flightctl-db-wait.service flightctl-db-migrate.service flightctl-kv.service flightctl-certs-init.service")
}
