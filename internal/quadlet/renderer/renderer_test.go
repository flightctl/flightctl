package renderer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/pkg/log"
	"github.com/stretchr/testify/require"
)

func TestServicesManifestOnlyInstallsGrafanaDashboardJSON(t *testing.T) {
	config := createTestConfig(t)
	expected := map[string]string{
		"contrib/grafana-dashboards/flightctl-api-dashboard.json":   filepath.Join(config.WriteableConfigOutputDir, "flightctl-grafana", "provisioning", "dashboards", "flightctl", "flightctl-api-dashboard.json"),
		"contrib/grafana-dashboards/flightctl-fleet-dashboard.json": filepath.Join(config.WriteableConfigOutputDir, "flightctl-grafana", "provisioning", "dashboards", "flightctl", "flightctl-fleet-dashboard.json"),
	}

	for _, action := range servicesManifest(config) {
		if !strings.HasPrefix(action.Source, "contrib/grafana-dashboards/") {
			continue
		}

		destination, ok := expected[action.Source]
		require.True(t, ok, "unexpected Grafana dashboard source: %s", action.Source)
		require.Equal(t, ActionCopyFile, action.Action, "unexpected action for %s", action.Source)
		require.Equal(t, destination, action.Destination)
		require.False(t, action.Template)
		require.Equal(t, RegularFileMode, action.Mode)
		delete(expected, action.Source)
	}

	require.Empty(t, expected)
}

func TestCatalogCollectorTagOverride(t *testing.T) {
	config := &RendererConfig{
		CatalogCollector:             ImageConfig{Tag: "latest"},
		FlightctlServicesTagOverride: "1.2.3",
	}

	config.ApplyFlightctlServicesTagOverride(log.NewPrefixLogger("test"))

	require.Equal(t, "1.2.3", config.CatalogCollector.Tag)
}

func TestDeploymentContainerUnitsUseNewerPullPolicy(t *testing.T) {
	root := filepath.Join(repositoryRoot(t), "deploy", "podman")
	checked := 0

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		require.NoError(t, err)
		if info.IsDir() || filepath.Ext(path) != ".container" {
			return nil
		}

		contents, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		if !strings.Contains(string(contents), "Image=") {
			return nil
		}

		checked++
		require.Regexp(t, `(?m)^Pull=newer$`, string(contents), path)
		return nil
	})

	require.NoError(t, err)
	require.NotZero(t, checked, "expected to check at least one deployment container unit")
}

// Helper function to create a test config with temporary directories
func createTestConfig(t *testing.T) *RendererConfig {
	t.Helper()

	baseDir := t.TempDir()

	return &RendererConfig{
		ReadOnlyConfigOutputDir:  filepath.Join(baseDir, "readonly"),
		WriteableConfigOutputDir: filepath.Join(baseDir, "writeable"),
		QuadletFilesOutputDir:    filepath.Join(baseDir, "quadlet"),
		SystemdUnitOutputDir:     filepath.Join(baseDir, "systemd"),
		BinOutputDir:             filepath.Join(baseDir, "bin"),
		Api: ImageConfig{
			Image: "test-api-image",
			Tag:   "v1.0",
		},
		Periodic: ImageConfig{
			Image: "test-periodic-image",
			Tag:   "v2.0",
		},
	}
}

func createTempFile(t *testing.T, dir, filename, content string) string {
	t.Helper()

	filePath := filepath.Join(dir, filename)
	err := os.MkdirAll(filepath.Dir(filePath), 0755)
	require.NoError(t, err, "Failed to create directory")

	err = os.WriteFile(filePath, []byte(content), 0600)
	require.NoError(t, err, "Failed to write temp file")

	return filePath
}

func createTempDir(t *testing.T, baseDir string) string {
	t.Helper()

	dirPath := filepath.Join(baseDir, "testdir")
	err := os.MkdirAll(dirPath, 0755)
	require.NoError(t, err, "Failed to create directory")

	// Create some files in the directory
	createTempFile(t, dirPath, "file1.txt", "content1")
	createTempFile(t, dirPath, "file2.txt", "content2")

	// Create a subdirectory with a file
	subDir := filepath.Join(dirPath, "subdir")
	err = os.MkdirAll(subDir, 0755)
	require.NoError(t, err, "Failed to create subdirectory")
	createTempFile(t, subDir, "file3.txt", "content3")

	return dirPath
}

func verifyFileContent(t *testing.T, path, expectedContent string) {
	t.Helper()

	content, err := os.ReadFile(path)
	require.NoError(t, err, "Failed to read file %s", path)
	require.Equal(t, expectedContent, string(content), "File content mismatch for %s", path)
}

func verifyFileMode(t *testing.T, path string, expectedMode os.FileMode) {
	t.Helper()

	info, err := os.Stat(path)
	require.NoError(t, err, "Failed to stat file %s", path)
	require.Equal(t, expectedMode, info.Mode().Perm(), "File mode mismatch for %s", path)
}

func verifyDirExists(t *testing.T, path string) {
	t.Helper()

	info, err := os.Stat(path)
	require.NoError(t, err, "Directory does not exist: %s", path)
	require.True(t, info.IsDir(), "Path exists but is not a directory: %s", path)
}

func verifyFileExists(t *testing.T, path string) {
	t.Helper()

	info, err := os.Stat(path)
	require.NoError(t, err, "File does not exist: %s", path)
	require.False(t, info.IsDir(), "Path exists but is a directory: %s", path)
}

func TestProcessInstallManifest(t *testing.T) {
	tests := []struct {
		name           string
		setup          func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction
		verify         func(t *testing.T, config *RendererConfig)
		expectError    bool
		errorSubstring string
	}{
		{
			name: "copy non-templated file",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				srcFile := createTempFile(t, sourceDir, "test.txt", "test content")
				return []InstallAction{
					{
						Action:      ActionCopyFile,
						Source:      srcFile,
						Destination: filepath.Join(config.QuadletFilesOutputDir, "test.txt"),
						Template:    false,
						Mode:        RegularFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.QuadletFilesOutputDir, "test.txt")
				verifyFileExists(t, destPath)
				verifyFileContent(t, destPath, "test content")
				verifyFileMode(t, destPath, RegularFileMode)
			},
		},
		{
			name: "copy templated file with variable substitution",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				srcFile := createTempFile(t, sourceDir, "template.txt", "Image: {{.Api.Image}}:{{.Api.Tag}}\nPeriodic: {{.Periodic.Image}}:{{.Periodic.Tag}}")
				return []InstallAction{
					{
						Action:      ActionCopyFile,
						Source:      srcFile,
						Destination: filepath.Join(config.QuadletFilesOutputDir, "template.txt"),
						Template:    true,
						Mode:        RegularFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.QuadletFilesOutputDir, "template.txt")
				verifyFileExists(t, destPath)
				verifyFileContent(t, destPath, "Image: test-api-image:v1.0\nPeriodic: test-periodic-image:v2.0")
				verifyFileMode(t, destPath, RegularFileMode)
			},
		},
		{
			name: "When rendering the worker it should mount the initialized signer read-only",
			setup: func(t *testing.T, _ string, config *RendererConfig) []InstallAction {
				config.Worker = ImageConfig{Image: "worker", Tag: "test"}
				for _, action := range servicesManifest(config) {
					if filepath.Base(action.Source) == "flightctl-worker.container" {
						action.Source = filepath.Join(repositoryRoot(t), action.Source)
						return []InstallAction{action}
					}
				}
				t.Fatal("worker unit is missing from the install manifest")
				return nil
			},
			verify: func(t *testing.T, config *RendererConfig) {
				contents, err := os.ReadFile(filepath.Join(config.QuadletFilesOutputDir, "flightctl-worker.container"))
				require.NoError(t, err)
				for _, file := range []string{"client-signer.crt", "client-signer.key"} {
					require.Contains(t, string(contents), "Volume=/etc/flightctl/pki/flightctl-api/"+file+":/root/.flightctl/certs/enrollment/"+file+":ro,z")
				}
				require.Contains(t, string(contents), "After=flightctl-db-wait.service flightctl-db-migrate.service flightctl-kv.service flightctl-certs-init.service")
			},
		},
		{
			name: "When rendering the services only the worker should prepare and mount the credential secret",
			setup: func(t *testing.T, _ string, config *RendererConfig) []InstallAction {
				var actions []InstallAction
				for _, action := range servicesManifest(config) {
					switch filepath.Base(action.Source) {
					case "flightctl-api.container", "flightctl-worker.container", "resolve-installation-pull-auth":
						action.Source = filepath.Join(repositoryRoot(t), action.Source)
						actions = append(actions, action)
					}
				}
				require.Len(t, actions, 3)
				return actions
			},
			verify: func(t *testing.T, config *RendererConfig) {
				helper, err := os.Stat(filepath.Join(config.ReadOnlyConfigOutputDir, "flightctl-worker", "resolve-installation-pull-auth"))
				require.NoError(t, err)
				require.Equal(t, ExecutableFileMode, helper.Mode().Perm())

				api, err := os.ReadFile(filepath.Join(config.QuadletFilesOutputDir, "flightctl-api.container"))
				require.NoError(t, err)
				require.NotContains(t, string(api), "installation-pull-auth")

				worker, err := os.ReadFile(filepath.Join(config.QuadletFilesOutputDir, "flightctl-worker.container"))
				require.NoError(t, err)
				unit := string(worker)
				render := "--output-file /etc/flightctl/flightctl-worker/config.yaml"
				resolve := "ExecStartPre=/usr/share/flightctl/flightctl-worker/resolve-installation-pull-auth"
				require.Contains(t, unit, render)
				require.Contains(t, unit, resolve)
				require.Less(t, strings.Index(unit, render), strings.Index(unit, resolve))
				require.Contains(t, unit, "Secret=flightctl-installation-pull-auth,type=mount,mode=0600\n")
				require.Contains(t, unit, "ExecStopPost=/usr/share/flightctl/flightctl-worker/resolve-installation-pull-auth --rm\n")
				require.NotContains(t, unit, "Volume=/run/flightctl")
			},
		},
		{
			name: "copy file with executable permissions",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				srcFile := createTempFile(t, sourceDir, "script.sh", "#!/bin/bash\necho hello")
				return []InstallAction{
					{
						Action:      ActionCopyFile,
						Source:      srcFile,
						Destination: filepath.Join(config.BinOutputDir, "script.sh"),
						Template:    false,
						Mode:        ExecutableFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.BinOutputDir, "script.sh")
				verifyFileExists(t, destPath)
				verifyFileContent(t, destPath, "#!/bin/bash\necho hello")
				verifyFileMode(t, destPath, ExecutableFileMode)
			},
		},
		{
			name: "copy directory",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				srcDir := createTempDir(t, sourceDir)
				return []InstallAction{
					{
						Action:      ActionCopyDir,
						Source:      srcDir,
						Destination: filepath.Join(config.ReadOnlyConfigOutputDir, "copied_dir"),
						Mode:        RegularFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destDir := filepath.Join(config.ReadOnlyConfigOutputDir, "copied_dir")
				verifyDirExists(t, destDir)
				verifyFileContent(t, filepath.Join(destDir, "file1.txt"), "content1")
				verifyFileContent(t, filepath.Join(destDir, "file2.txt"), "content2")
				verifyFileContent(t, filepath.Join(destDir, "subdir", "file3.txt"), "content3")
			},
		},
		{
			name: "create empty file",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				return []InstallAction{
					{
						Action:      ActionCreateEmptyFile,
						Destination: filepath.Join(config.WriteableConfigOutputDir, "empty.txt"),
						Mode:        RegularFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.WriteableConfigOutputDir, "empty.txt")
				verifyFileExists(t, destPath)
				verifyFileContent(t, destPath, "")
				verifyFileMode(t, destPath, RegularFileMode)
			},
		},
		{
			name: "create empty directory",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				return []InstallAction{
					{
						Action:      ActionCreateEmptyDir,
						Destination: filepath.Join(config.WriteableConfigOutputDir, "emptydir"),
						Mode:        ExecutableFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.WriteableConfigOutputDir, "emptydir")
				verifyDirExists(t, destPath)
				verifyFileMode(t, destPath, ExecutableFileMode)
			},
		},
		{
			name: "multiple actions in sequence",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				srcFile1 := createTempFile(t, sourceDir, "file1.txt", "content1")
				srcFile2 := createTempFile(t, sourceDir, "file2.txt", "template: {{.Api.Image}}")

				return []InstallAction{
					{
						Action:      ActionCopyFile,
						Source:      srcFile1,
						Destination: filepath.Join(config.QuadletFilesOutputDir, "file1.txt"),
						Template:    false,
						Mode:        RegularFileMode,
					},
					{
						Action:      ActionCopyFile,
						Source:      srcFile2,
						Destination: filepath.Join(config.QuadletFilesOutputDir, "file2.txt"),
						Template:    true,
						Mode:        RegularFileMode,
					},
					{
						Action:      ActionCreateEmptyFile,
						Destination: filepath.Join(config.WriteableConfigOutputDir, "empty.txt"),
						Mode:        RegularFileMode,
					},
					{
						Action:      ActionCreateEmptyDir,
						Destination: filepath.Join(config.WriteableConfigOutputDir, "emptydir"),
						Mode:        ExecutableFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				verifyFileContent(t, filepath.Join(config.QuadletFilesOutputDir, "file1.txt"), "content1")
				verifyFileContent(t, filepath.Join(config.QuadletFilesOutputDir, "file2.txt"), "template: test-api-image")
				verifyFileExists(t, filepath.Join(config.WriteableConfigOutputDir, "empty.txt"))
				verifyDirExists(t, filepath.Join(config.WriteableConfigOutputDir, "emptydir"))
			},
		},
		{
			name: "create empty file that already exists",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				destPath := filepath.Join(config.WriteableConfigOutputDir, "existing.txt")
				err := os.MkdirAll(filepath.Dir(destPath), 0755)
				require.NoError(t, err, "Failed to create directory")
				err = os.WriteFile(destPath, []byte("existing content"), 0600)
				require.NoError(t, err, "Failed to create existing file")

				return []InstallAction{
					{
						Action:      ActionCreateEmptyFile,
						Destination: destPath,
						Mode:        RegularFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.WriteableConfigOutputDir, "existing.txt")
				verifyFileExists(t, destPath)
				// Should preserve existing content (not overwrite)
				verifyFileContent(t, destPath, "existing content")
			},
		},
		{
			name: "create empty directory that already exists",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				destPath := filepath.Join(config.WriteableConfigOutputDir, "existingdir")
				err := os.MkdirAll(destPath, 0755)
				require.NoError(t, err, "Failed to create existing directory")

				return []InstallAction{
					{
						Action:      ActionCreateEmptyDir,
						Destination: destPath,
						Mode:        ExecutableFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.WriteableConfigOutputDir, "existingdir")
				verifyDirExists(t, destPath)
			},
		},
		{
			name: "unknown action type returns error",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				return []InstallAction{
					{
						Action:      ActionType(999), // Invalid action type
						Destination: filepath.Join(config.WriteableConfigOutputDir, "test.txt"),
						Mode:        RegularFileMode,
					},
				}
			},
			verify:         func(t *testing.T, config *RendererConfig) {},
			expectError:    true,
			errorSubstring: "unknown action type",
		},
		{
			name: "copy file with nested directory creation",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				srcFile := createTempFile(t, sourceDir, "nested.txt", "nested content")
				return []InstallAction{
					{
						Action:      ActionCopyFile,
						Source:      srcFile,
						Destination: filepath.Join(config.QuadletFilesOutputDir, "deep", "nested", "path", "nested.txt"),
						Template:    false,
						Mode:        RegularFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.QuadletFilesOutputDir, "deep", "nested", "path", "nested.txt")
				verifyFileExists(t, destPath)
				verifyFileContent(t, destPath, "nested content")
			},
		},
		{
			name: "copy binary found in first directory",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				binDir1 := filepath.Join(sourceDir, "bin1")
				binDir2 := filepath.Join(sourceDir, "bin2")
				err := os.MkdirAll(binDir1, 0755)
				require.NoError(t, err)
				err = os.MkdirAll(binDir2, 0755)
				require.NoError(t, err)

				createTempFile(t, binDir1, "my-binary", "binary content from dir1")
				createTempFile(t, binDir2, "my-binary", "binary content from dir2")

				config.BinSourceDirs = []string{binDir1, binDir2}

				return []InstallAction{
					{
						Action:      ActionCopyBinary,
						Source:      "my-binary",
						Destination: filepath.Join(config.BinOutputDir, "my-binary"),
						Template:    false,
						Mode:        ExecutableFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.BinOutputDir, "my-binary")
				verifyFileExists(t, destPath)
				verifyFileContent(t, destPath, "binary content from dir1")
				verifyFileMode(t, destPath, ExecutableFileMode)
			},
		},
		{
			name: "copy binary found in second directory",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				binDir1 := filepath.Join(sourceDir, "bin1")
				binDir2 := filepath.Join(sourceDir, "bin2")
				err := os.MkdirAll(binDir1, 0755)
				require.NoError(t, err)
				err = os.MkdirAll(binDir2, 0755)
				require.NoError(t, err)

				createTempFile(t, binDir2, "my-binary", "binary content from dir2")

				config.BinSourceDirs = []string{binDir1, binDir2}

				return []InstallAction{
					{
						Action:      ActionCopyBinary,
						Source:      "my-binary",
						Destination: filepath.Join(config.BinOutputDir, "my-binary"),
						Template:    false,
						Mode:        ExecutableFileMode,
					},
				}
			},
			verify: func(t *testing.T, config *RendererConfig) {
				destPath := filepath.Join(config.BinOutputDir, "my-binary")
				verifyFileExists(t, destPath)
				verifyFileContent(t, destPath, "binary content from dir2")
				verifyFileMode(t, destPath, ExecutableFileMode)
			},
		},
		{
			name: "copy binary not found in any directory",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				binDir1 := filepath.Join(sourceDir, "bin1")
				binDir2 := filepath.Join(sourceDir, "bin2")
				err := os.MkdirAll(binDir1, 0755)
				require.NoError(t, err)
				err = os.MkdirAll(binDir2, 0755)
				require.NoError(t, err)

				config.BinSourceDirs = []string{binDir1, binDir2}

				return []InstallAction{
					{
						Action:      ActionCopyBinary,
						Source:      "nonexistent-binary",
						Destination: filepath.Join(config.BinOutputDir, "nonexistent-binary"),
						Template:    false,
						Mode:        ExecutableFileMode,
					},
				}
			},
			verify:         func(t *testing.T, config *RendererConfig) {},
			expectError:    true,
			errorSubstring: "not found in directories",
		},
		{
			name: "copy binary with empty source dirs",
			setup: func(t *testing.T, sourceDir string, config *RendererConfig) []InstallAction {
				config.BinSourceDirs = []string{}

				return []InstallAction{
					{
						Action:      ActionCopyBinary,
						Source:      "my-binary",
						Destination: filepath.Join(config.BinOutputDir, "my-binary"),
						Template:    false,
						Mode:        ExecutableFileMode,
					},
				}
			},
			verify:         func(t *testing.T, config *RendererConfig) {},
			expectError:    true,
			errorSubstring: "not found in directories",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sourceDir := t.TempDir()
			config := createTestConfig(t)

			manifest := tt.setup(t, sourceDir, config)

			logger := log.NewPrefixLogger("test")
			err := processInstallManifest(manifest, config, logger)

			if tt.expectError {
				require.Error(t, err, "Expected error but got none")
				if tt.errorSubstring != "" {
					require.Contains(t, err.Error(), tt.errorSubstring, "Expected error to contain %q", tt.errorSubstring)
				}
				return
			}

			require.NoError(t, err, "Unexpected error")

			tt.verify(t, config)
		})
	}
}
