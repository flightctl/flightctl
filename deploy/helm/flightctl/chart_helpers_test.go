package flightctl_test

import (
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func catalogChart(t *testing.T, settings ...string) (string, error) {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	args := []string{"template", "flightctl", filepath.Dir(file), "--namespace", "public", "--kube-version", "1.32.0", "--set-string", "global.enableOpenShiftExtensions=false", "--set-string", "global.exposeServicesMethod=none", "--set-string", "global.auth.type=none", "--set-string", "global.generateCertificates=none", "--set-string", "global.baseDomain=example.test"}
	for _, setting := range settings {
		args = append(args, "--set-string", setting)
	}
	output, err := exec.Command("helm", args...).CombinedOutput()
	return string(output), err
}

func catalogDocuments(t *testing.T, output string) map[string]map[string]any {
	t.Helper()
	result := map[string]map[string]any{}
	decoder := yaml.NewDecoder(strings.NewReader(output))
	for {
		var doc map[string]any
		err := decoder.Decode(&doc)
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if len(doc) == 0 {
			continue
		}
		metadata := doc["metadata"].(map[string]any)
		result[doc["kind"].(string)+"/"+metadata["name"].(string)] = doc
	}
	return result
}

func namedEntry(entries any, name string) map[string]any {
	values, _ := entries.([]any)
	for _, value := range values {
		entry := value.(map[string]any)
		if entry["name"] == name {
			return entry
		}
	}
	return nil
}
