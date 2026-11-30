package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/stretchr/testify/require"
)

func TestAuthoredFileLookup(t *testing.T) {
	const primary = "/home/workload/.config/containers/auth.json"
	const fallback = "/home/workload/.docker/config.json"
	for _, tc := range []struct {
		name  string
		files []v1beta1.FileSpec
		want  string
	}{
		{name: "When candidates are both authored it should select the first", files: []v1beta1.FileSpec{{Path: fallback}, {Path: "/home/workload/.config/./containers/auth.json", Content: "primary"}}, want: primary},
		{name: "When only a fallback is authored it should select that file", files: []v1beta1.FileSpec{{Path: fallback}}, want: fallback},
		{name: "When there is no authored candidate it should return no match", files: []v1beta1.FileSpec{{Path: "/etc/other"}}},
		{name: "When the rendered configuration is empty it should return no match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			providers, err := FilesToProviderSpec(tc.files)
			require.NoError(t, err)
			files, err := NewAuthoredFiles(providers)
			require.NoError(t, err)
			path, ok := files.First([]string{primary, fallback})
			require.Equal(t, tc.want != "", ok)
			require.Equal(t, tc.want, path)
			if ok {
				file, found := files.File(path)
				require.True(t, found)
				require.Equal(t, path, filepath.Clean(file.Path))
			}
		})
	}
}

func TestAuthoredFileLookupRejectsUnrenderedProviders(t *testing.T) {
	var provider v1beta1.ConfigProviderSpec
	require.NoError(t, provider.FromGitConfigProviderSpec(v1beta1.GitConfigProviderSpec{}))
	_, err := NewAuthoredFiles(&[]v1beta1.ConfigProviderSpec{provider})
	require.Error(t, err)
}

func TestSyncPreservesAdoptedGeneratedFiles(t *testing.T) {
	const path = "/home/workload/.config/containers/auth.json"
	const obsolete = "/home/workload/.config/containers/obsolete.json"
	for _, prior := range []string{path, "/home/workload/.config/./containers/auth.json"} {
		t.Run("When an obsolete authored file becomes generated at "+prior+" it should keep the adopted output", func(t *testing.T) {
			controller, root, _ := newGuardController(t, "/var/lib/flightctl")
			generated := filepath.Join(root, path)
			require.NoError(t, os.MkdirAll(filepath.Dir(generated), 0o700))
			require.NoError(t, os.WriteFile(generated, []byte("generated"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, obsolete), []byte("obsolete"), 0o600))
			current := &v1beta1.DeviceSpec{Config: inlineProvider(t, prior, obsolete)}
			require.NoError(t, controller.Sync(t.Context(), current, &v1beta1.DeviceSpec{}, WithHandlerOutputPaths([]string{path})))
			data, err := os.ReadFile(generated)
			require.NoError(t, err)
			require.Equal(t, "generated", string(data))
			require.NoFileExists(t, filepath.Join(root, obsolete))
		})
	}
}
