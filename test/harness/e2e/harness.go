package e2e

/*
VM Pool Pattern - The Only Supported Way to Manage VMs

The harness enforces a strict VM pool pattern to ensure proper test isolation and performance:

1. BEFORE SUITE (Once per worker):
   - Call e2e.RegisterVMPoolCleanup() to register cleanup
   - Call e2e.SetupVMForWorker(workerID, tempDir, sshPort) to create VM for this worker
   - VM is created once and reused across all tests

2. BEFORE EACH (Before each test):
   - Use e2e.NewTestHarnessWithVMPool(ctx, workerID) to get harness with VM from pool
   - Call harness.SetupVMFromPoolAndStartAgent(workerID) to revert to pristine snapshot and start agent

3. DURING TESTS:
   - Use the VM from the pool, never create new VMs
   - All VM state changes are isolated through snapshots
   - Each test starts with a pristine VM state

4. AFTER EACH:
   - Clean up test resources with harness.CleanUpAllResources()
   - Call harness.Cleanup(true) to clean up harness

5. AFTER SUITE:
   - VM cleanup is handled by make scripts after all tests complete

REMOVED METHODS (violated VM pool pattern):
- NewTestHarness() - Created VMs directly (removed)
- NewTestHarnessWithoutVM() - Manual VM setup (removed)
- AddVM() / AddMultipleVMs() - Created VMs outside pool (removed)
- StartMultipleVMAndEnroll() - Created multiple VMs directly (removed)

Example usage:
```go
var _ = BeforeSuite(func() {
    e2e.RegisterVMPoolCleanup()
    workerID = GinkgoParallelProcess()
    _, err = e2e.SetupVMForWorker(workerID, os.TempDir(), 2233)
    Expect(err).ToNot(HaveOccurred())
})

var _ = BeforeEach(func() {
    harness, err = e2e.NewTestHarnessWithVMPool(ctx, workerID)
    Expect(err).ToNot(HaveOccurred())
    err = harness.SetupVMFromPoolAndStartAgent(workerID)
    Expect(err).ToNot(HaveOccurred())
    // Handle device enrollment in test as needed
})
```
*/

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
	"github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/internal/client"
	service "github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/test/harness/e2e/vm"
	"github.com/flightctl/flightctl/test/util"
	"github.com/google/go-cmp/cmp"
	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"sigs.k8s.io/yaml"
)

const fiveSecondTimeout = 5 * time.Second

// setupSnapshotRestoreTimeout is the maximum time allowed for VM snapshot restore in BeforeEach.
const setupSnapshotRestoreTimeout = 10 * time.Minute

const (
	cliRateLimitRetryAttempts       = 8
	cliRateLimitRetryDelay          = 2 * time.Second
	cliRateLimitResponseStatus      = "response status: 429"
	cliRateLimitServerReturned      = "server returned 429"
	cliRateLimitExceeded            = "rate limit exceeded"
	cliLoginRateLimitExceededOutput = "Login rate limit exceeded, please try again later"
	flightctlAgentStartAttempts     = 5
	flightctlAgentStartRetryDelay   = 2 * time.Second
)

const (
	POLLING     = "250ms"
	POLLINGLONG = "1s"
	TIMEOUT     = "5m"
	LONGTIMEOUT = "10m"
)

// Service name constants for flightctl deployment components.
const (
	ServiceAPI      = "flightctl-api"
	ServiceWorker   = "flightctl-worker"
	ServicePeriodic = "flightctl-periodic"
	ServiceUI       = "flightctl-ui"
	ServiceDB       = "flightctl-db"
)

// Operation constants for RBAC testing
const (
	OperationCreate = "create"
	OperationUpdate = "update"
	OperationGet    = "get"
	OperationList   = "list"
	OperationDelete = "delete"
	OperationAll    = "all"
)

type Harness struct {
	Client             *apiclient.ClientWithResponses
	ImageBuilderClient *client.ImageBuilderClient
	Context            context.Context
	ctxCancel          context.CancelFunc
	startTime          time.Time

	VM vm.TestVMInterface

	// Git repository management
	gitRepos   map[string]string // map of repo name to repo path
	gitWorkDir string            // working directory for git operations

	// clientWrapper stores the Client wrapper for token refresh management
	clientWrapper *client.Client

	// panicCheckRegistered guards against duplicate DeferCleanup registration per test spec
	panicCheckRegistered bool
}

// ResourceTestConfig represents a test configuration for resource operations
// with different success expectations per resource group
type ResourceTestConfig struct {
	Resources     []string
	ShouldSucceed bool
}

// findTopLevelDir is unused but kept for potential future use
func findTopLevelDir() string { //nolint:unused
	currentWorkDirectory, err := os.Getwd()
	Expect(err).ToNot(HaveOccurred())

	parts := strings.Split(currentWorkDirectory, "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "test" {
			path := strings.Join(parts[:i], "/")
			logrus.Debugf("Top-level directory: %s", path)
			return path
		}
	}
	Fail("Could not find top-level directory")
	// this return is not reachable, but we need to satisfy the compiler
	return ""
}

// ReadClientConfig returns the client config for at the specified location. The default config path is used if no path is
// specified
func (h *Harness) ReadClientConfig(filePath string) (*client.Config, error) {
	if filePath == "" {
		defaultPath, err := client.DefaultFlightctlClientConfigPath()
		if err != nil {
			return nil, fmt.Errorf("failed to get default client config path: %w", err)
		}
		filePath = defaultPath
	}
	return client.ParseConfigFile(filePath)
}

// RefreshClient recreates the FlightCtl API client and ImageBuilder client from the config file.
// This is useful after login when the config file has been updated with new authentication or organization information.
func (h *Harness) RefreshClient() error {
	baseDir, err := client.DefaultFlightctlClientConfigPath()
	if err != nil {
		return fmt.Errorf("failed to get client config path: %w", err)
	}

	c, err := client.NewFromConfigFile(baseDir)
	if err != nil {
		return fmt.Errorf("failed to recreate client: %w", err)
	}

	config, err := client.ParseConfigFile(baseDir)
	if err != nil {
		return fmt.Errorf("failed to parse config for imagebuilder client: %w", err)
	}
	imageBuilderServer := config.GetImageBuilderServer()
	var ibClient *client.ImageBuilderClient
	if imageBuilderServer != "" {
		ibClient, err = client.NewImageBuilderClientFromConfig(config, baseDir, imageBuilderServer, config.Organization)
		if err != nil {
			return fmt.Errorf("failed to recreate imagebuilder client: %w", err)
		}
	}

	if err := c.Start(h.Context); err != nil {
		c.Stop()
		return fmt.Errorf("failed to start client: %w", err)
	}
	if ibClient != nil {
		if err := ibClient.Start(h.Context); err != nil {
			ibClient.Stop()
			c.Stop()
			return fmt.Errorf("failed to start imagebuilder client: %w", err)
		}
	}

	oldClientWrapper := h.clientWrapper
	oldImageBuilderClient := h.ImageBuilderClient
	h.clientWrapper = c
	h.Client = c.ClientWithResponses
	h.ImageBuilderClient = ibClient
	if oldClientWrapper != nil {
		oldClientWrapper.Stop()
	}
	if oldImageBuilderClient != nil {
		oldImageBuilderClient.Stop()
	}

	logrus.Infof("Refreshed FlightCtl API client from config file")
	return nil
}

// GetDefaultK8sContext returns the current kubectl context name.
func (h *Harness) GetDefaultK8sContext() (string, error) {
	out, err := h.SH("kubectl", "config", "current-context")
	if err != nil {
		return "", fmt.Errorf("failed to get current kubectl context: %w", err)
	}
	ctx := strings.TrimSpace(out)
	if ctx == "" {
		return "", fmt.Errorf("kubectl context is empty")
	}
	return ctx, nil
}

// RefreshCluster refreshes the Kubernetes client by re-reading the kubeconfig.
// This is useful after switching kubectl contexts or logging in as a different user.
func (h *Harness) RefreshCluster() error {
	return h.RefreshClient()
}

// ExtractAuthURL extracts the authentication URL from an AuthProvider based on its type
func ExtractAuthURL(provider *v1beta1.AuthProvider) string {
	if provider == nil {
		return ""
	}
	providerType, _ := provider.Spec.Discriminator()
	switch providerType {
	case string(v1beta1.K8s):
		if k8sSpec, err := provider.Spec.AsK8sProviderSpec(); err == nil {
			return k8sSpec.ApiUrl
		}
	case string(v1beta1.Oidc):
		if oidcSpec, err := provider.Spec.AsOIDCProviderSpec(); err == nil {
			return oidcSpec.Issuer
		}
	case string(v1beta1.Aap):
		if aapSpec, err := provider.Spec.AsAapProviderSpec(); err == nil {
			return aapSpec.ApiUrl
		}
	case string(v1beta1.Oauth2):
		if oauth2Spec, err := provider.Spec.AsOAuth2ProviderSpec(); err == nil {
			return oauth2Spec.AuthorizationUrl
		}
	}
	return ""
}

// MarkClientAccessTokenExpired updates the client configuration at the specified path by marking the token as expired
// If no path is supplied, the default config path will be used
func (h *Harness) MarkClientAccessTokenExpired(filePath string) error {
	if filePath == "" {
		defaultPath, err := client.DefaultFlightctlClientConfigPath()
		if err != nil {
			return fmt.Errorf("failed to get default client config path: %w", err)
		}
		filePath = defaultPath
	}
	cfg, err := client.ParseConfigFile(filePath)
	if err != nil {
		return err
	}
	// expire the token by making setting the time to one minute ago
	cfg.AuthInfo.AccessTokenExpiry = time.Now().Add(-1 * time.Minute).Format(time.RFC3339Nano)
	return cfg.Persist(filePath)
}

// Harness cleanup, this will delete the VM and cancel the context
// if something failed we try to gather logs, console logs are optional
// and can be enabled by setting printConsole to true
func (h *Harness) Cleanup(printConsole bool) {
	testFailed := CurrentSpecReport().Failed()

	if testFailed {
		fmt.Println("==========================================================")
		fmt.Printf("oops... %s failed\n", CurrentSpecReport().FullText())
	}

	// Clean up the single VM (if it exists)
	if h.VM != nil {
		if running, _ := h.VM.IsRunning(); running && testFailed {
			fmt.Println("VM is running, attempting to get logs and details")
			stdout, _ := h.VM.RunSSH([]string{"sudo", "systemctl", "status", "flightctl-agent"}, nil)
			fmt.Print("\n\n\n")
			fmt.Println("============ systemctl status flightctl-agent ============")
			fmt.Println(stdout.String())
			fmt.Println("=============== logs for flightctl-agent =================")
			fmt.Println(h.ReadPrimaryVMAgentLogs("", util.FLIGHTCTL_AGENT_SERVICE))
			if printConsole {
				fmt.Println("======================= VM Console =======================")
				fmt.Println(h.VM.GetConsoleOutput())
			}
			fmt.Println("==========================================================")
			fmt.Print("\n\n\n")
		}
		err := h.VM.ForceDelete()
		Expect(err).ToNot(HaveOccurred())
	}

	// Callers that create git repos must call CleanupGitRepositories(config, keyPath) before Cleanup.

	diffTime := time.Since(h.startTime)
	fmt.Printf("Test took %s\n", diffTime)

	// Stop the client wrapper if it exists
	if h.clientWrapper != nil {
		h.clientWrapper.Stop()
	}
	if h.ImageBuilderClient != nil {
		h.ImageBuilderClient.Stop()
	}

	// Cancel the context to stop any blocking operations
	h.ctxCancel()
}

// PrintAgentLogsIfFailed prints flightctl-agent journalctl logs from all boots if the current test failed.
// This is useful for VM pool-based tests where Cleanup is not called and logs need to be captured on failure.
func (h *Harness) PrintAgentLogsIfFailed() {
	if !CurrentSpecReport().Failed() {
		return
	}

	if h.VM == nil {
		return
	}

	running, err := h.VM.IsRunning()
	if err != nil || !running {
		return
	}

	logrus.Infof("Test failed: %s", CurrentSpecReport().FullText())

	stdout, _ := h.VM.RunSSH([]string{"sudo", "systemctl", "status", "flightctl-agent"}, nil)
	logrus.Infof("systemctl status flightctl-agent:\n%s", stdout.String())

	logrus.Infof("flightctl-agent logs (all boots):")
	logs, err := h.ReadPrimaryVMAgentLogs("", util.FLIGHTCTL_AGENT_SERVICE)
	if err != nil {
		logrus.Errorf("Failed to read agent logs: %v", err)
	} else {
		logrus.Infof("%s", logs)
	}
}

// CaptureDeploymentLogsIfFailed captures deployment pod logs to the artifacts
// directory when the current test has failed. Intended to be called from AfterEach
// alongside PrintAgentLogsIfFailed.
func (h *Harness) CaptureDeploymentLogsIfFailed() {
	if !CurrentSpecReport().Failed() {
		return
	}

	artifactDir := filepath.Join(util.GetTopLevelDir(), "artifacts", "deployment-logs", h.GetTestIDFromContext())
	if err := os.MkdirAll(artifactDir, 0o755); err != nil {
		logrus.Errorf("CaptureDeploymentLogsIfFailed: failed to create artifact dir: %v", err)
		return
	}

	if err := h.CaptureDeploymentLogs(artifactDir); err != nil {
		logrus.Errorf("CaptureDeploymentLogsIfFailed: %v", err)
	}
}

// checkLogsForPanicAVC checks both agent VM logs and service pod logs for
// Go panics and SELinux AVC denials, failing the current test if any are found.
// Registered via DeferCleanup in SetTestContext so it runs for every test.
func (h *Harness) checkLogsForPanicAVC(sinceTime time.Time) {
	var findings []string
	sinceArg := sinceTime.UTC().Format(time.RFC3339)

	if h.VM != nil {
		if running, err := h.VM.IsRunning(); err == nil && running {
			logs, err := h.ReadPrimaryVMAgentLogs(sinceArg, util.FLIGHTCTL_AGENT_SERVICE)
			if err != nil {
				logrus.Warnf("checkLogsForPanicAVC: failed to read agent logs: %v", err)
			} else {
				findings = append(findings, scanForPanicAVC(logs, "flightctl-agent")...)
			}
		}
	}
	if isK8sEnvironment() {
		// Look up each service's namespace: the API runs in the external
		// namespace, worker and periodic in the internal one, and kubectl logs
		// reports success when a selector matches nothing.
		services := []string{ServiceAPI, ServiceWorker, ServicePeriodic}
		serviceFindings := make([][]string, len(services))
		g := new(errgroup.Group)
		for i, svc := range services {
			g.Go(func() error {
				cmdCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				nsOut, err := exec.CommandContext(cmdCtx, "kubectl", "get", "pods", "--all-namespaces", //nolint:gosec // svc iterates a hardcoded list
					"-l", "flightctl.service="+svc, "-o", "jsonpath={.items[0].metadata.namespace}").Output()
				cancel()
				if err != nil {
					logrus.Warnf("checkLogsForPanicAVC: failed to find namespace for %s: %v", svc, err)
					return nil
				}
				if len(nsOut) == 0 {
					return nil
				}
				cmdCtx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
				out, err := exec.CommandContext(cmdCtx, "kubectl", "logs", "-n", string(nsOut), "-l", "flightctl.service="+svc, //nolint:gosec // namespace is a CLI arg, not a shell string
					"--since-time="+sinceArg, "--tail=5000").Output()
				cancel()
				if err != nil {
					logrus.Warnf("checkLogsForPanicAVC: failed to read logs for %s: %v", svc, err)
					return nil
				}
				serviceFindings[i] = scanForPanicAVC(string(out), svc)
				return nil
			})
		}
		// The goroutines record their own errors and always return nil.
		_ = g.Wait()
		for _, svcFindings := range serviceFindings {
			findings = append(findings, svcFindings...)
		}
	}

	if len(findings) > 0 {
		report := CurrentSpecReport()
		msg := fmt.Sprintf("Detected panic/AVC during test [%s] labels=[%s]:\n%s",
			report.FullText(), strings.Join(report.Labels(), ", "), strings.Join(findings, "\n"))
		GinkgoWriter.Println(msg)
		Fail(msg)
	} else {
		GinkgoWriter.Println("checkLogsForPanicAVC: no panic/AVC found in service/agent logs")
	}
}

// scanForPanicAVC scans log text for lines containing "panic:" or "avc:" (case-insensitive)
// and returns formatted findings tagged with the given source name.
func scanForPanicAVC(logs, source string) []string {
	var findings []string
	for i, line := range strings.Split(logs, "\n") {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "panic:") || strings.Contains(lower, "avc:") {
			findings = append(findings, fmt.Sprintf("  [%s] line %d: %s", source, i+1, line))
		}
	}
	return findings
}

// isK8sEnvironment returns true if running in a Kubernetes-based environment (KIND or OCP).
// Checks E2E_ENVIRONMENT first; falls back to kubectl context availability.
func isK8sEnvironment() bool {
	if env := os.Getenv("E2E_ENVIRONMENT"); env != "" {
		return env == "kind" || env == "ocp" || env == "k8s"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "kubectl", "config", "current-context").Run() == nil
}

// isQuadletEnvironment returns true if running in a quadlet (systemd + Podman) environment.
func isQuadletEnvironment() bool {
	if env := os.Getenv("E2E_ENVIRONMENT"); env != "" {
		isQuadlet := env == "quadlet"
		logrus.Infof("E2E_ENVIRONMENT is set to %q, isQuadlet=%v", env, isQuadlet)
		return isQuadlet
	}
	isActive := exec.Command("sudo", "systemctl", "is-active", ServiceAPI+".service").Run() == nil
	logrus.Infof("E2E_ENVIRONMENT not set, detecting quadlet via systemctl: isActive=%v", isActive)
	return isActive
}

// GetServiceLogs returns the logs from the specified service using journalctl.
// This is useful for debugging service output and capturing logs from the latest service invocation.
func (h *Harness) GetServiceLogs(serviceName string) (string, error) {
	return h.VM.GetServiceLogs(serviceName)
}

// GetFlightctlAgentLogs returns the logs from the flightctl-agent service using journalctl.
func (h *Harness) GetFlightctlAgentLogs() (string, error) {
	return h.VM.GetServiceLogs("flightctl-agent")
}

// CaptureDeploymentLogs fetches logs from the flightctl deployment services
// and stores each as an artifact file in the given directory.
// In Kubernetes environments, services are discovered dynamically via the
func (h *Harness) CaptureDeploymentLogs(artifactDir string) error {
	if isK8sEnvironment() {
		services, err := discoverK8sFlightctlServices()
		if err != nil {
			return fmt.Errorf("CaptureDeploymentLogs: service discovery failed: %w", err)
		}
		if len(services) == 0 {
			GinkgoWriter.Println("CaptureDeploymentLogs: no flightctl services discovered in cluster, skipping")
			return nil
		}
		return h.captureK8sServiceLogs(artifactDir, services)
	}
	if isQuadletEnvironment() {
		services := []string{
			ServiceAPI,
			ServiceWorker,
			ServicePeriodic,
			ServiceUI,
			ServiceDB,
		}
		return h.captureQuadletServiceLogs(artifactDir, services)
	}

	GinkgoWriter.Println("CaptureDeploymentLogs: unknown environment, skipping")
	return nil
}

// discoverK8sFlightctlServices returns the unique set of flightctl.service
// label values from pods across all namespaces. This avoids hardcoding the
// list of deployed services.
func discoverK8sFlightctlServices() ([]string, error) {
	out, err := exec.Command("kubectl", "get", "pods", "--all-namespaces",
		"-l", "flightctl.service",
		"-o", "jsonpath={.items[*].metadata.labels.flightctl\\.service}").Output()
	if err != nil {
		return nil, fmt.Errorf("kubectl get pods failed: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	seen := map[string]struct{}{}
	var services []string
	for _, s := range strings.Fields(string(out)) {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			services = append(services, s)
		}
	}
	return services, nil
}

// getK8sServicePodLogs fetches logs from pods matching flightctl.service=<svc>.
// Extra kubectl-logs arguments (e.g. --since-time, --tail) can be passed via extraArgs.
func getK8sServicePodLogs(svc string, extraArgs ...string) ([]byte, error) {
	nsOut, err := exec.Command("kubectl", "get", "pods", "--all-namespaces", //nolint:gosec
		"-l", "flightctl.service="+svc, "-o", "jsonpath={.items[0].metadata.namespace}").Output()
	if err != nil || len(nsOut) == 0 {
		return nil, fmt.Errorf("no pods found for %s", svc)
	}

	args := []string{"logs", "-n", string(nsOut), "-l", "flightctl.service=" + svc}
	args = append(args, extraArgs...)
	return exec.Command("kubectl", args...).Output() //nolint:gosec
}

func (h *Harness) captureK8sServiceLogs(artifactDir string, services []string) error {
	var errs []error
	for _, svc := range services {
		out, err := getK8sServicePodLogs(svc, "--tail=-1")
		if err != nil {
			GinkgoWriter.Printf("CaptureDeploymentLogs: %s: %v, skipping\n", svc, err)
			errs = append(errs, fmt.Errorf("%s: %w", svc, err))
			continue
		}

		filename := fmt.Sprintf("deployment_%s_logs.txt", svc)
		if writeErr := os.WriteFile(filepath.Join(artifactDir, filename), out, 0o600); writeErr != nil {
			errs = append(errs, fmt.Errorf("writing %s: %w", filename, writeErr))
			continue
		}
		GinkgoWriter.Printf("CaptureDeploymentLogs: wrote %s\n", filepath.Join(artifactDir, filename))
	}
	return errors.Join(errs...)
}

func (h *Harness) captureQuadletServiceLogs(artifactDir string, services []string) error {
	host := os.Getenv("QUADLET_HOST")
	sshUser := os.Getenv("E2E_SSH_USER")
	sshKeyPath := os.Getenv("E2E_SSH_KEY_PATH")
	sshPassword := os.Getenv("E2E_SSH_PASSWORD")
	remote := sshUser != "" && host != "" && host != "localhost" && host != "127.0.0.1"

	var errs []error
	for _, svc := range services {
		unit := svc + ".service"

		var cmd *exec.Cmd
		if remote {
			sshArgs := []string{"-o", "StrictHostKeyChecking=no"}
			usePassword := sshKeyPath == "" && sshPassword != ""
			if sshKeyPath != "" {
				sshArgs = append(sshArgs, "-o", "BatchMode=yes", "-i", sshKeyPath)
			} else if !usePassword {
				sshArgs = append(sshArgs, "-o", "BatchMode=yes")
			}
			sshArgs = append(sshArgs, fmt.Sprintf("%s@%s", sshUser, host))
			sshArgs = append(sshArgs, fmt.Sprintf("sudo journalctl -u %s --no-pager", unit))

			if usePassword {
				cmd = exec.Command("sshpass", append([]string{"-e", "ssh"}, sshArgs...)...) //nolint:gosec
				cmd.Env = append(os.Environ(), "SSHPASS="+sshPassword)
			} else {
				cmd = exec.Command("ssh", sshArgs...) //nolint:gosec
			}
		} else {
			cmd = exec.Command("sudo", "journalctl", "-u", unit, "--no-pager") //nolint:gosec
		}

		out, err := cmd.Output()
		if err != nil {
			GinkgoWriter.Printf("CaptureDeploymentLogs: failed to get logs for %s: %v\n", unit, err)
			errs = append(errs, fmt.Errorf("%s: %w", svc, err))
			continue
		}

		filename := fmt.Sprintf("deployment_%s_logs.txt", svc)
		if writeErr := os.WriteFile(filepath.Join(artifactDir, filename), out, 0o600); writeErr != nil {
			errs = append(errs, fmt.Errorf("writing %s: %w", filename, writeErr))
			continue
		}
		GinkgoWriter.Printf("CaptureDeploymentLogs: wrote %s\n", filepath.Join(artifactDir, filename))
	}
	return errors.Join(errs...)
}

// GetEnrollmentIDFromServiceLogs returns the enrollment ID from the service logs using journalctl.
// This is more reliable than console output as it captures service output regardless of how the service is started.
func (h *Harness) GetEnrollmentIDFromServiceLogs(serviceName string) string {
	// Wait for the enrollment ID in the service logs
	enrollmentId := ""
	Eventually(func() string {
		// Get logs from the latest service invocation using systemd invocation ID
		output, err := h.GetServiceLogs(serviceName)
		if err != nil {
			logrus.Debugf("Failed to get service logs: %v", err)
			return ""
		}
		enrollmentId = util.GetEnrollmentIdFromText(output)
		return enrollmentId
	}, TIMEOUT, POLLING).ShouldNot(BeEmpty(), fmt.Sprintf("Enrollment ID not found in %s service logs", serviceName))

	return enrollmentId
}

func (h *Harness) WaitForEnrollmentRequest(id string) *v1beta1.EnrollmentRequest {
	var enrollmentRequest *v1beta1.EnrollmentRequest
	Eventually(func() *v1beta1.EnrollmentRequest {
		resp, _ := h.Client.GetEnrollmentRequestWithResponse(h.Context, id)
		if resp != nil && resp.JSON200 != nil {
			enrollmentRequest = resp.JSON200
		}
		return enrollmentRequest
	}, TIMEOUT, POLLING).ShouldNot(BeNil())
	return enrollmentRequest
}

func (h *Harness) ApproveEnrollment(id string, approval *v1beta1.EnrollmentRequestApproval) {
	Expect(approval).NotTo(BeNil())

	logrus.Infof("Approving device enrollment: %s", id)
	h.addTestLabelToEnrollmentApprovalRequest(approval)
	apr, err := h.Client.ApproveEnrollmentRequestWithResponse(h.Context, id, *approval)
	Expect(err).ToNot(HaveOccurred())

	// Debug the response
	logrus.Infof("Response status code: %d", apr.StatusCode())
	logrus.Infof("Response body: %s", string(apr.Body))
	logrus.Infof("JSON200 is nil: %v", apr.JSON200 == nil)

	// Handle different response status codes
	switch apr.StatusCode() {
	case 200:
		Expect(apr.JSON200).NotTo(BeNil())
		logrus.Infof("Approved device enrollment: %s", id)
	case 400:
		// Check if it's already approved
		if apr.JSON400 != nil && strings.Contains(apr.JSON400.Message, "already approved") {
			logrus.Infof("Enrollment request %s is already approved", id)
			return
		}
		// If it's a different 400 error, fail the test
		if apr.JSON400 != nil {
			Fail(fmt.Sprintf("Failed to approve enrollment request: %s", apr.JSON400.Message))
		} else {
			Fail("Failed to approve enrollment request: 400 Bad Request")
		}
	default:
		Fail(fmt.Sprintf("Unexpected status code: %d", apr.StatusCode()))
	}
}

func (h *Harness) StartVMAndEnroll() string {
	err := h.VM.RunAndWaitForSSH()
	Expect(err).ToNot(HaveOccurred())

	deviceId, _ := h.EnrollAndWaitForOnlineStatus()
	return deviceId
}

func (h *Harness) ApiEndpoint() string {
	ep := os.Getenv("API_ENDPOINT")
	Expect(ep).NotTo(BeEmpty(), "API_ENDPOINT environment variable must be set")
	return ep
}

func (h *Harness) setArgsInCmd(cmd *exec.Cmd, args ...string) {
	for _, arg := range args {
		replacedArg := strings.ReplaceAll(arg, "${API_ENDPOINT}", h.ApiEndpoint())
		cmd.Args = append(cmd.Args, replacedArg)
	}
}

func (h *Harness) ReplaceVariableInString(s string, old string, new string) string {
	if s == "" || old == "" {
		replacedString := strings.ReplaceAll(s, old, new)
		return replacedString
	}
	return ""
}

func (h *Harness) RunInteractiveCLI(args ...string) (io.WriteCloser, io.ReadCloser, error) {
	cmd := exec.Command(flightctlPath()) //nolint:gosec // flightctlPath constructs path from project directory structure for test purposes
	h.setArgsInCmd(cmd, args...)

	// create a pty/tty pair (requires /dev/ptmx + devpts so slaves exist under /dev/pts/)

	var ptmx, tty *os.File
	var err error

	Eventually(func() error {
		ptmx, tty, err = pty.Open()
		if err != nil {
			return err
		}
		return nil
	}, TIMEOUT, POLLING).Should(Succeed(), "failed to open pty/tty pair")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty

	if err := cmd.Start(); err != nil {
		_ = ptmx.Close()
		_ = tty.Close()
		return nil, nil, fmt.Errorf("error starting interactive process: %w", err)
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			logrus.Errorf("error waiting for interactive process: %v", err)
		} else {
			logrus.Info("interactive process exited successfully")
		}
		if err := tty.Close(); err != nil {
			logrus.Errorf("error closing tty: %v", err)
		}
	}()

	return ptmx, ptmx, nil
}

func (h *Harness) CLIWithStdin(stdin string, args ...string) (string, error) {
	return h.SHWithStdin(stdin, flightctlPath(), false, args...)
}

// CLIWithStdinRedacted runs the flightctl CLI with the given stdin, suppressing stdin from logs.
// Use this when stdin contains credentials or other sensitive data.
func (h *Harness) CLIWithStdinRedacted(stdin string, args ...string) (string, error) {
	return h.SHWithStdin(stdin, flightctlPath(), true, args...)
}

// SHWithStdin runs a command with stdin. Set redactStdin to true to suppress stdin from logs (e.g. secrets).
func (h *Harness) SHWithStdin(stdin, command string, redactStdin bool, args ...string) (string, error) {
	stdinLog := stdin
	if redactStdin {
		stdinLog = "<redacted>"
	}

	var output []byte
	var err error
	var cmd *exec.Cmd
	ctx := h.Context
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 1; attempt <= cliRateLimitRetryAttempts; attempt++ {
		cmd = exec.CommandContext(ctx, command)
		cmd.Stdin = strings.NewReader(stdin)
		h.setArgsInCmd(cmd, args...)

		logrus.Infof("running: %s with stdin: %s", strings.Join(redactCommandArgs(cmd.Args), " "), stdinLog)
		output, err = cmd.CombinedOutput()
		if err == nil || !isCLIRateLimitOutput(string(output)) || attempt == cliRateLimitRetryAttempts {
			break
		}
		logrus.Warnf("%s hit API rate limit, retrying attempt %d/%d in %s", cmd.Args[0], attempt+1, cliRateLimitRetryAttempts, cliRateLimitRetryDelay)
		select {
		case <-ctx.Done():
			return string(output), ctx.Err()
		case <-time.After(cliRateLimitRetryDelay):
		}
	}

	if err != nil {
		logrus.Errorf("executing cli: %s", err)
		// keeping standard error output for debugging, otherwise log output
		// will make it very hard to read
		fmt.Fprintf(GinkgoWriter, "output: %s\n", string(output))
	}

	return string(output), err
}

// isCLIRateLimitOutput reports whether CLI output indicates an API rate limit.
func isCLIRateLimitOutput(output string) bool {
	normalizedOutput := strings.ToLower(output)
	return strings.Contains(output, cliRateLimitResponseStatus) ||
		strings.Contains(output, cliRateLimitServerReturned) ||
		strings.Contains(normalizedOutput, cliRateLimitExceeded)
}

// redactCommandArgs returns a copy of args with known credential-bearing values
// replaced before command lines are written to logs.
func redactCommandArgs(args []string) []string {
	redactedArgs := slices.Clone(args)
	redactNext := false
	for i, arg := range redactedArgs {
		if redactNext {
			redactedArgs[i] = "<redacted>"
			redactNext = false
			continue
		}
		if isSensitiveArg(arg) {
			if strings.Contains(arg, "=") {
				redactedArgs[i] = redactInlineArgValue(arg)
			} else {
				redactNext = true
			}
		}
	}
	return redactedArgs
}

// isSensitiveArg reports whether an argument key carries a value that must not
// be written to logs.
func isSensitiveArg(arg string) bool {
	switch arg {
	case "--token", "-p", "--password", "--client-key", "--client-key-data":
		return true
	default:
		return strings.HasPrefix(arg, "--token=") ||
			strings.HasPrefix(arg, "--password=") ||
			strings.HasPrefix(arg, "--client-key=") ||
			strings.HasPrefix(arg, "--client-key-data=")
	}
}

// redactInlineArgValue replaces the value in a --flag=value style argument.
func redactInlineArgValue(arg string) string {
	key, _, found := strings.Cut(arg, "=")
	if !found {
		return arg
	}
	return key + "=<redacted>"
}

func flightctlPath() string {
	return filepath.Join(util.GetTopLevelDir(), "/bin/flightctl")
}

// GetFlightctlPath returns the path to the flightctl binary
func (h *Harness) GetFlightctlPath() string {
	return flightctlPath()
}

// GetFlightctlRestorePath returns the path to the flightctl-restore binary (same directory as the CLI).
func (h *Harness) GetFlightctlRestorePath() string {
	return filepath.Join(util.GetTopLevelDir(), "bin", "flightctl-restore")
}

// GetFlightctlBackupPath returns the path to the flightctl-backup binary (same directory as the CLI).
func (h *Harness) GetFlightctlBackupPath() string {
	return filepath.Join(util.GetTopLevelDir(), "bin", "flightctl-backup")
}

func (h *Harness) CLI(args ...string) (string, error) {
	return h.CLIWithStdin("", args...)
}

// CLIWithEnvAndShell runs a shell command with custom environment variables (for complex commands with pipes)
func (h *Harness) CLIWithEnvAndShell(env map[string]string, shellCommand string) (string, error) {
	cmd := exec.Command("bash", "-c", shellCommand)

	// Set custom environment variables
	if env != nil {
		cmd.Env = os.Environ()
		for key, value := range env {
			cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", key, value))
		}
	}

	logrus.Infof("running shell command with env: %v", env)
	output, err := cmd.CombinedOutput()
	if err != nil {
		logrus.Errorf("executing shell command: %s", err)
		// keeping standard error output for debugging, otherwise log output
		// will make it very hard to read
		fmt.Fprintf(GinkgoWriter, "output: %s\n", string(output))
	}

	return string(output), err
}

func (h *Harness) SH(command string, args ...string) (string, error) {
	return h.SHWithStdin("", command, false, args...)
}

func updateResourceWithRetries(updateFunc func() error) {
	Eventually(func() error {
		return updateFunc()
	}, TIMEOUT, "1s").Should(BeNil())
}

func checkForResourceChange[T any](resource T, lastResource string) string {
	// Diffing every poll is expensive with the faster agent status interval.
	// Keep it available for debugging without paying for it on every wait.
	if os.Getenv("E2E_DEBUG_RESOURCE_DIFF") == "" {
		return ""
	}
	yamlData, err := yaml.Marshal(resource)
	Expect(err).ToNot(HaveOccurred())

	current := string(yamlData)

	if lastResource != "" && current != lastResource {
		var prev any
		var curr any

		err = yaml.Unmarshal([]byte(lastResource), &prev)
		Expect(err).ToNot(HaveOccurred())
		err = yaml.Unmarshal(yamlData, &curr)
		Expect(err).ToNot(HaveOccurred())

		if d := cmp.Diff(prev, curr); d != "" {
			GinkgoWriter.Println("")
			GinkgoWriter.Println("==================== Resource change  ==================")
			GinkgoWriter.Println(d)
			GinkgoWriter.Println("==================================================================")
		}
	}

	return current
}

func ensureResourceContents[T any](id string, description string, fetch func(string) (T, error), condition func(T) bool, timeout string) {
	lastResourcePrint := ""
	Consistently(func() error {
		logrus.Infof("Ensuring condition: %q stays consistent", description)
		resource, err := fetch(id)
		Expect(err).NotTo(HaveOccurred())
		lastResourcePrint = checkForResourceChange(resource, lastResourcePrint)
		if condition(resource) {
			return nil
		}
		return fmt.Errorf("resource: %s not updated", id)
	}, timeout, "2s").Should(BeNil())
}

func waitForResourceContents[T any](id string, description string, fetch func(string) (T, error), condition func(T) bool, timeout string) {
	lastResourcePrint := ""
	pollingRate := "250ms"

	logrus.Infof("Waiting for condition: %q to be met - polling every %s, timeout=%s", description, pollingRate, timeout)
	Eventually(func() error {
		logrus.Debugf("Waiting for condition: %q to be met", description)
		resource, err := fetch(id)
		Expect(err).NotTo(HaveOccurred())

		lastResourcePrint = checkForResourceChange(resource, lastResourcePrint)

		if condition(resource) {
			return nil
		}
		return fmt.Errorf("resource: %s not updated", id)
	}, timeout, pollingRate).Should(BeNil())
}

func (h *Harness) WaitForOnlineStatus(deviceId string) *v1beta1.Device {
	var device *v1beta1.Device
	Eventually(func() error {
		response, err := h.GetDeviceWithStatusSystem(deviceId)
		if err != nil {
			return err
		}
		if response == nil || response.JSON200 == nil || response.JSON200.Status == nil {
			return fmt.Errorf("device %s status not ready", deviceId)
		}
		device = response.JSON200
		if device.Status.Summary.Status != v1beta1.DeviceSummaryStatusOnline {
			return fmt.Errorf("device %s summary status is %s", deviceId, device.Status.Summary.Status)
		}
		if device.Status.Summary.Info == nil || *device.Status.Summary.Info != service.DeviceStatusInfoHealthy {
			return fmt.Errorf("device %s is not healthy", deviceId)
		}
		return nil
	}, TIMEOUT, POLLING).Should(Succeed())
	logrus.Infof("The device %s is online", deviceId)
	return device
}

func (h *Harness) EnrollAndWaitForOnlineStatus(labels ...map[string]string) (string, *v1beta1.Device) {
	deviceId := h.GetEnrollmentIDFromServiceLogs("flightctl-agent")
	logrus.Infof("Enrollment ID found in flightctl-agent service logs: %s", deviceId)
	Expect(deviceId).NotTo(BeNil())

	h.WaitForEnrollmentRequest(deviceId)
	h.ApproveEnrollment(deviceId, h.TestEnrollmentApproval(labels...))
	logrus.Infof("The device %s was approved", deviceId)

	device := h.WaitForOnlineStatus(deviceId)
	return deviceId, device
}

func (h *Harness) TestEnrollmentApproval(labels ...map[string]string) *v1beta1.EnrollmentRequestApproval {
	mergedLabels := map[string]string{"test-id": h.GetTestIDFromContext()}
	for _, label := range labels {
		for k, v := range label {
			mergedLabels[k] = v
		}
	}
	return &v1beta1.EnrollmentRequestApproval{
		Approved: true,
		Labels:   &mergedLabels,
	}
}

// TestResourceLabels returns the test-id label used by e2e cleanup.
func (h *Harness) TestResourceLabels() (map[string]string, error) {
	if h == nil {
		return nil, fmt.Errorf("harness is nil")
	}
	if h.Context == nil {
		return nil, fmt.Errorf("test ID not found in harness context")
	}
	testID, ok := h.Context.Value(util.TestIDKey).(string)
	if !ok || testID == "" {
		return nil, fmt.Errorf("test ID not found in harness context")
	}
	return map[string]string{"test-id": testID}, nil
}

func (h *Harness) CleanUpAllTestResources() error {
	if h.VM != nil {
		if err := h.StopFlightCtlAgent(); err != nil {
			logrus.Warnf("Failed to stop agent before cleanup: %v", err)
		}
	}
	return h.CleanUpTestResources(util.ResourceTypes[:]...)
}

func (h *Harness) CleanUpResource(resourceType string, resourceName string) (string, error) {
	logrus.Infof("Deleting resource %s of resource type %s", resourceName, resourceType)
	resource := resourceType + "/" + resourceName
	return h.CLI("delete", resource)
}

// CleanUpTestResources deletes only resources that have the test label for the current test
func (h *Harness) CleanUpTestResources(resourceTypes ...string) error {
	testID := h.GetTestIDFromContext()
	logrus.Infof("Cleaning up resources with test-id: %s", testID)

	// First, handle enrollment requests specially since they don't support labels
	if err := h.cleanUpEnrollmentRequests(testID); err != nil {
		return fmt.Errorf("failed to clean up enrollment requests: %w", err)
	}

	// Fetch the per-type resource lists concurrently. The CLI calls are
	// independent read-only processes, and the delete phase below preserves
	// the original resource-type order.
	type resourceList struct {
		output string
		err    error
	}
	lists := make([]resourceList, len(resourceTypes))
	g := new(errgroup.Group)
	for i, resourceType := range resourceTypes {
		if resourceType == util.EnrollmentRequest {
			continue
		}
		g.Go(func() error {
			output, err := h.CLI("get", resourceType, "-l", fmt.Sprintf("test-id=%s", testID), "-o", "name")
			lists[i] = resourceList{output: output, err: err}
			return nil
		})
	}
	// The goroutines record their own errors and always return nil.
	_ = g.Wait()

	// Then clean up other resource types that support labels
	for i, resourceType := range resourceTypes {
		// Skip enrollment requests as they're handled separately
		if resourceType == util.EnrollmentRequest {
			continue
		}

		resources := lists[i].output
		if lists[i].err != nil {
			// If no resources found, that's fine
			logrus.Debugf("No %s resources found with test-id %s", resourceType, testID)
			continue
		}

		resources = strings.TrimSpace(resources)
		if resources == "" {
			logrus.Debugf("No %s resources found with test-id %s", resourceType, testID)
			continue
		}

		// Parse resource names from the output
		// Output format: "resourcetype/name1\nresourcetype/name2\n..."
		resourceNames := []string{}
		lines := strings.Split(resources, "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			resourceNames = append(resourceNames, resourceNameFromCLIOutput(line))
		}

		if len(resourceNames) == 0 {
			logrus.Debugf("No %s resource names found with test-id %s", resourceType, testID)
			continue
		}

		// Delete resources individually. Bulk deletes can partially succeed before
		// a rate-limit response, which makes retries fail on already-deleted names.
		for _, resourceName := range resourceNames {
			output, err := h.CLI("delete", resourceType, resourceName)
			if err != nil {
				if isCLINotFoundOutput(output) {
					logrus.Debugf("%s resource %s was already deleted during cleanup for test-id %s", resourceType, resourceName, testID)
					continue
				}
				logrus.Infof("Error deleting %s resource %s with test-id %s: %v", resourceType, resourceName, testID, err)
				return fmt.Errorf("deleting %s resource %s: %w", resourceType, resourceName, err)
			}
		}

		logrus.Infof("Successfully deleted %d %s resources with test-id %s: %v", len(resourceNames), resourceType, testID, resourceNames)
	}

	logrus.Infof("Successfully cleaned up all test resources with test-id %s", testID)
	return nil
}

// resourceNameFromCLIOutput extracts the resource name from CLI "-o name" output.
func resourceNameFromCLIOutput(resource string) string {
	if !strings.Contains(resource, "/") {
		return resource
	}
	parts := strings.Split(resource, "/")
	return parts[len(parts)-1]
}

// isCLINotFoundOutput reports whether CLI output describes a missing resource.
func isCLINotFoundOutput(output string) bool {
	output = strings.ToLower(output)
	return strings.Contains(output, "not found") ||
		strings.Contains(output, "response status: 404") ||
		strings.Contains(output, "server returned 404")
}

// cleanUpEnrollmentRequests handles the special case for enrollment requests
// Since enrollment requests don't support labels, we need to:
// 1. Delete pending ERs whose spec.labels include the test-id (simulator skip-auto-approve path)
// 2. Get devices with the test label
// 3. Delete enrollment requests with the same names as those devices
func (h *Harness) cleanUpEnrollmentRequests(testID string) error {
	logrus.Debugf("Cleaning up enrollment requests for test-id: %s", testID)

	if err := h.deleteEnrollmentRequestsBySpecTestID(testID); err != nil {
		return fmt.Errorf("deleting enrollment requests by spec test-id: %w", err)
	}

	// Get devices with the test label
	devices, err := h.CLI("get", util.Device, "-l", fmt.Sprintf("test-id=%s", testID), "-o", "name")
	if err != nil {
		// If no devices found, that's fine - no enrollment requests to clean up
		logrus.Debugf("No devices found with test-id %s, skipping enrollment request cleanup", testID)
		return nil
	}

	devices = strings.TrimSpace(devices)
	if devices == "" {
		logrus.Debugf("No devices found with test-id %s, skipping enrollment request cleanup", testID)
		return nil
	}

	// Parse device names from the output
	deviceNames := []string{}
	lines := strings.Split(devices, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Extract just the name part from "device/name"
		if strings.Contains(line, "/") {
			parts := strings.Split(line, "/")
			if len(parts) == 2 {
				deviceNames = append(deviceNames, parts[1])
			}
		}
	}

	if len(deviceNames) == 0 {
		logrus.Debugf("No device names found with test-id %s, skipping enrollment request cleanup", testID)
		return nil
	}

	// Delete enrollment requests with the same names as the devices
	for _, deviceName := range deviceNames {
		_, err := h.CLI("delete", util.EnrollmentRequest, deviceName)
		if err != nil {
			// Log the error but don't fail the cleanup - enrollment requests might already be deleted
			logrus.Debugf("Error deleting enrollment request %s: %v (this might be expected if already deleted)", deviceName, err)
		} else {
			logrus.Debugf("Successfully deleted enrollment request: %s", deviceName)
		}
	}

	logrus.Infof("Completed enrollment request cleanup for test-id %s", testID)
	return nil
}

// Generic function to read and unmarshal YAML into the given target type
func getYamlResourceByFile[T any](yamlFile string) T {
	if yamlFile == "" {
		gomega.Expect(fmt.Errorf("yaml file path cannot be empty")).ToNot(gomega.HaveOccurred())
	}

	fileBytes, err := os.ReadFile(yamlFile)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "failed to read yaml file %s: %v", yamlFile, err)

	var resource T
	err = yaml.Unmarshal(fileBytes, &resource)
	gomega.Expect(err).ToNot(gomega.HaveOccurred(), "failed to unmarshal yaml file %s: %v", yamlFile, err)

	return resource
}

// Wrapper function for Shell command to get resources by name
func (h *Harness) GetResourcesByName(resourceType string, resourceName ...string) (string, error) {
	var args []string

	if len(resourceName) > 0 && resourceName[0] != "" {
		args = []string{"get", fmt.Sprintf("%s/%s", resourceType, resourceName[0]), "-o", "name"}
	} else {
		args = []string{"get", resourceType, "-o", "name"}
	}

	return h.CLI(args...)
}

// Wrapper function for Device
func (h *Harness) GetDeviceByYaml(deviceYaml string) v1beta1.Device {
	return getYamlResourceByFile[v1beta1.Device](deviceYaml)
}

// Wrapper function for Fleet
func (h *Harness) GetFleetByYaml(fleetYaml string) v1beta1.Fleet {
	return getYamlResourceByFile[v1beta1.Fleet](fleetYaml)
}

// Wrapper function for Repository
func (h *Harness) GetRepositoryByYaml(repoYaml string) v1beta1.Repository {
	return getYamlResourceByFile[v1beta1.Repository](repoYaml)
}

// Wrapper function for ResourceSync
func (h *Harness) GetResourceSyncByYaml(rSyncYaml string) v1beta1.ResourceSync {
	return getYamlResourceByFile[v1beta1.ResourceSync](rSyncYaml)
}

// Wrapper function for EnrollmentRequest
func (h *Harness) GetEnrollmentRequestByYaml(erYaml string) *v1beta1.EnrollmentRequest {
	return getYamlResourceByFile[*v1beta1.EnrollmentRequest](erYaml)
}

// Wrapper function for CertificateSigningRequest
func (h *Harness) GetCertificateSigningRequestByYaml(csrYaml string) v1beta1.CertificateSigningRequest {
	return getYamlResourceByFile[v1beta1.CertificateSigningRequest](csrYaml)
}

// Create a repository resource
func (h *Harness) CreateRepository(repositorySpec v1beta1.RepositorySpec, metadata v1beta1.ObjectMeta) error {
	// Add test label to metadata
	h.addTestLabelToResource(&metadata)

	repository := v1beta1.Repository{
		ApiVersion: v1beta1.RepositoryAPIVersion,
		Kind:       v1beta1.RepositoryKind,

		Metadata: metadata,
		Spec:     repositorySpec,
	}
	response, err := h.Client.CreateRepositoryWithResponse(h.Context, repository)
	if err != nil {
		return err
	}
	if response.StatusCode() != http.StatusCreated {
		return fmt.Errorf("create Repository %s: HTTP %d", lo.FromPtr(metadata.Name), response.StatusCode())
	}
	return nil
}

// ReplaceRepository ensures the specified repository exists and is updated to the appropriate values
func (h *Harness) ReplaceRepository(repositorySpec v1beta1.RepositorySpec, metadata v1beta1.ObjectMeta) error {
	repository := v1beta1.Repository{
		ApiVersion: v1beta1.RepositoryAPIVersion,
		Kind:       v1beta1.RepositoryKind,

		Metadata: metadata,
		Spec:     repositorySpec,
	}
	_, err := h.Client.ReplaceRepositoryWithResponse(h.Context, *metadata.Name, repository)
	return err
}

// DeleteRepository deletes the specified repository
func (h *Harness) DeleteRepository(name string) error {
	_, err := h.Client.DeleteRepository(h.Context, name)
	return err
}

// getIPTablesCommand returns the appropriate iptables command (iptables or ip6tables)
// based on the IP version. Resolves hostnames and respects IPV6_ONLY environment variable.
func getIPTablesCommand(host string) string {
	ip := net.ParseIP(host)
	if ip == nil {
		if ips, err := net.LookupIP(host); err == nil && len(ips) > 0 {
			ip = ips[0]
		}
	}
	if ip != nil && ip.To4() == nil {
		return "ip6tables"
	}
	return "iptables"
}

func tcpNetworkTableRule(ip, port string, remove bool) []string {
	flag := "-A" // Add rule
	if remove {
		flag = "-D" // Delete rule
	}

	iptablesCmd := getIPTablesCommand(ip)

	rule := []string{iptablesCmd, flag, "OUTPUT"}

	if ip != "" {
		rule = append(rule, "-d", ip)
	}

	if port != "" {
		rule = append(rule, "-p", "tcp", "--dport", port)
	}

	rule = append(rule, "-j", "DROP")

	return rule
}

func buildIPTablesCmd(ip, port string, remove bool) []string {
	rule := tcpNetworkTableRule(ip, port, remove)
	return append([]string{"sudo"}, rule...)
}

// SimulateNetworkFailure blocks VM traffic to the given registry host:port via iptables.
// Caller must pass the registry host and port (e.g. from infra provider or env).
func (h *Harness) SimulateNetworkFailure(registryHost, registryPort string) error {
	if registryHost == "" || registryPort == "" {
		return fmt.Errorf("registry host and port are required for network failure simulation")
	}

	blockCmd := buildIPTablesCmd(registryHost, registryPort, false)
	blockCommands := [][]string{blockCmd}

	for _, cmd := range blockCommands {
		stdout, err := h.VM.RunSSH(cmd, nil)
		if err != nil {
			return fmt.Errorf("failed to simulate network failure %v: %v, stdout: %s", cmd, err, stdout)
		}
	}

	// List iptables rules for debugging (use appropriate command based on IP version)
	iptablesListCmd := getIPTablesCommand(registryHost)
	stdout, err := h.VM.RunSSH([]string{"sudo", iptablesListCmd, "-L", "OUTPUT"}, nil)
	if err != nil {
		logrus.Warnf("Failed to list %s rules: %v", iptablesListCmd, err)
	} else {
		logrus.Debugf("Current %s rules:\n%s", iptablesListCmd, stdout.String())
	}

	return nil
}

// SimulateNetworkFailureForCLI adds an entry to iptables to drop tcp traffic to the specified port:ip
// It returns a function that will only execute once to undo the iptables modification
func (h *Harness) SimulateNetworkFailureForCLI(ip, port string) (func() error, error) {
	args := tcpNetworkTableRule(ip, port, false)

	_, err := h.SH("sudo", args...)
	noop := func() error { return nil }
	if err != nil {
		return noop, fmt.Errorf("failed to add iptables rule %v: %w", args, err)
	}

	var once sync.Once
	var respErr error = nil
	return func() error {
		once.Do(func() { respErr = h.FixNetworkFailureForCLI(ip, port) })
		return respErr
	}, nil
}

// FixNetworkFailure unblocks VM traffic to the given registry host:port and flushes DNS cache.
// Caller must pass the same registry host and port used in SimulateNetworkFailure.
func (h *Harness) FixNetworkFailure(registryHost, registryPort string) error {
	if registryHost == "" || registryPort == "" {
		return fmt.Errorf("registry host and port are required for network failure fix")
	}

	unblockCmd := buildIPTablesCmd(registryHost, registryPort, true)
	unblockCommands := [][]string{unblockCmd}

	for _, cmd := range unblockCommands {
		stdout, err := h.VM.RunSSH(cmd, nil)
		if err != nil {
			return fmt.Errorf("failed to resume the network %v: %v, stdout: %s", cmd, err, stdout)
		}
	}

	// Clear any remaining DNS cache
	// Best-effort DNS cache flush; a failure does not affect the test.
	_, _ = h.VM.RunSSH([]string{"sudo", "systemd-resolve", "--flush-caches"}, nil)

	// List iptables rules for debugging (use appropriate command based on IP version)
	iptablesListCmd := getIPTablesCommand(registryHost)
	stdout, err := h.VM.RunSSH([]string{"sudo", iptablesListCmd, "-L", "OUTPUT"}, nil)
	if err != nil {
		logrus.Warnf("Failed to list %s rules: %v", iptablesListCmd, err)
	} else {
		logrus.Debugf("Current %s rules after recovery:\n%s", iptablesListCmd, stdout.String())
	}

	return nil
}

// FixNetworkFailureForCLI removes an entry from iptables if it exists. returns an error
// if no entry for the ip:port combo exists
func (h *Harness) FixNetworkFailureForCLI(ip, port string) error {
	args := tcpNetworkTableRule(ip, port, true)

	_, err := h.SH("sudo", args...)
	if err != nil {
		return fmt.Errorf("failed to remove iptables rule %v: %w", args, err)
	}
	// Best-effort DNS cache flush; a failure does not affect the test.
	_, _ = h.SH("sudo", "systemd-resolve", "--flush-caches")

	return nil
}

// CheckRunningContainers verifies the expected number of running containers on the VM.
func (h *Harness) CheckRunningContainers() (string, error) {
	// Use a shell so the pipe is interpreted correctly.
	cmd := "sudo podman ps --filter status=running --format '{{.Names}}' | wc -l"
	out, err := h.VM.RunSSH(vmShellCommandArgs(cmd), nil)
	if err != nil {
		return "", err
	}
	return out.String(), nil
}

// GetFreeLocalPort returns an available local TCP port.
func (h *Harness) GetFreeLocalPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// GetOrganizationID returns the first organization ID from the API.
func (h *Harness) GetOrganizationID() (string, error) {
	resp, err := h.Client.ListOrganizationsWithResponse(h.Context, nil)
	if err != nil {
		return "", err
	}
	if resp.JSON200 == nil {
		if resp.StatusCode() != 200 {
			return "", fmt.Errorf("ListOrganizationsWithResponse: HTTP %d: %s", resp.StatusCode(), string(resp.Body))
		}
		return "", fmt.Errorf("no organizations response")
	}
	if len(resp.JSON200.Items) == 0 {
		return "", fmt.Errorf("no organizations returned")
	}
	name := resp.JSON200.Items[0].Metadata.Name
	if name == nil || *name == "" {
		return "", fmt.Errorf("organization name is empty")
	}
	return *name, nil
}

// GetOrganizationIDByDisplayName returns the organization ID (UUID) whose Spec.DisplayName matches the given display name.
func (h *Harness) GetOrganizationIDByDisplayName(displayName string) (string, error) {
	if displayName == "" {
		return "", fmt.Errorf("display name is empty")
	}
	resp, err := h.Client.ListOrganizationsWithResponse(h.Context, nil)
	if err != nil {
		return "", err
	}
	if resp.JSON200 == nil {
		if resp.StatusCode() != 200 {
			return "", fmt.Errorf("ListOrganizationsWithResponse: HTTP %d: %s", resp.StatusCode(), string(resp.Body))
		}
		return "", fmt.Errorf("no organizations response")
	}
	for _, org := range resp.JSON200.Items {
		if org.Spec != nil && org.Spec.DisplayName != nil && *org.Spec.DisplayName == displayName {
			if org.Metadata.Name != nil && *org.Metadata.Name != "" {
				return *org.Metadata.Name, nil
			}
		}
	}
	return "", fmt.Errorf("no organization found with displayName %q", displayName)
}

func (h *Harness) CheckApplicationDirectoryExist(applicationName string) error {
	_, err := h.VM.RunSSH([]string{"test", "-d", "/etc/compose/manifests/" + applicationName}, nil)
	return err
}

func (h *Harness) CheckApplicationComposeFileExist(applicationName string, ComposeFile string) error {
	_, err := h.VM.RunSSH([]string{"test", "-f", "/etc/compose/manifests/" + applicationName + "/" + ComposeFile}, nil)
	return err
}

func (h Harness) CheckApplicationStatus(deviceId string, applicationName string) (v1beta1.ApplicationStatusType, error) {
	device, err := h.GetDevice(deviceId)
	if err != nil {
		return "", fmt.Errorf("failed to get device %s: %w", deviceId, err)
	}
	for _, appStatus := range device.Status.Applications {
		if appStatus.Name == applicationName {
			return appStatus.Status, nil
		}
	}
	return "", nil // Application status not found, return empty status and no error
}

func (h *Harness) CheckEnvInjectedToApplication(envVarName string, image string) (string, error) {
	containersOutput, err := h.VM.RunSSH([]string{"sudo", "podman", "ps"}, nil)
	if err != nil {
		return "", fmt.Errorf("failed to list containers: %w", err)
	}
	lines := strings.Split(containersOutput.String(), "\n")
	var containerIDs []string
	for _, line := range lines {
		if strings.Contains(line, image) {
			parts := strings.SplitN(line, " ", 2)
			if len(parts) == 2 {
				containerID := strings.TrimSpace(parts[0])
				containerIDs = append(containerIDs, containerID)
				envOutput, err := h.VM.RunSSH([]string{"sudo", "podman", "exec", containerID, "printenv", envVarName}, nil)
				if err == nil {
					return strings.TrimSpace(envOutput.String()), nil
				}
			}
		}
	}
	if len(containerIDs) == 0 {
		logrus.Warnf("No containers with image %s found", image)
		return "", nil // No error, but also no value found
	} else {
		logrus.Warnf("Environment variable '%s' not found in any of %d containers", envVarName, len(containerIDs))
		return "", nil // No error, but also no value found
	}
}

// RunGetDevices executes "get devices" CLI command with optional arguments.
func (h *Harness) RunGetDevices(args ...string) (string, error) {
	allArgs := append([]string{"get", "devices"}, args...)
	return h.CLI(allArgs...)
}

// ManageResource performs an operation ("apply", "delete", "approve" or "deny") on a specified resource.
func (h *Harness) ManageResource(operation, resource string, args ...string) (string, error) {
	switch operation {
	case "apply":
		return h.applyResourceWithTestLabels(resource)

	case "delete":
		deleteArgs := []string{"delete"}
		if resource != "" {
			deleteArgs = append(deleteArgs, resource)
		}
		deleteArgs = append(deleteArgs, args...)
		return h.CLI(deleteArgs...)

	case "approve":
		approveArgs := []string{"approve"}
		if resource != "" {
			approveArgs = append(approveArgs, resource)
		}
		approveArgs = append(approveArgs, args...)
		return h.CLI(approveArgs...)

	case "deny":
		// If no resource and no extra args → call bare `flightctl deny`
		if resource == "" && len(args) == 0 {
			return h.CLI("deny")
		}
		denyArgs := []string{"deny"}
		if resource != "" {
			denyArgs = append(denyArgs, resource)
		}
		denyArgs = append(denyArgs, args...)
		return h.CLI(denyArgs...)

	default:
		return "", fmt.Errorf("unsupported operation: %s", operation)
	}
}

// applyResourceWithTestLabels reads a YAML file, adds test labels to the resource, and applies it
func (h *Harness) applyResourceWithTestLabels(yamlPath string) (string, error) {
	// Read the YAML file
	fileBytes, err := os.ReadFile(yamlPath)
	if err != nil {
		return "", fmt.Errorf("failed to read yaml file %s: %w", yamlPath, err)
	}

	// Parse the YAML to add test labels
	modifiedYAML, err := h.addTestLabelsToYAML(string(fileBytes))
	if err != nil {
		return "", fmt.Errorf("failed to add test labels to yaml: %w", err)
	}

	// Apply the modified YAML
	return h.CLIWithStdin(modifiedYAML, "apply", "-f", "-")
}

func (h *Harness) ApplyResource(yamlPath string) (string, error) {
	// Read the YAML file
	fileBytes, err := os.ReadFile(yamlPath)
	if err != nil {
		return "", fmt.Errorf("failed to read yaml file %s: %w", yamlPath, err)
	}

	// Apply the modified YAML
	return h.CLIWithStdin(string(fileBytes), "apply", "-f", "-")
}

// addTestLabelsToYAML adds test labels to all resources in the YAML content
func (h *Harness) addTestLabelsToYAML(yamlContent string) (string, error) {
	testID := h.GetTestIDFromContext()

	// Parse the YAML document
	var resource map[string]interface{}
	if err := yaml.Unmarshal([]byte(yamlContent), &resource); err != nil {
		return "", fmt.Errorf("failed to parse yaml document: %w", err)
	}

	// Add test label to metadata
	if metadata, ok := resource["metadata"].(map[string]interface{}); ok {
		if labels, ok := metadata["labels"].(map[string]interface{}); ok {
			labels["test-id"] = testID
		} else {
			metadata["labels"] = map[string]interface{}{"test-id": testID}
		}
	} else {
		resource["metadata"] = map[string]interface{}{"labels": map[string]interface{}{"test-id": testID}}
	}

	// Marshal back to YAML
	modifiedDoc, err := yaml.Marshal(resource)
	if err != nil {
		return "", fmt.Errorf("failed to marshal modified yaml: %w", err)
	}

	return string(modifiedDoc), nil
}

func conditionExists(conditions []v1beta1.Condition, predicate func(condition *v1beta1.Condition) bool) bool {
	for _, condition := range conditions {
		if predicate(&condition) {
			return true
		}
	}
	return false
}

// ConditionExists checks if a specific condition exists for the device with the given type, status, and reason.
func ConditionExists(d *v1beta1.Device, condType v1beta1.ConditionType, condStatus v1beta1.ConditionStatus, condReason string) bool {
	return conditionExists(d.Status.Conditions, func(condition *v1beta1.Condition) bool {
		return condition.Type == condType && condition.Status == condStatus && condition.Reason == condReason
	})
}

// ConditionStatusExists returns true if the specified type and status exists on the condition slice
func ConditionStatusExists(conditions []v1beta1.Condition, condType v1beta1.ConditionType, status v1beta1.ConditionStatus) bool {
	return conditionExists(conditions, func(condition *v1beta1.Condition) bool {
		return condition.Type == condType && condition.Status == status
	})
}

func (h *Harness) WaitForClusterRegistered(deviceId string, timeout time.Duration) error {
	start := time.Now()

	// Retry loop
	for {
		// Fetch managed cluster information
		out, err := exec.Command("bash", "-c", "oc get managedcluster").CombinedOutput()
		if err != nil {
			// Ignore error and retry after sleep
			if time.Since(start) > timeout {
				return fmt.Errorf("timed out waiting for managedcluster to be registered")
			}
			time.Sleep(5 * time.Second)
			continue
		}

		// Check device status
		response, err := h.GetDeviceWithStatusSystem(deviceId)
		if err != nil {
			return err
		}
		if response == nil {
			// If response is nil, retry
			if time.Since(start) > timeout {
				return fmt.Errorf("timed out waiting for managedcluster to be registered")
			}
			time.Sleep(5 * time.Second)
			continue
		}

		device := response.JSON200
		// Check if device metadata is valid and matches the managed cluster name
		if (device != nil && device.Metadata != v1beta1.ObjectMeta{} && device.Metadata.Name != nil) {
			if strings.Contains(string(out), *device.Metadata.Name) {
				return nil // Success: managed cluster is registered
			}
		}

		// If we haven't found a match, retry after sleeping
		if time.Since(start) > timeout {
			return fmt.Errorf("timed out waiting for managedcluster to be registered")
		}
		time.Sleep(5 * time.Second)
	}
}

func (h *Harness) WaitForFileInDevice(filePath string, timeout string, polling string) (*bytes.Buffer, error) {
	readyMsg := "The file was found"
	script := fmt.Sprintf(`
				timeout=%s
				elapsed=0
				while ! sudo test -f %s; do
				if [ "$elapsed" -ge "$timeout" ]; then
					echo "Timeout waiting for %s"
					exit 1
				fi
				echo "Waiting for %s..."
				sleep 5
				elapsed=$((elapsed + %s))
				done
				echo %s
				`, timeout, filePath, filePath, filePath, polling, readyMsg)
	return h.VM.RunSSH([]string{"sudo", "bash", "-c", script}, nil)
}

// newTestHarnessBase creates the base test harness with common setup.
// This is used by both NewTestHarnessWithoutVM and NewTestHarnessWithVMPool.
func newTestHarnessBase(ctx context.Context) (*Harness, error) {
	startTime := time.Now()

	baseDir, err := client.DefaultFlightctlClientConfigPath()
	if err != nil {
		return nil, fmt.Errorf("failed to get client config path: %w", err)
	}

	c, err := client.NewFromConfigFile(baseDir)
	if err != nil {
		return nil, fmt.Errorf("failed to create client: %w", err)
	}

	// Parse config to get imagebuilder server URL
	config, err := client.ParseConfigFile(baseDir)
	if err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	// Create imagebuilder client - server must be configured
	imageBuilderServer := config.GetImageBuilderServer()
	if imageBuilderServer == "" {
		return nil, fmt.Errorf("imagebuilder server URL not configured in client config")
	}
	ibClient, err := client.NewImageBuilderClientFromConfig(config, baseDir, imageBuilderServer, config.Organization)
	if err != nil {
		return nil, fmt.Errorf("failed to create imagebuilder client: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)

	// Initialize git repository management
	gitWorkDir := filepath.Join(GinkgoT().TempDir(), "git-repos")
	err = os.MkdirAll(gitWorkDir, 0o755)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create git work directory: %w", err)
	}

	if err := c.Start(ctx); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to start client: %w", err)
	}
	if err := ibClient.Start(ctx); err != nil {
		c.Stop()
		cancel()
		return nil, fmt.Errorf("failed to start imagebuilder client: %w", err)
	}

	h := &Harness{
		Client:             c.ClientWithResponses,
		ImageBuilderClient: ibClient,
		Context:            ctx,
		ctxCancel:          cancel,
		startTime:          startTime,
		VM:                 nil,
		gitRepos:           make(map[string]string),
		gitWorkDir:         gitWorkDir,
		clientWrapper:      c,
	}

	return h, nil
}

// NewTestHarnessWithoutVM creates a new test harness without VM management.
func NewTestHarnessWithoutVM(ctx context.Context) (*Harness, error) {
	return newTestHarnessBase(ctx)
}

// NewTestHarnessWithVMPool creates a new test harness with VM pool management.
// This centralizes the VM pool logic that was previously duplicated in individual tests.
func NewTestHarnessWithVMPool(ctx context.Context, workerID int) (*Harness, error) {
	harness, err := newTestHarnessBase(ctx)
	if err != nil {
		return nil, err
	}

	// Get VM from the pool (this should already exist from BeforeSuite)
	_, err = harness.GetVMFromPool(workerID)
	if err != nil {
		harness.ctxCancel()
		return nil, fmt.Errorf("failed to get VM from pool: %w", err)
	}

	return harness, nil
}

// NewTestHarnessWithFreshVMFromPool creates a harness with a fresh VM from the pool.
// Fresh VMs use full disk copies instead of overlays and don't use snapshots.
// The VM is managed by the pool but provides completely clean state for each test.
func NewTestHarnessWithFreshVMFromPool(ctx context.Context, workerID int) (*Harness, error) {
	harness, err := newTestHarnessBase(ctx)
	if err != nil {
		return nil, err
	}

	// Get fresh VM from the pool
	testVM, err := SetupFreshVMForWorker(workerID, os.TempDir(), 2233)
	if err != nil {
		harness.ctxCancel()
		return nil, fmt.Errorf("failed to get fresh VM from pool for worker %d: %w", workerID, err)
	}

	// Set the VM in the harness
	harness.VM = testVM

	return harness, nil
}

// NewTestHarnessWithVMOnly creates a harness with a fresh VM that is booted and
// reachable via SSH but does NOT start the flightctl-agent. Use this for suites
// where the agent lifecycle is managed by something other than the test harness
// (e.g. the onboarding wizard).
func NewTestHarnessWithVMOnly(ctx context.Context, workerID int) (*Harness, error) {
	harness, err := newTestHarnessBase(ctx)
	if err != nil {
		return nil, err
	}

	testVM, err := CreateFreshVMWithTPM(workerID, os.TempDir(), 2233, "")
	if err != nil {
		harness.ctxCancel()
		return nil, fmt.Errorf("failed to create VM-only harness for worker %d: %w", workerID, err)
	}

	harness.VM = testVM
	return harness, nil
}

// GetVMFromPool retrieves a VM from the pool for the given worker ID.
// VMs are created on-demand if they don't already exist in the pool.
func (h *Harness) GetVMFromPool(workerID int) (vm.TestVMInterface, error) {
	// Get VM from the global pool (created on-demand if needed)
	testVM, err := SetupVMForWorker(workerID, os.TempDir(), 2233)
	if err != nil {
		return nil, fmt.Errorf("failed to get VM from pool for worker %d: %w", workerID, err)
	}

	// Set the VM in the harness (one-to-one relationship)
	h.VM = testVM

	return testVM, nil
}

// SetupVMFromPool sets up a VM from the pool and reverts it to the pristine snapshot.
// It does not start the agent. The operation is bounded by setupSnapshotRestoreTimeout (10 minutes).
func (h *Harness) SetupVMFromPool(workerID int) error {
	return h.SetupVMFromSnapshot(workerID, "pristine")
}

// SetupVMFromSnapshot sets up a VM from the pool and reverts it to the named
// snapshot. It does not start the agent.
func (h *Harness) SetupVMFromSnapshot(workerID int, snapshot string) error {
	done := make(chan error, 1)
	go func() {
		done <- h.setupVMFromSnapshotNoTimeout(workerID, snapshot)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(setupSnapshotRestoreTimeout):
		return fmt.Errorf("snapshot restore timed out after %v", setupSnapshotRestoreTimeout)
	}
}

// setupVMFromSnapshotNoTimeout performs the actual VM pool setup and snapshot revert (no timeout).
func (h *Harness) setupVMFromSnapshotNoTimeout(workerID int, snapshot string) error {
	// Get VM from pool (created on-demand if needed)
	testVM, err := h.GetVMFromPool(workerID)
	if err != nil {
		return fmt.Errorf("failed to get VM from pool: %w", err)
	}

	// Revert to the requested snapshot unless VM creation/bootstrap already
	// left the guest in that state (the first spec of each suite process).
	// Consume the pristine flag even for named snapshots so it cannot leak
	// into a later pristine setup after a named-snapshot suite.
	wasPristine := testVM.ConsumePristine()
	if snapshot == "pristine" && wasPristine {
		logrus.Infof("VM is already at %s state; skipping redundant revert", snapshot)
	} else if err := testVM.RevertToSnapshot(snapshot); err != nil {
		return fmt.Errorf("failed to revert to %s snapshot: %w", snapshot, err)
	}

	// A VM that was just created/reset by the pool has already completed
	// RunAndWaitForSSH, so the first pristine setup does not need another
	// readiness probe. Reverted snapshots still do.
	alreadyPristine := snapshot == "pristine" && wasPristine
	if !alreadyPristine {
		if err := testVM.WaitForSSHToBeReady(); err != nil {
			return fmt.Errorf("failed to wait for SSH: %w", err)
		}
	}

	// Sync the VM clock, reseed its entropy pool, and clean any stale CSR in
	// one SSH invocation. The snapshot preserves the clock and CSPRNG state
	// from creation time, so both must be refreshed before the agent starts.
	entropy := make([]byte, 512)
	if _, err := cryptorand.Read(entropy); err != nil {
		return fmt.Errorf("failed to generate entropy on host: %w", err)
	}
	var resetErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if _, resetErr = testVM.RunSSH(vmRootScriptArgs(vmSnapshotResetScript(time.Now())), bytes.NewBuffer(entropy)); resetErr == nil {
			break
		}
		logrus.Warnf("Failed to reset VM state (attempt %d/3): %v", attempt, resetErr)
		time.Sleep(time.Duration(attempt) * time.Second)
	}
	if resetErr != nil {
		logrus.Warnf("Failed to sync VM clock, reseed entropy, and clean stale CSR after 3 attempts: %v", resetErr)
	}

	// Print agent files right after snapshot revert - should be empty/version 0
	printAgentFilesForVM(testVM, "After Snapshot Revert")

	return nil
}

// SetupVMFromPoolAndStartAgent sets up a VM from the pool, reverts to pristine snapshot,
// and starts the agent. This is useful for tests that use the VM pool pattern.
func (h *Harness) SetupVMFromPoolAndStartAgent(workerID int) error {
	return h.SetupVMFromSnapshotAndStartAgent(workerID, "pristine")
}

// SetupVMFromSnapshotAndStartAgent sets up a VM from the pool, reverts it to
// the named snapshot, and starts the agent.
func (h *Harness) SetupVMFromSnapshotAndStartAgent(workerID int, snapshot string) error {
	if err := h.SetupVMFromSnapshot(workerID, snapshot); err != nil {
		return err
	}

	return h.StartAgentWithRetry()
}

// SetupVMFromPoolWithCurrentOrgAgent restores a pool VM, installs enrollment
// credentials generated for the currently selected organization, and starts the agent.
func (h *Harness) SetupVMFromPoolWithCurrentOrgAgent(workerID int) error {
	if _, err := h.SetupDeviceSimulatorAgentConfig(0, 0); err != nil {
		return fmt.Errorf("preparing agent config for current organization: %w", err)
	}
	if err := h.SetupVMFromPool(workerID); err != nil {
		return err
	}
	if err := h.InstallPreparedAgentFilesOnVM(); err != nil {
		return err
	}
	return h.StartAgentWithRetry()
}

// StartAgentWithRetry starts flightctl-agent after snapshot restore and retries
// transient systemd start failures caused by VM resume timing.
func (h *Harness) StartAgentWithRetry() error {
	if h == nil {
		return fmt.Errorf("harness is nil")
	}
	if h.VM == nil {
		return fmt.Errorf("harness VM is nil")
	}

	GinkgoWriter.Printf("🔄 Starting flightctl-agent after snapshot revert\n")
	var lastErr error
	for attempt := 1; attempt <= flightctlAgentStartAttempts; attempt++ {
		// daemon-reload, reset-failed, and start are one SSH invocation; no
		// settle sleep is needed.
		_, err := h.VM.RunSSH(vmRootScriptArgs(startAgentScript), nil)
		if err == nil {
			GinkgoWriter.Printf("✅ flightctl-agent started successfully after snapshot revert\n")
			return nil
		}
		lastErr = err
		logrus.Warnf("systemctl start flightctl-agent attempt %d/%d failed: %v", attempt, flightctlAgentStartAttempts, err)
		if attempt == flightctlAgentStartAttempts {
			break
		}
		time.Sleep(flightctlAgentStartRetryDelay)
	}
	return fmt.Errorf("failed to start flightctl-agent after %d attempts: %w", flightctlAgentStartAttempts, lastErr)
}

// SetTestContext sets the context for the current test.
// This allows tests to use their own context for operations while keeping
// the suite context for cleanup operations.
func (h *Harness) SetTestContext(ctx context.Context) {
	if testID, ok := ctx.Value(util.TestIDKey).(string); ok && testID != "" {
		GinkgoWriter.Printf("SetTestContext called with test ID: %s\n", testID)

		if !h.panicCheckRegistered {
			h.panicCheckRegistered = true
			testStart := time.Now()
			DeferCleanup(func() {
				defer func() { h.panicCheckRegistered = false }()
				h.checkLogsForPanicAVC(testStart)
			})
		}
	} else {
		GinkgoWriter.Printf("SetTestContext called with context that has NO test ID\n")
	}
	h.Context = ctx
}

// GetTestContext returns the current test context.
// If no test context has been set, it returns the suite context.
func (h *Harness) GetTestContext() context.Context {
	return h.Context
}

// GetTestIDFromContext retrieves the test ID from the context
// If no test ID is found, it indicates a programming error and will cause the test to fail
func (h *Harness) GetTestIDFromContext() string {
	if testID, ok := h.Context.Value(util.TestIDKey).(string); ok && testID != "" {
		GinkgoWriter.Printf("Harness using test ID: %s\n", testID)
		return testID
	}

	// This should never happen if the test context is set up correctly
	Fail("Test ID not found in context - this indicates the test context was not properly initialized with StartSpecTracerForGinkgo")
	return "" // This line will never be reached, but needed for compilation
}

// StoreDeviceInTestContext stores device data in the test context for use within the same test
func (h *Harness) StoreDeviceInTestContext(deviceId string, device *v1beta1.Device) {
	ctx := context.WithValue(h.Context, util.DeviceIDKey, deviceId)
	ctx = context.WithValue(ctx, util.DeviceKey, device)
	h.Context = ctx
}

// GetDeviceFromTestContext retrieves device data from the test context
func (h *Harness) GetDeviceFromTestContext() (string, *v1beta1.Device, bool) {
	deviceId, hasDeviceId := h.Context.Value(util.DeviceIDKey).(string)
	device, hasDevice := h.Context.Value(util.DeviceKey).(*v1beta1.Device)
	return deviceId, device, hasDeviceId && hasDevice
}

// StoreTestDataInContext stores arbitrary test data in the context using a string key
func (h *Harness) StoreTestDataInContext(key string, value interface{}) {
	// Create a nested context structure to store multiple test data values
	testData, _ := h.Context.Value(util.TestContextKey).(map[string]interface{})
	if testData == nil {
		testData = make(map[string]interface{})
	}
	testData[key] = value
	h.Context = context.WithValue(h.Context, util.TestContextKey, testData)
}

// GetTestDataFromContext retrieves arbitrary test data from the context using a string key
func (h *Harness) GetTestDataFromContext(key string) (interface{}, bool) {
	testData, ok := h.Context.Value(util.TestContextKey).(map[string]interface{})
	if !ok {
		return nil, false
	}
	value, exists := testData[key]
	return value, exists
}

// addTestLabelToResource adds the test ID as a label to the resource metadata
func (h *Harness) addTestLabelToResource(metadata *v1beta1.ObjectMeta) {
	testID := h.GetTestIDFromContext()

	if metadata.Labels == nil {
		metadata.Labels = &map[string]string{}
	}

	(*metadata.Labels)["test-id"] = testID
}

// TODO: Modify addTestLabelsToYAML to include other labels and remove addLabelsToYAML
func (h *Harness) AddLabelsToYAML(yamlContent string, addLabels map[string]string) (string, error) {
	// Parse the YAML document
	var resource map[string]interface{}
	if err := yaml.Unmarshal([]byte(yamlContent), &resource); err != nil {
		return "", fmt.Errorf("failed to parse yaml document: %w", err)
	}

	// Add labels to metadata
	if metadata, ok := resource["metadata"].(map[string]interface{}); ok {
		if labels, ok := metadata["labels"].(map[string]interface{}); ok {
			for key, value := range addLabels {
				labels[key] = value
			}
		} else {
			metadata["labels"] = addLabels
		}
	} else {
		resource["metadata"] = map[string]interface{}{"labels": addLabels}
	}

	// Marshal back to YAML
	modifiedDoc, err := yaml.Marshal(resource)
	if err != nil {
		return "", fmt.Errorf("failed to marshal modified yaml: %w", err)
	}
	return string(modifiedDoc), nil
}

func (h *Harness) addTestLabelToEnrollmentApprovalRequest(approval *v1beta1.EnrollmentRequestApproval) {
	testID := h.GetTestIDFromContext()

	if approval.Labels == nil {
		approval.Labels = &map[string]string{}
	}

	(*approval.Labels)["test-id"] = testID
}

// SetLabelsForResource sets labels on any resource while preserving the test-id label
func (h *Harness) SetLabelsForResource(metadata *v1beta1.ObjectMeta, labels map[string]string) {
	testID := h.GetTestIDFromContext()

	metadata.Labels = &map[string]string{}

	// Always preserve the test-id label
	(*metadata.Labels)["test-id"] = testID

	// Add the provided labels
	for key, value := range labels {
		(*metadata.Labels)[key] = value
	}
	GinkgoWriter.Printf("Set labels for resource %s: %v", metadata.Name, metadata.Labels)
}

// SetLabelsForDeviceMetadata sets selected labels while preserving existing labels, including mapping-owned labels.
func (h *Harness) SetLabelsForDeviceMetadata(metadata *v1beta1.ObjectMeta, labels map[string]string) {
	if metadata.Labels == nil || *metadata.Labels == nil {
		newLabels := make(map[string]string, len(labels)+1)
		metadata.Labels = &newLabels
	}

	(*metadata.Labels)["test-id"] = h.GetTestIDFromContext()
	for key, value := range labels {
		(*metadata.Labels)[key] = value
	}
	GinkgoWriter.Printf("Set labels for resource %s: %v", metadata.Name, metadata.Labels)
}

// SetLabelsForFleetMetadata sets labels on fleet metadata while preserving the test-id label
func (h *Harness) SetLabelsForFleetMetadata(metadata *v1beta1.ObjectMeta, labels map[string]string) {
	h.SetLabelsForResource(metadata, labels)
}

// SetLabelsForRepositoryMetadata sets labels on repository metadata while preserving the test-id label
func (h *Harness) SetLabelsForRepositoryMetadata(metadata *v1beta1.ObjectMeta, labels map[string]string) {
	h.SetLabelsForResource(metadata, labels)
}

// CreateFleetConfigInGitRepo creates a fleet configuration and pushes it to a git repository.
func (h *Harness) CreateFleetConfigInGitRepo(config GitServerConfig, keyPath util.SSHPrivateKeyPath, repoName, fleetName string, fleetSpec v1beta1.FleetSpec) error {
	fleet := v1beta1.Fleet{
		ApiVersion: v1beta1.FleetAPIVersion,
		Kind:       v1beta1.FleetKind,
		Metadata: v1beta1.ObjectMeta{
			Name: &fleetName,
		},
		Spec: fleetSpec,
	}

	fleetYAML, err := yaml.Marshal(fleet)
	if err != nil {
		return fmt.Errorf("failed to marshal fleet to YAML: %w", err)
	}

	filePath := fmt.Sprintf("fleets/%s.yaml", fleetName)
	commitMessage := fmt.Sprintf("Add fleet configuration: %s", fleetName)

	return h.PushContentToGitServerRepo(config, keyPath, repoName, filePath, string(fleetYAML), commitMessage)
}

// CreateDeviceConfigInGitRepo creates a device configuration and pushes it to a git repository.
func (h *Harness) CreateDeviceConfigInGitRepo(config GitServerConfig, keyPath util.SSHPrivateKeyPath, repoName, deviceName string, deviceSpec v1beta1.DeviceSpec) error {
	device := v1beta1.Device{
		ApiVersion: v1beta1.DeviceAPIVersion,
		Kind:       v1beta1.DeviceKind,
		Metadata: v1beta1.ObjectMeta{
			Name: &deviceName,
		},
		Spec: &deviceSpec,
	}

	deviceYAML, err := yaml.Marshal(device)
	if err != nil {
		return fmt.Errorf("failed to marshal device to YAML: %w", err)
	}

	filePath := fmt.Sprintf("devices/%s.yaml", deviceName)
	commitMessage := fmt.Sprintf("Add device configuration: %s", deviceName)

	return h.PushContentToGitServerRepo(config, keyPath, repoName, filePath, string(deviceYAML), commitMessage)
}

// WaitForResourceSyncStatus waits for a ResourceSync to reach a specific status
func (h *Harness) WaitForResourceSyncStatus(name string, expectedStatus v1beta1.ConditionStatus, timeout string) error {
	Eventually(func() error {
		response, err := h.Client.GetResourceSyncWithResponse(h.Context, name)
		if err != nil {
			return fmt.Errorf("failed to get ResourceSync: %w", err)
		}

		if response.JSON200 == nil {
			return fmt.Errorf("ResourceSync not found")
		}

		resourceSync := response.JSON200
		if resourceSync.Status == nil {
			return fmt.Errorf("ResourceSync status is nil")
		}

		if len(resourceSync.Status.Conditions) == 0 {
			return fmt.Errorf("ResourceSync has no conditions")
		}

		// Check if the expected status is present in conditions
		for _, condition := range resourceSync.Status.Conditions {
			if condition.Type == "ResourceSyncStatus" && condition.Status == expectedStatus {
				return nil
			}
		}

		return fmt.Errorf("ResourceSync %s has not reached expected status %s", name, expectedStatus)
	}, timeout, POLLING).Should(BeNil())

	logrus.Infof("ResourceSync %s reached expected status %s", name, expectedStatus)
	return nil
}

// GetGitRepoURL returns the SSH URL for a git repository on the server
func (h *Harness) GetGitRepoURL(repoName string) (string, error) {
	url, exists := h.gitRepos[repoName]
	if !exists {
		return "", fmt.Errorf("git repository %s not found in harness", repoName)
	}
	return url, nil
}

// CleanupGitRepositories removes all git repositories created by the harness.
// Callers pass the same config and keyPath used when creating repos.
func (h *Harness) CleanupGitRepositories(config GitServerConfig, keyPath util.SSHPrivateKeyPath) error {
	for repoName := range h.gitRepos {
		if err := h.DeleteGitRepositoryOnServer(config, keyPath, repoName); err != nil {
			logrus.Errorf("Failed to remove git repository %s: %v", repoName, err)
		} else {
			logrus.Infof("Cleaned up git repository %s", repoName)
		}
	}

	// Clean up the local git working directory
	if err := os.RemoveAll(h.gitWorkDir); err != nil {
		logrus.Errorf("Failed to remove git working directory %s: %v", h.gitWorkDir, err)
		return err
	}

	h.gitRepos = make(map[string]string)
	logrus.Info("Cleaned up all git repositories")
	return nil
}

// CreateGitRepositoryWithContent creates a git repository with initial content.
// Callers pass config and keyPath from infra (e.g. auxiliary).
func (h *Harness) CreateGitRepositoryWithContent(config GitServerConfig, keyPath util.SSHPrivateKeyPath, repoName, filePath, content string, repositorySpec v1beta1.RepositorySpec) error {
	if err := h.CreateGitRepository(config, keyPath, repoName, repositorySpec); err != nil {
		return fmt.Errorf("failed to create git repository: %w", err)
	}

	if filePath != "" && content != "" {
		if err := h.PushContentToGitServerRepo(config, keyPath, repoName, filePath, content, "Initial commit"); err != nil {
			if cleanupErr := h.DeleteGitRepositoryOnServer(config, keyPath, repoName); cleanupErr != nil {
				logrus.Errorf("failed to delete git repository %s: %v", repoName, cleanupErr)
			}
			return fmt.Errorf("failed to push initial content: %w", err)
		}
	}

	return nil
}

func (h *Harness) CreateResource(resourceType string) (string, string, []byte, error) {
	uniqueResourceYAML, err := util.CreateUniqueYAMLFile(resourceType+".yaml", h.GetTestIDFromContext())
	if err != nil {
		return "", "", nil, err
	}
	defer util.CleanupTempYAMLFile(uniqueResourceYAML)

	// ManageResource applies the resource to the cluster with test labels
	applyOutput, err := h.ManageResource("apply", uniqueResourceYAML)
	if err != nil {
		return applyOutput, "", nil, err
	}
	if strings.Contains(applyOutput, "201 Created") || strings.Contains(applyOutput, "200 OK") {
		var resource interface{}
		var resourceName *string

		switch resourceType {
		case "device":
			device := h.GetDeviceByYaml(uniqueResourceYAML)
			updatedDevice, err := h.GetDevice(*device.Metadata.Name)
			Expect(err).ToNot(HaveOccurred())
			resource = updatedDevice
			resourceName = updatedDevice.Metadata.Name
		case "fleet":
			fleet := h.GetFleetByYaml(uniqueResourceYAML)
			updatedFleet, err := h.GetFleet(*fleet.Metadata.Name)
			Expect(err).ToNot(HaveOccurred())
			resource = updatedFleet
			resourceName = updatedFleet.Metadata.Name
		case "repository":
			repo := h.GetRepositoryByYaml(uniqueResourceYAML)
			updatedRepo, err := h.GetRepository(*repo.Metadata.Name)
			Expect(err).ToNot(HaveOccurred())
			resource = updatedRepo
			resourceName = updatedRepo.Metadata.Name
		default:
			return applyOutput, "", nil, fmt.Errorf("unsupported resource type: %s", resourceType)
		}

		// Remove resourceVersion before marshaling to avoid conflicts
		switch resource := resource.(type) {
		case *v1beta1.Device:
			resource.Metadata.ResourceVersion = nil
		case *v1beta1.Fleet:
			resource.Metadata.ResourceVersion = nil
		case *v1beta1.Repository:
			resource.Metadata.ResourceVersion = nil
		}

		resourceData, err := yaml.Marshal(resource)
		if err != nil {
			return applyOutput, "", nil, err
		}
		return applyOutput, *resourceName, resourceData, nil
	} else {
		GinkgoWriter.Printf("Apply output: %s\n", applyOutput)
		return applyOutput, "", nil, fmt.Errorf("Failed to create a %s", resourceType)
	}
}

// ExecuteResourceOperations tests all CRUD operations for the given resource types
// shouldSucceed determines whether the operations are expected to succeed or fail
func ExecuteResourceOperations(ctx context.Context, harness *Harness, resourceTypes []string, shouldSucceed bool, testLabels *map[string]string, namespace string, operations []string) error {
	for _, resourceType := range resourceTypes {
		By(fmt.Sprintf("Testing %s operations - should %s", resourceType, map[bool]string{true: "succeed", false: "fail"}[shouldSucceed]))

		// Check if OperationAll is in the operations list
		operationsToExecute := operations
		for _, op := range operations {
			if op == OperationAll {
				operationsToExecute = []string{OperationCreate, OperationUpdate, OperationGet, OperationList, OperationDelete}
				break
			}
		}

		// Execute operations in the order they appear in operationsToExecute
		var resourceName string
		var resourceData []byte
		var err error

		for _, operation := range operationsToExecute {
			if err = executeResourceOperation(harness, operation, resourceType, &resourceName, &resourceData, shouldSucceed, testLabels); err != nil {
				return err
			}
		}
	}
	return nil
}

// TestResourceOperations tests multiple resource groups with different success expectations.
// It iterates through testConfigs and calls ExecuteResourceOperations for each group.
func TestResourceOperations(ctx context.Context, harness *Harness, operations []string, testConfigs []ResourceTestConfig, testLabels *map[string]string, namespace string) error {
	GinkgoWriter.Println("Testing resource operations in namespace:", namespace)
	for _, config := range testConfigs {
		err := ExecuteResourceOperations(ctx, harness, config.Resources, config.ShouldSucceed, testLabels, namespace, operations)
		if err != nil {
			return err
		}
	}
	return nil
}

// executeResourceOperation handles a single operation for a resource type
func executeResourceOperation(harness *Harness, operation, resourceType string, resourceName *string, resourceData *[]byte, shouldSucceed bool, testLabels *map[string]string) error {
	var output string
	var err error
	var operationName string

	switch operation {
	case OperationCreate:
		operationName = "creating"
		GinkgoWriter.Printf("Testing creating a %s", resourceType)
		output, *resourceName, *resourceData, err = harness.CreateResource(resourceType)
	case OperationUpdate:
		operationName = "updating"
		GinkgoWriter.Printf("Testing updating a %s", resourceType)
		updatedResourceData, updateErr := harness.AddLabelsToYAML(string(*resourceData), *testLabels)
		if updateErr != nil {
			return fmt.Errorf("failed to add labels to YAML: %w", updateErr)
		}
		output, err = harness.CLIWithStdin(updatedResourceData, "apply", "-f", "-")
	case OperationGet:
		operationName = "getting specific"
		GinkgoWriter.Printf("Testing getting a specific %s", resourceType)
		output, err = harness.GetResourcesByName(resourceType, *resourceName)
	case OperationList:
		operationName = "listing"
		GinkgoWriter.Printf("Testing listing %s", resourceType)
		output, err = harness.GetResourcesByName(resourceType)
	case OperationDelete:
		operationName = "deleting"
		GinkgoWriter.Printf("Testing deleting a %s", resourceType)
		output, err = harness.CLI("delete", resourceType, *resourceName)
	default:
		return fmt.Errorf("unknown operation: %s", operation)
	}

	return validateResourceOperationResult(operationName, resourceType, output, err, shouldSucceed)
}

// validateResourceOperationResult validates the result of an operation based on shouldSucceed flag
func validateResourceOperationResult(operationName, resourceType, output string, err error, shouldSucceed bool) error {
	if shouldSucceed {
		if err != nil {
			return fmt.Errorf("%s %s should succeed but failed: %w", operationName, resourceType, err)
		}
	} else {
		if err == nil {
			return fmt.Errorf("%s %s should fail but succeeded", operationName, resourceType)
		}
		if !strings.Contains(output, strconv.Itoa(util.HTTP_403_ERROR)) {
			return fmt.Errorf("%s %s should fail with error code %s, got: %s", operationName, resourceType, strconv.Itoa(util.HTTP_403_ERROR), output)
		}
	}
	return nil
}

// ExecuteReadOnlyResourceOperations tests read-only operations for the given resource types
// shouldSucceed determines whether the operations are expected to succeed or fail
func ExecuteReadOnlyResourceOperations(harness *Harness, resourceTypes []string, shouldSucceed bool) error {
	for _, resourceType := range resourceTypes {
		By(fmt.Sprintf("Testing %s operations - should %s", resourceType, map[bool]string{true: "succeed", false: "fail"}[shouldSucceed]))
		By(fmt.Sprintf("Testing listing %s", resourceType))
		_, err := harness.GetResourcesByName(resourceType)
		if shouldSucceed {
			if err != nil {
				return fmt.Errorf("admin should be able to list %s but failed: %w", resourceType, err)
			}
		} else {
			if err == nil {
				return fmt.Errorf("listing %s should fail but succeeded", resourceType)
			}
		}
	}
	return nil
}

// GetVersionsFromCLI returns client, server, and agent versions from the flightctl CLI version command
func (h *Harness) GetVersionsFromCLI() (clientVersion, serverVersion, agentVersion string, err error) {
	versionOutput, err := h.CLI("version")
	if err != nil {
		return "", "", "", fmt.Errorf("failed to get version from CLI: %w", err)
	}

	// Get client version
	clientVersionPrefix := "Client Version:"
	if !strings.Contains(versionOutput, clientVersionPrefix) {
		return "", "", "", fmt.Errorf("client version not found in CLI output: %s", versionOutput)
	}

	clientVersion = h.getVersionByPrefix(versionOutput, clientVersionPrefix)
	if clientVersion == "" {
		return "", "", "", fmt.Errorf("failed to parse client version from CLI output")
	}

	// Get server version
	serverVersionPrefix := "Server Version:"
	if !strings.Contains(versionOutput, serverVersionPrefix) {
		return "", "", "", fmt.Errorf("server version not found in CLI output: %s", versionOutput)
	}

	serverVersion = h.getVersionByPrefix(versionOutput, serverVersionPrefix)
	if serverVersion == "" {
		return "", "", "", fmt.Errorf("failed to parse server version from CLI output")
	}

	// Agent version requires a VM; skip if not initialized so client/server callers don't fail.
	if h.VM == nil {
		logrus.Debug("VM not initialized; skipping agent version lookup")
		return clientVersion, serverVersion, "", nil
	}

	// Get agent version from flightctl-agent version command
	agentVersion, err = h.GetAgentVersion()
	if err != nil {
		return "", "", "", fmt.Errorf("failed to get agent version: %w", err)
	}

	return clientVersion, serverVersion, agentVersion, nil
}

// GetAgentVersion returns the agent version from the flightctl-agent version command
func (h *Harness) GetAgentVersion() (string, error) {
	if h.VM == nil {
		return "", fmt.Errorf("VM is not initialized")
	}

	// Run flightctl-agent version command on the VM
	stdout, err := h.VM.RunSSH([]string{"flightctl-agent", "version"}, nil)
	if err != nil {
		return "", fmt.Errorf("failed to run flightctl-agent version: %w", err)
	}

	output := stdout.String()
	versionPrefix := "Agent Version:"
	if !strings.Contains(output, versionPrefix) {
		return "", fmt.Errorf("agent version not found in output: %s", output)
	}

	// Extract version using the existing helper function
	agentVersion := h.getVersionByPrefix(output, versionPrefix)
	if agentVersion == "" {
		return "", fmt.Errorf("failed to parse agent version from output")
	}

	return agentVersion, nil
}

// GetAgentVersionFromLogs returns the agent version from the flightctl-agent service logs
func (h *Harness) GetAgentVersionFromLogs() (string, error) {
	// Get agent logs
	agentLogs, err := h.GetFlightctlAgentLogs()
	if err != nil {
		return "", fmt.Errorf("failed to get agent logs: %w", err)
	}

	// Look for version information in the logs
	// Example log line: "System information: version=v0.9.3, go-version=go1.23.9..."
	versionStart := strings.Index(agentLogs, "version=")
	if versionStart == -1 {
		return "", fmt.Errorf("version information not found in agent logs")
	}

	// Extract version from "version=v0.9.3"
	versionStart += 8 // Skip "version="
	versionEnd := strings.Index(agentLogs[versionStart:], ",")
	if versionEnd == -1 {
		versionEnd = strings.Index(agentLogs[versionStart:], " ")
		if versionEnd == -1 {
			versionEnd = len(agentLogs) - versionStart
		}
	}

	agentVersion := strings.TrimSpace(agentLogs[versionStart : versionStart+versionEnd])
	if agentVersion == "" {
		return "", fmt.Errorf("failed to extract agent version from logs")
	}

	return agentVersion, nil
}

// getVersionByPrefix searches the output for a line starting with the given prefix
// and returns the trimmed value following the prefix. Returns an empty string if not found.
func (h *Harness) getVersionByPrefix(output, prefix string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

// GetYAML returns the YAML output of a given resource name via Harness.CLI.
// No test framework calls inside; returns (string, error).
func (h *Harness) GetYAML(name string) (string, error) {
	out, err := h.CLI("get", name, "-o", "yaml")
	if err != nil {
		return out, fmt.Errorf("get -o yaml failed for %s: %v\n%s", name, err, out)
	}
	return out, nil
}

// ApplyTempIfSuggested looks for "Your changes have been saved to:" in CLI output.
// If found, it automatically applies the saved file to complete the edit flow.
func (h *Harness) ApplyTempIfSuggested(out string, cliErr error) error {
	if cliErr == nil {
		return nil
	}
	lower := strings.ToLower(out)
	if !strings.Contains(lower, "saved to:") {
		return fmt.Errorf("edit failed without saved-temp-file hint: %v\n%s", cliErr, out)
	}
	re := regexp.MustCompile(`(?i)saved to:\s+(.+?)(?:\s*$|\n)`)
	match := re.FindStringSubmatch(out)
	if len(match) < 2 {
		return fmt.Errorf("could not extract temp file path from output:\n%s", out)
	}
	tmpPath := match[1]

	applyOut, applyErr := h.CLI("apply", "-f", tmpPath)
	if applyErr != nil {
		return fmt.Errorf("failed to apply saved temp file %s:\n%s", tmpPath, applyOut)
	}
	return nil
}

var (
	editorOnce     sync.Once
	editorPath     string
	editorBuildErr error
)

func buildHeadlessEditor() (string, error) {
	editorOnce.Do(func() {
		src := `
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"sigs.k8s.io/yaml"
)

func firstNonSpace(b []byte) byte {
	for _, c := range b {
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			return c
		}
	}
	return 0
}

func ensureMap(m map[string]any, key string) map[string]any {
	if v, ok := m[key]; ok {
		if mm, ok := v.(map[string]any); ok {
			return mm
		}
	}
	n := map[string]any{}
	m[key] = n
	return n
}

func editJSON(buf []byte, marker string) ([]byte, error) {
	var root map[string]any
	if err := json.Unmarshal(buf, &root); err != nil {
		return nil, err
	}
	md := ensureMap(root, "metadata")
	labels := ensureMap(md, "labels")
	labels["autotest-edit"] = marker
	return json.MarshalIndent(root, "", "  ")
}

func editYAML(buf []byte, marker string) ([]byte, error) {
	j, err := yaml.YAMLToJSON(buf)
	if err != nil {
		return nil, err
	}
	edited, err := editJSON(j, marker)
	if err != nil {
		return nil, err
	}
	y, err := yaml.JSONToYAML(edited)
	if err != nil {
		return nil, err
	}
	// YAML must not use tabs for indentation
	y = bytes.ReplaceAll(y, []byte("\t"), []byte("  "))
	return y, nil
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: editor <file> <marker>")
		os.Exit(2)
	}
	path := os.Args[1]
	marker := os.Args[2]

	buf, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read:", err)
		os.Exit(1)
	}
	var out []byte
	switch firstNonSpace(buf) {
	case '{':
		out, err = editJSON(buf, marker)
	case 0:
		err = errors.New("empty file")
	default:
		out, err = editYAML(buf, marker)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "edit:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(path, out, 0600); err != nil {
		fmt.Fprintln(os.Stderr, "write:", err)
		os.Exit(1)
	}
}
`
		td, err := os.MkdirTemp("", "flightctl-editor-src-*")
		if err != nil {
			editorBuildErr = fmt.Errorf("mkdtemp: %w", err)
			return
		}
		srcPath := filepath.Join(td, "main.go")
		if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
			editorBuildErr = fmt.Errorf("write src: %w", err)
			return
		}
		bin := filepath.Join(td, "flightctl-test-editor")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", bin, srcPath)
		cmd.Env = os.Environ()
		if out, err := cmd.CombinedOutput(); err != nil {
			editorBuildErr = fmt.Errorf("build editor failed: %v\n%s", err, string(out))
			return
		}
		editorPath = bin
	})
	return editorPath, editorBuildErr
}

func (h *Harness) HeadlessEditorWrapper(marker string) (string, error) {
	bin, err := buildHeadlessEditor()
	if err != nil {
		return "", err
	}

	dir, err := os.MkdirTemp("", "flightctl-editor-*")
	if err != nil {
		return "", fmt.Errorf("mkdtemp: %w", err)
	}

	wrapper := fmt.Sprintf(`#!/usr/bin/env sh
set -eu
exec %s "$1" %s
`, shellQuote(bin), shellQuote(marker))

	path := filepath.Join(dir, "fake_editor.sh")

	// Write with 0600 (passes gosec G306), then chmod to 0700.
	if err := os.WriteFile(path, []byte(wrapper), 0o600); err != nil {
		return "", fmt.Errorf("write wrapper: %w", err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return "", fmt.Errorf("chmod wrapper: %w", err)
	}
	return path, nil
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// EditWithRetry runs: flightctl edit -o <format> --editor <editor> <resource>
// Retries briefly if the server responds with a Conflict (resourceVersion race).
func (h *Harness) EditWithRetry(format, editor, resource string) (string, error) {
	const tries = 5
	for i := 1; i <= tries; i++ {
		out, err := h.CLI("edit", "-o", format, "--editor", editor, resource)
		// Let ApplyTempIfSuggested handle the saved-temp-file flow
		if err2 := h.ApplyTempIfSuggested(out, err); err2 == nil {
			return out, nil
		} else {
			// Detect 409 conflict and retry
			if strings.Contains(out, `"reason":"Conflict"`) || (err != nil && strings.Contains(err.Error(), "Conflict")) {
				time.Sleep(300 * time.Millisecond)
				continue
			}
			return out, err2
		}
	}
	// last attempt
	out, err := h.CLI("edit", "-o", format, "--editor", editor, resource)
	return out, h.ApplyTempIfSuggested(out, err)
}

// vmDebugEnabled reports whether verbose per-revert VM state dumps are
// requested. They cost several SSH round-trips per spec and are only useful
// when debugging snapshot/agent state.
func vmDebugEnabled() bool {
	return os.Getenv("E2E_DEBUG_VM_STATE") == "1"
}

// printAgentFilesForVM prints all agent files for debugging
// This is a shared helper function used by harness and vm_pool.go
func printAgentFilesForVM(vm vm.TestVMInterface, context string) {
	if !vmDebugEnabled() {
		return
	}
	fmt.Printf("🔍 [%s] Printing agent files:\n", context)

	// Define agent file paths
	agentFiles := map[string]string{
		"current.json": "/var/lib/flightctl/current.json",
		"desired.json": "/var/lib/flightctl/desired.json",
		"agent cert":   "/var/lib/flightctl/certs/agent.crt",
	}

	for fileType, filePath := range agentFiles {
		fmt.Printf("📄 [%s] %s:\n", context, fileType)

		// Regular file handling
		stdout, err := vm.RunSSH([]string{"sudo", "cat", filePath}, nil)
		if err != nil {
			// Missing agent state files are expected before the agent is started.
			if strings.Contains(err.Error(), "No such file or directory") {
				fmt.Printf("✅ [%s] %s is absent (expected before agent start)\n", context, fileType)
			} else {
				fmt.Printf("❌ [%s] Failed to read %s: %v\n", context, fileType, err)
			}
		} else {
			content := stdout.String()
			if content == "" {
				fmt.Printf("📄 [%s] %s: (empty or does not exist)\n", context, fileType)
			} else {
				fmt.Printf("%s\n", content)
			}
		}
		fmt.Printf("---\n")
	}
}
