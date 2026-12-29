package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runLikeSSH mimics ssh: arguments are joined with spaces and parsed by the
// login shell. The stubbed commands record whether they ran under sudo.
func runLikeSSH(t *testing.T, args []string, failing string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	record := filepath.Join(dir, "record")
	stubs := map[string]string{"sudo": "#!/bin/sh\nAS_ROOT=1 exec \"$@\"\n"}
	for _, name := range []string{"date", "dd", "rm", "systemctl"} {
		status := "0"
		if name == failing {
			status = "1"
		}
		stubs[name] = "#!/bin/sh\necho \"root=${AS_ROOT:-0} " + name + " $*\" >> '" + record + "'\nexit " + status + "\n"
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil { //nolint:gosec // stubs must be executable
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", strings.Join(args, " ")) //nolint:gosec // test-controlled script
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	runErr := cmd.Run()
	out, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out)), runErr
}

func TestVMRootScriptArgs(t *testing.T) {
	hostTime := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	reset := []string{
		"root=1 date -u -s 2030-01-02T03:04:05",
		"root=1 dd of=/dev/urandom bs=512 count=1",
		"root=1 rm -f /var/lib/flightctl/certs/agent.csr",
	}
	start := []string{
		"root=1 systemctl daemon-reload",
		"root=1 systemctl reset-failed flightctl-agent",
		"root=1 systemctl start flightctl-agent",
	}
	for _, tc := range []struct {
		name    string
		script  string
		failing string
		want    []string
		wantErr bool
	}{
		{"When a snapshot is reset it should run every step as root", vmSnapshotResetScript(hostTime), "", reset, false},
		{"When a reset step fails it should run the rest and report the failure", vmSnapshotResetScript(hostTime), "date", reset, true},
		{"When the agent is started it should run every step as root", startAgentScript, "", start, false},
		{"When the agent does not start it should report the failure", startAgentScript, "systemctl", start, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runLikeSSH(t, vmRootScriptArgs(tc.script), tc.failing)
			if want := strings.Join(tc.want, "\n"); got != want {
				t.Fatalf("commands run:\n%s\nwant:\n%s", got, want)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
