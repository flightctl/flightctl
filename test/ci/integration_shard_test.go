package ci

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func integrationShard(t *testing.T, index, total int) []string {
	t.Helper()
	cmd := exec.Command("bash", "../scripts/integration_shard.sh", strconv.Itoa(index), strconv.Itoa(total)) //nolint:gosec // G204: fixed script with integer arguments
	out, err := cmd.Output()
	require.NoError(t, err)
	return strings.Fields(string(out))
}

// A suite missing from every shard would silently stop running in CI.
func TestIntegrationShardsCoverEverySuiteOnce(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}", "../integration/...").Output()
	require.NoError(t, err)
	all := strings.Fields(string(out))
	require.NotEmpty(t, all)

	for _, total := range []int{1, 2, 5, 7} {
		t.Run("When split into "+strconv.Itoa(total)+" it should assign every suite exactly once", func(t *testing.T) {
			var assigned []string
			for i := range total {
				shard := integrationShard(t, i, total)
				require.NotEmpty(t, shard, "shard %d", i)
				assigned = append(assigned, shard...)
			}
			require.ElementsMatch(t, all, assigned)
		})
	}
}

func TestIntegrationShardRunsGinkgoOnPackageDirectories(t *testing.T) {
	cmd := exec.Command("make", "-C", "../..", "-s", "-n", "_integration_test", "INTEGRATION_SHARD=0", "INTEGRATION_SHARDS=6")
	cmd.Env = withoutEnv(os.Environ(), "TEST_DIR", "INTEGRATION_SHARD", "INTEGRATION_SHARDS", "INTEGRATION_PROCS", "TESTS")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	require.Contains(t, string(out), "test/integration/service", "Ginkgo must receive package directories")
	require.NotContains(t, string(out), "github.com/flightctl/flightctl/test/integration/service", "import paths are not filesystem directories")
}

func withoutEnv(env []string, keys ...string) []string {
	drop := make(map[string]bool, len(keys))
	for _, key := range keys {
		drop[key] = true
	}
	var filtered []string
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !drop[key] {
			filtered = append(filtered, entry)
		}
	}
	return filtered
}

func TestIntegrationWorkflowRunsEveryShard(t *testing.T) {
	raw, err := os.ReadFile("../../.github/workflows/integration-tests.yaml")
	require.NoError(t, err)
	var workflow struct {
		Jobs map[string]struct {
			Env      map[string]string `yaml:"env"`
			Needs    string            `yaml:"needs"`
			Strategy struct {
				Matrix struct {
					Shard []int `yaml:"shard"`
				} `yaml:"matrix"`
			} `yaml:"strategy"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &workflow))

	shard := workflow.Jobs["shard"]
	total, err := strconv.Atoi(shard.Env["INTEGRATION_SHARDS"])
	require.NoError(t, err)
	want := make([]int, total)
	for i := range want {
		want[i] = i
	}
	require.Equal(t, want, shard.Strategy.Matrix.Shard)
	require.Equal(t, "shard", workflow.Jobs["integration-tests"].Needs, "the required check must wait for the shards")
}
