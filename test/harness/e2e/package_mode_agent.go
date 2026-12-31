//go:build linux

package e2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/flightctl/flightctl/api/core/v1beta1"
	agentcfg "github.com/flightctl/flightctl/internal/agent/config"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/test/harness/containers"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/sirupsen/logrus"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"sigs.k8s.io/yaml"
)

const (
	PackageModeAgentContainerName = "flightctl-package-mode-agent"
	PackageModeFlightctlUser      = "flightctl"
	PackageModeRejectMessage      = "package-mode device cannot satisfy spec with os.image"
	packageModeAgentImageEnv      = "E2E_PACKAGE_MODE_IMAGE"
	packageModeImageStatusEnv     = "E2E_PACKAGE_MODE_IMAGE_STATUS"
	packageModeRegistriesConfPath = "/etc/containers/registries.conf.d/flightctl-e2e.conf"
	packageModeRegistryCAPath     = "/etc/pki/ca-trust/source/anchors/flightctl-e2e-registry.crt"

	nestedPodmanStorageConf = `[storage]
driver = "overlay"

[storage.options.overlay]
mount_program = "/usr/bin/fuse-overlayfs"
`
)

var (
	packageModeRegistryHostPattern = regexp.MustCompile(`^[A-Za-z0-9.-]+$`)

	// The image comes from the registry or the bundle on the same host.
	packageModeImageTimeout      = 10 * time.Minute
	packageModeImagePollInterval = 250 * time.Millisecond
)

// GetPackageModeAgentImage returns the package-mode OCI image reference used by the e2e helper container.
func GetPackageModeAgentImage() string {
	if imageRef := strings.TrimSpace(os.Getenv(packageModeAgentImageEnv)); imageRef != "" {
		return imageRef
	}
	return testutil.NewDeviceImageReference(testutil.DeviceTags.Package).String()
}

// waitForPackageModeImage waits until run_e2e_tests.sh, which loads the image
// while the first suites run, has written the exit status of that. Without a
// status file the image is expected to be there already.
func waitForPackageModeImage(ctx context.Context) error {
	path := strings.TrimSpace(os.Getenv(packageModeImageStatusEnv))
	if path == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, packageModeImageTimeout)
	defer cancel()
	for {
		status, err := os.ReadFile(path)
		if err == nil {
			if code := strings.TrimSpace(string(status)); code != "0" {
				return fmt.Errorf("preloading the package-mode image failed with status %s; see the output of run_e2e_tests.sh", code)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read package-mode image status: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("package-mode image was not preloaded: %w", ctx.Err())
		case <-time.After(packageModeImagePollInterval):
		}
	}
}

// PackageModeAgent represents the package-mode helper container used by the e2e suite.
type PackageModeAgent struct {
	Container testcontainers.Container
}

// StartPackageModeAgent boots the helper container and prepares it to enroll as a package-mode device.
func StartPackageModeAgent(ctx context.Context, agentConfigDir, registryHost, registryPort string) (*PackageModeAgent, error) {
	if err := waitForPackageModeImage(ctx); err != nil {
		return nil, err
	}
	containers.ConfigureDockerHost()
	network := containers.GetDockerNetwork()

	agentConfigPath := GetAgentConfigPath(agentConfigDir)
	agentCertsDir := GetAgentCertsDir(agentConfigDir)

	if _, err := os.Stat(agentConfigPath); err != nil {
		return nil, fmt.Errorf("agent config not found at %s: %w", agentConfigPath, err)
	}
	if _, err := os.Stat(agentCertsDir); err != nil {
		return nil, fmt.Errorf("agent certs dir not found at %s: %w", agentCertsDir, err)
	}
	var enrollmentHostMapping string
	if containers.IsPodman() {
		enrollmentServer, err := enrollmentServerFromConfig(agentConfigPath)
		if err != nil {
			return nil, fmt.Errorf("read package-mode enrollment server: %w", err)
		}
		resolvedHostMapping, err := enrollmentHostMappingFromServer(ctx, enrollmentServer, net.DefaultResolver.LookupIP)
		if err != nil {
			return nil, fmt.Errorf("resolve package-mode enrollment host: %w", err)
		}
		enrollmentHostMapping = resolvedHostMapping
		if !isK8sEnvironment() {
			hostAddrs, err := net.InterfaceAddrs()
			if err != nil {
				return nil, fmt.Errorf("list host addresses: %w", err)
			}
			enrollmentHostMapping = hostGatewayMapping(resolvedHostMapping, hostAddrs)
		}
	}

	files := []testcontainers.ContainerFile{
		{
			ContainerFilePath: "/etc/containers/storage.conf",
			FileMode:          0644,
			Reader:            strings.NewReader(nestedPodmanStorageConf),
		},
		{HostFilePath: agentConfigPath, ContainerFilePath: "/etc/flightctl/config.yaml", FileMode: 0644},
	}
	caPath := filepath.Join(testutil.GetTopLevelDir(), "bin", "e2e-certs", "pki", "CA", "ca.crt")
	caInfo, err := os.Stat(caPath)
	if err != nil {
		return nil, fmt.Errorf("e2e registry CA not found at %s: %w", caPath, err)
	}
	if !caInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("e2e registry CA at %s is not a regular file", caPath)
	}
	files = append(files, testcontainers.ContainerFile{
		HostFilePath:      caPath,
		ContainerFilePath: packageModeRegistryCAPath,
		FileMode:          0644,
	})

	containerName := fmt.Sprintf("%s-%d-%d", PackageModeAgentContainerName, os.Getpid(), time.Now().UnixNano())
	req := testcontainers.ContainerRequest{
		Image:        GetPackageModeAgentImage(),
		Name:         containerName,
		ExposedPorts: []string{"22/tcp"},
		Cmd:          []string{"/sbin/init"},
		Files:        files,
		HostConfigModifier: func(hc *container.HostConfig) {
			hc.Privileged = true
			hc.Tmpfs = map[string]string{
				"/run":      "rw",
				"/run/lock": "rw",
			}
			hc.UsernsMode = "host"
			hc.CgroupnsMode = "host"
			hc.SecurityOpt = append(hc.SecurityOpt,
				"seccomp=unconfined",
				"label=disable",
			)
			hc.Binds = append(hc.Binds,
				"/dev/fuse:/dev/fuse",
				"/sys/fs/cgroup:/sys/fs/cgroup:rw",
				fmt.Sprintf("%s:/etc/flightctl/certs:ro", agentCertsDir),
			)
			if containers.IsPodman() {
				hc.ExtraHosts = append(hc.ExtraHosts, "host.containers.internal:host-gateway")
				if enrollmentHostMapping != "" {
					hc.ExtraHosts = append(hc.ExtraHosts, enrollmentHostMapping)
				}
			}
		},
	}

	if network != "" && network != "host" {
		req.Networks = []string{network}
	}
	req.WaitingFor = wait.ForListeningPort("22/tcp").WithStartupTimeout(120 * time.Second)

	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ProviderType:     containers.GetProviderType(),
		ContainerRequest: req,
		Started:          true,
		Reuse:            false,
	})
	if err != nil {
		terminatePackageModeAgentContainer(ctx, c, "GenericContainer startup failure")
		return nil, fmt.Errorf("start package-mode agent container: %w", err)
	}

	agent := &PackageModeAgent{
		Container: c,
	}

	if err := agent.setupContainerEnvironment(ctx, registryHost, registryPort); err != nil {
		terminatePackageModeAgentContainer(ctx, c, "package-mode environment setup failure")
		return nil, fmt.Errorf("setup package-mode container environment: %w", err)
	}

	if err := agent.waitForAgentService(ctx, 2*time.Minute); err != nil {
		terminatePackageModeAgentContainer(ctx, c, "agent service readiness failure")
		return nil, fmt.Errorf("wait for agent service: %w", err)
	}

	logrus.Info("Package-mode agent container started")
	return agent, nil
}

// enrollmentServerFromConfig reads the enrollment service URL from a strictly validated agent config.
func enrollmentServerFromConfig(configPath string) (string, error) {
	contents, err := os.ReadFile(configPath)
	if err != nil {
		return "", fmt.Errorf("read agent config: %w", err)
	}

	var config agentcfg.Config
	if err := yaml.UnmarshalStrict(contents, &config); err != nil {
		return "", fmt.Errorf("parse agent config: %w", err)
	}

	server := strings.TrimSpace(config.EnrollmentService.Service.Server)
	if server == "" {
		return "", fmt.Errorf("agent config does not define enrollment-service.service.server")
	}
	return server, nil
}

// enrollmentHostMappingFromServer resolves an enrollment server hostname into a container host mapping.
func enrollmentHostMappingFromServer(ctx context.Context, server string, lookupIP func(context.Context, string, string) ([]net.IP, error)) (string, error) {
	parsed, err := url.Parse(server)
	if err != nil {
		return "", fmt.Errorf("parse enrollment server URL: %w", err)
	}
	hostname := parsed.Hostname()
	if hostname == "" {
		return "", fmt.Errorf("enrollment server URL does not define a hostname")
	}

	ips, err := lookupIP(ctx, "ip4", hostname)
	if err != nil {
		return "", fmt.Errorf("resolve enrollment hostname %q: %w", hostname, err)
	}
	for _, ip := range ips {
		if ipv4 := ip.To4(); ipv4 != nil {
			return hostname + ":" + ipv4.String(), nil
		}
	}
	return "", fmt.Errorf("enrollment hostname %q has no IPv4 address", hostname)
}

// hostGatewayMapping maps the enrollment hostname to the Podman host gateway
// when mapping points to one of hostAddrs, and returns "" otherwise. In a
// rootless bridge network, the addresses of the host lead back to the network
// namespace of the containers, so services on the host need the gateway.
func hostGatewayMapping(mapping string, hostAddrs []net.Addr) string {
	hostname, address, _ := strings.Cut(mapping, ":")
	ip := net.ParseIP(address)
	for _, addr := range hostAddrs {
		if ipNet, ok := addr.(*net.IPNet); ok && ip != nil && ipNet.IP.Equal(ip) {
			return hostname + ":host-gateway"
		}
	}
	return ""
}

// setupContainerEnvironment prepares the package-mode helper container to run the agent and nested podman workloads.
func (a *PackageModeAgent) setupContainerEnvironment(ctx context.Context, registryHost, registryPort string) error {
	if err := a.execOK(ctx, "mount --make-rshared /"); err != nil {
		return fmt.Errorf("make root mount shared: %w", err)
	}
	if err := a.setupFlightctlUser(ctx); err != nil {
		return fmt.Errorf("setup flightctl user: %w", err)
	}
	if err := a.setupRegistryAccess(ctx, registryHost, registryPort); err != nil {
		return fmt.Errorf("setup registry access: %w", err)
	}
	if err := a.disableFirewalld(ctx); err != nil {
		return fmt.Errorf("disable firewalld: %w", err)
	}
	return nil
}

// disableFirewalld stops firewalld when the image includes it so nested test networking stays predictable.
func (a *PackageModeAgent) disableFirewalld(ctx context.Context) error {
	exitCode, _, err := a.execArgs(ctx, []string{"systemctl", "cat", "firewalld.service"})
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return nil
	}
	return a.execOK(ctx, "systemctl disable --now firewalld.service")
}

// setupFlightctlUser creates the rootless workload user and runtime directories required by package-mode app tests.
func (a *PackageModeAgent) setupFlightctlUser(ctx context.Context) error {
	packageModeUser := PackageModeFlightctlUser
	commands := []string{
		fmt.Sprintf("id -u %s >/dev/null 2>&1 || useradd --create-home --user-group %s", packageModeUser, packageModeUser),
		fmt.Sprintf("loginctl enable-linger %s >/dev/null 2>&1 || (mkdir -p /var/lib/systemd/linger && touch /var/lib/systemd/linger/%s)", packageModeUser, packageModeUser),
		fmt.Sprintf("grep -q '^%s:' /etc/subuid || echo '%s:100000:65536' >> /etc/subuid", packageModeUser, packageModeUser),
		fmt.Sprintf("grep -q '^%s:' /etc/subgid || echo '%s:100000:65536' >> /etc/subgid", packageModeUser, packageModeUser),
		fmt.Sprintf("uid=$(id -u %s) && mkdir -p /run/user/$uid && chown %s:%s /run/user/$uid && chmod 700 /run/user/$uid", packageModeUser, packageModeUser, packageModeUser),
		fmt.Sprintf("mkdir -p /home/%s/.config/containers/systemd", packageModeUser),
		fmt.Sprintf("mkdir -p /home/%s/.config/systemd/user", packageModeUser),
		fmt.Sprintf("mkdir -p /home/%s/.local", packageModeUser),
		fmt.Sprintf("chown -R %s:%s /home/%s", packageModeUser, packageModeUser, packageModeUser),
	}
	for _, cmd := range commands {
		if err := a.execOK(ctx, cmd); err != nil {
			return err
		}
	}
	return nil
}

// setupRegistryAccess configures the nested container runtime to trust and pull from the e2e registry.
func (a *PackageModeAgent) setupRegistryAccess(ctx context.Context, registryHost, registryPort string) error {
	if registryHost == "" || registryPort == "" {
		return fmt.Errorf("registry host and port are required for package-mode agent setup")
	}
	if !packageModeRegistryHostPattern.MatchString(registryHost) {
		return fmt.Errorf("invalid registry host %q", registryHost)
	}
	portValue, err := strconv.Atoi(registryPort)
	if err != nil || portValue < 1 || portValue > 65535 {
		return fmt.Errorf("invalid registry port %q", registryPort)
	}

	registryURL := registryHost + ":" + registryPort
	conf := fmt.Sprintf(`[[registry]]
location = "%s"
insecure = false
`, registryURL)
	registryCertDir := fmt.Sprintf("/etc/containers/certs.d/%s", registryURL)
	registryCertPath := registryCertDir + "/ca.crt"
	if err := a.execOK(ctx, "mkdir -p /etc/containers/registries.conf.d"); err != nil {
		return err
	}
	writeConf := fmt.Sprintf(
		"printf '%%s' %s > %s",
		shellQuote(conf),
		shellQuote(packageModeRegistriesConfPath),
	)
	if err := a.execOK(ctx, writeConf); err != nil {
		return err
	}
	if err := a.execOK(ctx, fmt.Sprintf("test ! -f %s || update-ca-trust", packageModeRegistryCAPath)); err != nil {
		return err
	}
	installCert := fmt.Sprintf(
		"test ! -f %s || (mkdir -p %s && cp %s %s)",
		shellQuote(packageModeRegistryCAPath),
		shellQuote(registryCertDir),
		shellQuote(packageModeRegistryCAPath),
		shellQuote(registryCertPath),
	)
	if err := a.execOK(ctx, installCert); err != nil {
		return err
	}
	logrus.Infof("Configured package-mode agent registry access for %s", registryURL)
	return nil
}

// execOK runs a shell command in the helper container and returns a detailed error if it fails.
func (a *PackageModeAgent) execOK(ctx context.Context, cmd string) error {
	exitCode, out, err := a.execArgs(ctx, []string{"sh", "-c", cmd})
	if err != nil {
		return fmt.Errorf("exec %q: %w", cmd, err)
	}
	if exitCode != 0 {
		return fmt.Errorf("exec %q: exit code %d: %s", cmd, exitCode, out)
	}
	return nil
}

// waitForAgentService polls systemd in the helper container until flightctl-agent is active.
func (a *PackageModeAgent) waitForAgentService(ctx context.Context, timeout time.Duration) error {
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		exitCode, _, err := a.execArgs(timeoutCtx, []string{"systemctl", "is-active", "flightctl-agent"})
		if err == nil && exitCode == 0 {
			return nil
		}
		select {
		case <-timeoutCtx.Done():
			return fmt.Errorf("timeout waiting for flightctl-agent service: %w", timeoutCtx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

// ReadFile returns the content of a file from inside the helper container.
func (a *PackageModeAgent) ReadFile(ctx context.Context, path string) (string, error) {
	exitCode, out, err := a.execArgs(ctx, []string{"cat", path})
	if err != nil {
		return "", fmt.Errorf("read file %q: %w", path, err)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("read file %q: exit code %d: %s", path, exitCode, out)
	}
	return out, nil
}

// GetEnrollmentID polls the helper container agent logs until it emits an enrollment ID or times out.
func (a *PackageModeAgent) GetEnrollmentID(ctx context.Context, timeout time.Duration) (string, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		logs, err := a.GetAgentLogs(timeoutCtx)
		if err == nil {
			enrollmentID := testutil.GetEnrollmentIdFromText(logs)
			if enrollmentID != "" {
				return enrollmentID, nil
			}
		}
		select {
		case <-timeoutCtx.Done():
			return "", fmt.Errorf("timeout waiting for enrollment ID in agent logs: %w", timeoutCtx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

// EnrollPackageModeAgent approves the helper container's enrollment request and
// waits for the resulting device to report online, returning its device ID.
//
// The caller's labels are merged on top of the harness-owned test resource
// labels, so a device enrolled this way is collected by the harness cleanup
// along with the rest of the test's resources.
//
// The identifier is returned as soon as it is known, including alongside an
// error. Approval creates the device before it comes online, so a caller that
// discarded the id on failure would leave that device behind; returning it
// lets the caller register its cleanup even when the wait times out.
func EnrollPackageModeAgent(ctx context.Context, harness *Harness, agent *PackageModeAgent, labels map[string]string, timeout, pollInterval time.Duration) (string, error) {
	if harness == nil {
		return "", fmt.Errorf("harness is nil")
	}
	if agent == nil {
		return "", fmt.Errorf("package-mode agent is nil")
	}

	// A single deadline from entry bounds every step: enrollment ID
	// retrieval, request wait, approval, and status polling. Each API
	// call receives this context directly so the HTTP transport can
	// cancel in-flight requests when the deadline fires.
	enrollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	enrollmentID, err := agent.GetEnrollmentID(enrollCtx, timeout)
	if err != nil {
		return "", fmt.Errorf("get enrollment ID: %w", err)
	}

	if _, err := WaitForEnrollmentRequestWithContext(enrollCtx, harness.Client, enrollmentID, pollInterval); err != nil {
		return enrollmentID, fmt.Errorf("waiting for enrollment request: %w", err)
	}

	testLabels, err := harness.TestResourceLabels()
	if err != nil {
		return enrollmentID, err
	}
	approvalLabels := make(map[string]string, len(testLabels)+len(labels))
	for key, value := range testLabels {
		approvalLabels[key] = value
	}
	for key, value := range labels {
		approvalLabels[key] = value
	}
	if err := ApproveEnrollmentWithContext(enrollCtx, harness.Client, enrollmentID, approvalLabels); err != nil {
		return enrollmentID, err
	}

	var lastErr error
	for {
		device, err := CheckDeviceOnlineWithContext(enrollCtx, harness.Client, enrollmentID)
		if err != nil {
			lastErr = err
		} else if device != nil {
			return enrollmentID, nil
		} else {
			lastErr = fmt.Errorf("device %s is still nil or not online", enrollmentID)
		}
		select {
		case <-enrollCtx.Done():
			return enrollmentID, fmt.Errorf("waiting for device %s to come online: %w", enrollmentID, lastErr)
		case <-time.After(pollInterval):
		}
	}
}

// ClientWithResponsesInterface is the subset of the generated API client
// used by the context-aware enrollment helpers. It avoids importing the
// full generated client package in test code that only needs these calls.
type ClientWithResponsesInterface interface {
	GetEnrollmentRequestWithResponse(ctx context.Context, name string, reqEditors ...apiclient.RequestEditorFn) (*apiclient.GetEnrollmentRequestResponse, error)
	ApproveEnrollmentRequestWithResponse(ctx context.Context, name string, body v1beta1.EnrollmentRequestApproval, reqEditors ...apiclient.RequestEditorFn) (*apiclient.ApproveEnrollmentRequestResponse, error)
	GetDeviceWithResponse(ctx context.Context, name string, reqEditors ...apiclient.RequestEditorFn) (*apiclient.GetDeviceResponse, error)
}

// WaitForEnrollmentRequestWithContext polls for an enrollment request using
// the given context for deadline and cancellation, without touching the
// shared harness context.
func WaitForEnrollmentRequestWithContext(ctx context.Context, client ClientWithResponsesInterface, enrollmentID string, pollInterval time.Duration) (*v1beta1.EnrollmentRequest, error) {
	for {
		resp, err := client.GetEnrollmentRequestWithResponse(ctx, enrollmentID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("getting enrollment request %s: %w", enrollmentID, err)
		}
		if resp != nil && resp.JSON200 != nil {
			return resp.JSON200, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// ApproveEnrollmentWithContext approves an enrollment request using the
// given context for deadline and cancellation.
func ApproveEnrollmentWithContext(ctx context.Context, client ClientWithResponsesInterface, enrollmentID string, labels map[string]string) error {
	approvalLabels := make(map[string]string, len(labels))
	for k, v := range labels {
		approvalLabels[k] = v
	}
	approval := v1beta1.EnrollmentRequestApproval{
		Approved: true,
		Labels:   &approvalLabels,
	}
	resp, err := client.ApproveEnrollmentRequestWithResponse(ctx, enrollmentID, approval)
	if err != nil {
		return fmt.Errorf("approving enrollment request %s: %w", enrollmentID, err)
	}
	if resp == nil {
		return fmt.Errorf("nil response approving %s", enrollmentID)
	}
	if resp.StatusCode() != 200 {
		return fmt.Errorf("approving %s returned %d: %s", enrollmentID, resp.StatusCode(), string(resp.Body))
	}
	return nil
}

// CheckDeviceOnlineWithContext checks whether a device is online using the
// given context. Returns the device when it is online, nil when it is not
// yet ready, or an error.
func CheckDeviceOnlineWithContext(ctx context.Context, client ClientWithResponsesInterface, deviceID string) (*v1beta1.Device, error) {
	resp, err := client.GetDeviceWithResponse(ctx, deviceID)
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.JSON200 == nil {
		return nil, nil
	}
	device := resp.JSON200
	if device.Status == nil || device.Status.Summary.Status != v1beta1.DeviceSummaryStatusOnline {
		return nil, nil
	}
	return device, nil
}

// Stop terminates the helper container if it is still running.
func (a *PackageModeAgent) Stop(ctx context.Context) error {
	if a.Container != nil {
		return a.Container.Terminate(ctx)
	}
	return nil
}

// GetAgentLogs returns filtered flightctl-agent journal output from the helper container.
func (a *PackageModeAgent) GetAgentLogs(ctx context.Context) (string, error) {
	exitCode, out, err := a.execArgs(ctx, []string{
		"journalctl", "-u", "flightctl-agent", "--no-pager", "-o", "cat", "-n", "2000",
	})
	if err != nil {
		return "", fmt.Errorf("get agent logs: %w", err)
	}
	if exitCode != 0 {
		return "", fmt.Errorf("get agent logs: exit code %d: %s", exitCode, out)
	}
	return filterPackageModeAgentLogs(out), nil
}

// filterPackageModeAgentLogs keeps the latest relevant agent log lines and strips noisy journal art.
func filterPackageModeAgentLogs(logs string) string {
	var useful []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "█") || strings.Contains(line, "▀") {
			continue
		}
		if !packageModeAgentLogLineUseful(line) {
			continue
		}
		useful = append(useful, line)
	}
	if len(useful) > 400 {
		useful = useful[len(useful)-400:]
	}
	if len(useful) == 0 {
		return ""
	}
	return strings.Join(useful, "\n") + "\n"
}

// packageModeAgentLogLineUseful matches the log lines that help diagnose enrollment, reconciliation, and app pulls.
func packageModeAgentLogLineUseful(line string) bool {
	switch {
	case strings.Contains(line, "level="),
		strings.Contains(line, "/enroll/"),
		strings.Contains(line, "Waiting for enrollment"),
		strings.Contains(line, "Bootstrap"),
		strings.Contains(line, "Starting Flight"),
		strings.Contains(line, "Spec reconciliation"),
		strings.Contains(line, PackageModeRejectMessage),
		strings.Contains(line, "application"),
		strings.Contains(line, "pull"):
		return true
	default:
		return false
	}
}

// terminatePackageModeAgentContainer best-effort cleans up a partially initialized helper container.
func terminatePackageModeAgentContainer(ctx context.Context, container testcontainers.Container, reason string) {
	if container == nil {
		return
	}
	teardownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := container.Terminate(teardownCtx); err != nil {
		logrus.WithError(err).Warnf("Failed to terminate package-mode agent container after %s", reason)
	}
}

// execArgs runs a command in the helper container, drains its output, and closes the exec stream.
func (a *PackageModeAgent) execArgs(ctx context.Context, args []string) (int, string, error) {
	exitCode, reader, err := a.Container.Exec(ctx, args)
	if err != nil {
		return 0, "", err
	}
	out, readErr := readExecOutput(reader)
	if readErr != nil {
		return exitCode, "", readErr
	}
	return exitCode, out, nil
}

// readExecOutput reads and closes the stream returned by testcontainers Container.Exec.
func readExecOutput(reader io.Reader) (string, error) {
	if reader == nil {
		return "", nil
	}
	if closer, ok := reader.(io.Closer); ok {
		defer func() {
			if err := closer.Close(); err != nil {
				logrus.WithError(err).Debug("Failed to close package-mode exec stream")
			}
		}()
	}
	out, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
