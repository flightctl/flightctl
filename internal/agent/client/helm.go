package client

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/chartutil"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"gopkg.in/yaml.v3"
)

const (
	helmCmd                = "helm"
	defaultHelmTimeout     = 5 * time.Minute
	helmProcessGracePeriod = time.Minute
)

// HelmOption is a functional option for configuring helm operations.
type HelmOption func(*helmOptions)

type helmOptions struct {
	namespace         string
	valuesPaths       []string
	kubeconfigPath    string
	atomic            bool
	rollbackOnFailure bool
	createNamespace   bool
	install           bool
	timeout           time.Duration
	postRendererPath  string
	postRendererArgs  []string
	ignoreNotFound    bool
	helmEnv           map[string]string
}

// WithHelmEnv sets custom environment variables for this helm operation.
func WithHelmEnv(env map[string]string) HelmOption {
	return func(opts *helmOptions) {
		opts.helmEnv = env
	}
}

// WithNamespace sets the Kubernetes namespace for helm operations.
func WithNamespace(namespace string) HelmOption {
	return func(opts *helmOptions) {
		opts.namespace = namespace
	}
}

// WithValuesFile sets a single values file path for helm operations.
func WithValuesFile(path string) HelmOption {
	return func(opts *helmOptions) {
		opts.valuesPaths = []string{path}
	}
}

// WithValuesFiles sets multiple values file paths for helm operations.
func WithValuesFiles(paths []string) HelmOption {
	return func(opts *helmOptions) {
		opts.valuesPaths = paths
	}
}

// WithKubeconfig sets the kubeconfig file path for helm operations.
func WithKubeconfig(path string) HelmOption {
	return func(opts *helmOptions) {
		opts.kubeconfigPath = path
	}
}

// WithAtomic enables atomic mode for helm install/upgrade operations.
func WithAtomic() HelmOption {
	return func(opts *helmOptions) {
		opts.atomic = true
	}
}

// WithRollbackOnFailure enables the --rollback-on-failure flag for helm upgrade operations.
// This is the Helm 4.x replacement for --atomic.
func WithRollbackOnFailure() HelmOption {
	return func(opts *helmOptions) {
		opts.rollbackOnFailure = true
	}
}

// WithCreateNamespace enables automatic namespace creation for helm operations.
func WithCreateNamespace() HelmOption {
	return func(opts *helmOptions) {
		opts.createNamespace = true
	}
}

// WithInstall enables the --install flag for helm upgrade operations.
func WithInstall() HelmOption {
	return func(opts *helmOptions) {
		opts.install = true
	}
}

// WithHelmTimeout sets a custom timeout for helm operations.
func WithHelmTimeout(timeout time.Duration) HelmOption {
	return func(opts *helmOptions) {
		opts.timeout = timeout
	}
}

// WithPostRenderer sets the post-renderer binary path and arguments.
// The post-renderer is invoked after Helm renders templates, allowing
// modification of the manifests before they are applied.
func WithPostRenderer(path string, args ...string) HelmOption {
	return func(opts *helmOptions) {
		opts.postRendererPath = path
		opts.postRendererArgs = args
	}
}

// WithIgnoreNotFound treats "release not found" as a successful uninstall.
func WithIgnoreNotFound() HelmOption {
	return func(opts *helmOptions) {
		opts.ignoreNotFound = true
	}
}

// helmTimeout returns the operation timeout configured for a Helm invocation.
func helmTimeout(options *helmOptions, defaultTimeout time.Duration) time.Duration {
	if options.timeout > 0 {
		return options.timeout
	}
	return defaultTimeout
}

// helmProcessTimeout returns the outer timeout for the Helm process, including
// time for Helm to report a wait failure and complete an atomic rollback.
func helmProcessTimeout(operationTimeout time.Duration, options *helmOptions) time.Duration {
	if options.atomic || options.rollbackOnFailure {
		// Helm needs time for its Kubernetes wait and rollback to finish, plus
		// a grace period to report the failure before the process is killed.
		return 2*operationTimeout + helmProcessGracePeriod
	}
	return operationTimeout
}

// appendHelmWaitTimeout adds the Helm wait timeout for operations that wait
// for resources and may roll back on failure.
func appendHelmWaitTimeout(args []string, options *helmOptions, operationTimeout time.Duration) []string {
	if options.atomic || options.rollbackOnFailure {
		args = append(args, "--timeout", operationTimeout.String())
	}
	return args
}

// Helm provides a client for executing helm CLI commands.
type Helm struct {
	exec       executer.Executer
	log        *log.PrefixLogger
	timeout    time.Duration
	readWriter fileio.ReadWriter
	cache      *helmChartCache
	backoff    poll.Config
}

// NewHelm creates a new Helm client with the specified logger, executor, and data directory.
func NewHelm(log *log.PrefixLogger, exec executer.Executer, readWriter fileio.ReadWriter, dataDir string, backoff poll.Config) *Helm {
	chartsDir := filepath.Join(dataDir, HelmChartsDir)
	h := &Helm{
		log:        log,
		exec:       exec,
		timeout:    defaultHelmTimeout,
		readWriter: readWriter,
		backoff:    backoff,
	}
	h.cache = newHelmChartCache(h, chartsDir, readWriter, log, backoff)
	return h
}

// helmEnv returns custom environment variables for helm commands.
// It inherits the current environment and adds any custom helm-specific variables from options.
func helmEnv(opts *helmOptions) []string {
	if opts == nil || opts.helmEnv == nil {
		return nil
	}
	env := os.Environ()
	for k, v := range opts.helmEnv {
		env = append(env, k+"="+v)
	}
	return env
}

// HelmVersion represents a parsed helm CLI version.
type HelmVersion struct {
	Major int
	Minor int
	Patch int
}

// GreaterOrEqual returns true if this version is greater than or equal to the specified major.minor version.
func (v HelmVersion) GreaterOrEqual(major, minor int) bool {
	if v.Major > major {
		return true
	}
	if v.Major == major && v.Minor >= minor {
		return true
	}
	return false
}

// Version returns the installed helm CLI version.
func (h *Helm) Version(ctx context.Context) (*HelmVersion, error) {
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()

	args := []string{"version", "--short"}
	stdout, stderr, exitCode := h.exec.ExecuteWithContext(ctx, helmCmd, args...)
	if exitCode != 0 {
		return nil, fmt.Errorf("helm version: %w", errors.FromStderr(stderr, exitCode))
	}

	return parseHelmVersion(stdout)
}

func parseHelmVersion(output string) (*HelmVersion, error) {
	output = strings.TrimSpace(output)
	output = strings.TrimPrefix(output, "v")

	plusIdx := strings.Index(output, "+")
	if plusIdx > 0 {
		output = output[:plusIdx]
	}

	dashIdx := strings.Index(output, "-")
	if dashIdx > 0 {
		output = output[:dashIdx]
	}

	parts := strings.SplitN(output, ".", 3)
	if len(parts) < 2 {
		return nil, fmt.Errorf("unexpected helm version format: %q", output)
	}

	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return nil, fmt.Errorf("parse helm major version: %w", err)
	}

	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, fmt.Errorf("parse helm minor version: %w", err)
	}

	var patch int
	if len(parts) >= 3 {
		patch, err = strconv.Atoi(parts[2])
		if err != nil {
			return nil, fmt.Errorf("parse helm patch version: %w", err)
		}
	}

	return &HelmVersion{Major: major, Minor: minor, Patch: patch}, nil
}

// Pull downloads a helm chart from a registry to the specified destination directory.
func (h *Helm) Pull(ctx context.Context, chartRef, destDir string, opts ...ClientOption) error {
	options := &clientOptions{}
	for _, opt := range opts {
		opt(options)
	}

	timeout := h.timeout
	if options.timeout > 0 {
		timeout = options.timeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	normalizedRef := chartutil.NormalizeChartRef(chartRef)
	chartPath, version := chartutil.SplitChartRef(normalizedRef)
	args := []string{"pull", chartPath, "--untar", "--destination", destDir}
	if version != "" {
		args = append(args, "--version", version)
	}

	args, err := h.registryConfigArgs(args, options)
	if err != nil {
		return err
	}
	endpoint, _, _ := strings.Cut(strings.TrimPrefix(chartPath, "oci://"), "/")
	profile := options.registryTransport.HelmCharts[strings.ToLower(endpoint)]
	args, env, err := h.applyChartTransport(ctx, args, profile)
	if err != nil {
		return fmt.Errorf("OCI chart registry %q: %w", endpoint, err)
	}

	h.log.Debugf("Pulling helm chart %s to %s (timeout: %v)", chartRef, destDir, timeout)
	_, stderr, exitCode := h.executeChartCommand(ctx, args, options, env)
	if exitCode != 0 {
		return fmt.Errorf("helm pull: %w", errors.FromStderr(stderr, exitCode))
	}
	h.log.Debugf("Helm chart %s pulled successfully", chartRef)

	return nil
}

func (h *Helm) applyChartTransport(ctx context.Context, args []string, profile HelmChartTransport) ([]string, map[string]string, error) {
	var flag string
	var minMinor int
	switch {
	case profile.PlainHTTP:
		flag, minMinor = "--plain-http", 13
	case profile.SkipTLSVerify:
		flag, minMinor = "--insecure-skip-tls-verify", 12
	case profile.AdditionalCADir != "":
		// Helm's --ca-file replaces the system pool. Extend Go's certificate
		// directory lookup instead, leaving SSL_CERT_FILE and verification intact.
		dirs := os.Getenv("SSL_CERT_DIR")
		if dirs == "" {
			dirs = "/etc/ssl/certs:/etc/pki/tls/certs"
		}
		return args, map[string]string{"SSL_CERT_DIR": dirs + ":" + profile.AdditionalCADir}, nil
	}
	if flag == "" {
		return args, nil, nil
	}
	version, err := h.Version(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("check Helm support for %s: %w", flag, err)
	}
	if !version.GreaterOrEqual(3, minMinor) {
		return nil, nil, fmt.Errorf("%s for OCI chart pulls requires Helm 3.%d or later", flag, minMinor)
	}
	return append(args, flag), nil, nil
}

func (h *Helm) registryConfigArgs(args []string, options *clientOptions) ([]string, error) {
	path, err := options.pullSecret()
	if err != nil || path == "" {
		return args, err
	}
	exists, err := h.readWriter.PathExists(path)
	if err != nil {
		return nil, fmt.Errorf("check registry config path: %w", err)
	}
	if exists {
		return append(args, "--registry-config", path), nil
	}
	if options.pullSecretRequired {
		return nil, fmt.Errorf("required pull secret does not exist: %s", path)
	}
	h.log.Errorf("Registry config path does not exist: %s", path)
	return args, nil
}

func (h *Helm) executeChartCommand(ctx context.Context, args []string, options *clientOptions, env map[string]string) (string, string, int) {
	if options.pullSecretRequired {
		if env == nil {
			env = make(map[string]string, 1)
		}
		// Helm consults Docker config after the explicit registry store misses.
		env["DOCKER_CONFIG"] = filepath.Dir(options.pullSecretPath)
	}
	if len(env) != 0 {
		return h.exec.ExecuteWithContextFromDir(ctx, "", helmCmd, args, helmEnv(&helmOptions{helmEnv: env})...)
	}
	return h.exec.ExecuteWithContext(ctx, helmCmd, args...)
}

// DependencyUpdate updates the dependencies for a chart at the specified path.
func (h *Helm) DependencyUpdate(ctx context.Context, chartPath string, opts ...ClientOption) error {
	options := &clientOptions{}
	for _, opt := range opts {
		opt(options)
	}

	timeout := h.timeout
	if options.timeout > 0 {
		timeout = options.timeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"dependency", "update", chartPath}

	if options.repositoryConfigPath != "" {
		exists, err := h.readWriter.PathExists(options.repositoryConfigPath)
		if err != nil {
			return fmt.Errorf("check repository config path: %w", err)
		}
		if !exists {
			h.log.Errorf("Repository config path does not exist: %s", options.repositoryConfigPath)
		} else {
			args = append(args, "--repository-config", options.repositoryConfigPath)
		}
	}

	args, err := h.registryConfigArgs(args, options)
	if err != nil {
		return err
	}

	h.log.Debugf("Updating helm chart dependencies at %s (timeout: %v)", chartPath, timeout)
	_, stderr, exitCode := h.executeChartCommand(ctx, args, options, nil)
	if exitCode != 0 {
		return fmt.Errorf("helm dependency update: %w", errors.FromStderr(stderr, exitCode))
	}
	h.log.Debugf("Helm chart dependencies updated at %s", chartPath)

	return nil
}

// Install installs a helm chart as a release with the specified name.
func (h *Helm) Install(ctx context.Context, releaseName, chartPath string, opts ...HelmOption) error {
	options := &helmOptions{}
	for _, opt := range opts {
		opt(options)
	}

	timeout := helmTimeout(options, h.timeout)

	ctx, cancel := context.WithTimeout(ctx, helmProcessTimeout(timeout, options))
	defer cancel()

	args := []string{"install", releaseName, chartPath}

	if options.namespace != "" {
		args = append(args, "--namespace", options.namespace)
	}

	if options.createNamespace {
		args = append(args, "--create-namespace")
	}

	for _, valuesPath := range options.valuesPaths {
		exists, err := h.readWriter.PathExists(valuesPath)
		if err != nil {
			return fmt.Errorf("check values file path: %w", err)
		}
		if !exists {
			return fmt.Errorf("values file does not exist: %s", valuesPath)
		}
		args = append(args, "--values", valuesPath)
	}

	if options.kubeconfigPath != "" {
		exists, err := h.readWriter.PathExists(options.kubeconfigPath)
		if err != nil {
			return fmt.Errorf("check kubeconfig path: %w", err)
		}
		if !exists {
			return fmt.Errorf("kubeconfig does not exist: %s", options.kubeconfigPath)
		}
		args = append(args, "--kubeconfig", options.kubeconfigPath)
	}

	if options.atomic {
		args = append(args, "--atomic")
	}

	if options.rollbackOnFailure {
		args = append(args, "--rollback-on-failure")
	}
	args = appendHelmWaitTimeout(args, options, timeout)

	if options.postRendererPath != "" {
		args = append(args, "--post-renderer", options.postRendererPath)
		for _, arg := range options.postRendererArgs {
			args = append(args, "--post-renderer-args", arg)
		}
	}

	_, stderr, exitCode := h.exec.ExecuteWithContext(ctx, helmCmd, args...)
	if exitCode != 0 {
		return fmt.Errorf("helm install: %w", errors.FromStderr(stderr, exitCode))
	}

	return nil
}

// Upgrade upgrades an existing helm release to a new chart version.
func (h *Helm) Upgrade(ctx context.Context, releaseName, chartPath string, opts ...HelmOption) error {
	options := &helmOptions{}
	for _, opt := range opts {
		opt(options)
	}

	timeout := helmTimeout(options, h.timeout)

	ctx, cancel := context.WithTimeout(ctx, helmProcessTimeout(timeout, options))
	defer cancel()

	args := []string{"upgrade", releaseName, chartPath}

	if options.install {
		args = append(args, "--install")
	}

	if options.namespace != "" {
		args = append(args, "--namespace", options.namespace)
	}

	if options.createNamespace {
		args = append(args, "--create-namespace")
	}

	for _, valuesPath := range options.valuesPaths {
		exists, err := h.readWriter.PathExists(valuesPath)
		if err != nil {
			return fmt.Errorf("check values file path: %w", err)
		}
		if !exists {
			return fmt.Errorf("values file does not exist: %s", valuesPath)
		}
		args = append(args, "--values", valuesPath)
	}

	if options.kubeconfigPath != "" {
		exists, err := h.readWriter.PathExists(options.kubeconfigPath)
		if err != nil {
			return fmt.Errorf("check kubeconfig path: %w", err)
		}
		if !exists {
			return fmt.Errorf("kubeconfig does not exist: %s", options.kubeconfigPath)
		}
		args = append(args, "--kubeconfig", options.kubeconfigPath)
	}

	if options.atomic {
		args = append(args, "--atomic")
	}

	if options.rollbackOnFailure {
		args = append(args, "--rollback-on-failure")
	}
	args = appendHelmWaitTimeout(args, options, timeout)

	if options.postRendererPath != "" {
		args = append(args, "--post-renderer", options.postRendererPath)
		for _, arg := range options.postRendererArgs {
			args = append(args, "--post-renderer-args", arg)
		}
	}

	var stdout, stderr string
	var exitCode int
	if env := helmEnv(options); env != nil {
		stdout, stderr, exitCode = h.exec.ExecuteWithContextFromDir(ctx, "", helmCmd, args, env...)
	} else {
		stdout, stderr, exitCode = h.exec.ExecuteWithContext(ctx, helmCmd, args...)
	}
	_ = stdout
	if exitCode != 0 {
		return fmt.Errorf("helm upgrade: %w", errors.FromStderr(stderr, exitCode))
	}

	return nil
}

// Uninstall removes a helm release from the cluster.
func (h *Helm) Uninstall(ctx context.Context, releaseName string, opts ...HelmOption) error {
	options := &helmOptions{}
	for _, opt := range opts {
		opt(options)
	}

	timeout := h.timeout
	if options.timeout > 0 {
		timeout = options.timeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"uninstall", releaseName}

	if options.namespace != "" {
		args = append(args, "--namespace", options.namespace)
	}

	if options.kubeconfigPath != "" {
		exists, err := h.readWriter.PathExists(options.kubeconfigPath)
		if err != nil {
			return fmt.Errorf("check kubeconfig path: %w", err)
		}
		if !exists {
			return fmt.Errorf("kubeconfig does not exist: %s", options.kubeconfigPath)
		}
		args = append(args, "--kubeconfig", options.kubeconfigPath)
	}

	if options.ignoreNotFound {
		args = append(args, "--ignore-not-found")
	}

	_, stderr, exitCode := h.exec.ExecuteWithContext(ctx, helmCmd, args...)
	if exitCode != 0 {
		return fmt.Errorf("helm uninstall: %w", errors.FromStderr(stderr, exitCode))
	}

	return nil
}

// Template renders a helm chart and returns the resulting Kubernetes manifests.
func (h *Helm) Template(ctx context.Context, releaseName, chartPath string, opts ...HelmOption) (string, error) {
	options := &helmOptions{}
	for _, opt := range opts {
		opt(options)
	}

	timeout := h.timeout
	if options.timeout > 0 {
		timeout = options.timeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"template", releaseName, chartPath, "--skip-tests"}

	if options.namespace != "" {
		args = append(args, "--namespace", options.namespace)
	}

	for _, valuesPath := range options.valuesPaths {
		exists, err := h.readWriter.PathExists(valuesPath)
		if err != nil {
			return "", fmt.Errorf("check values file path: %w", err)
		}
		if !exists {
			return "", fmt.Errorf("values file does not exist: %s", valuesPath)
		}
		args = append(args, "--values", valuesPath)
	}

	stdout, stderr, exitCode := h.exec.ExecuteWithContext(ctx, helmCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("helm template: %w", errors.FromStderr(stderr, exitCode))
	}

	return stdout, nil
}

// Lint runs helm lint on a chart to validate its structure and templates.
func (h *Helm) Lint(ctx context.Context, chartPath string, opts ...HelmOption) error {
	options := &helmOptions{}
	for _, opt := range opts {
		opt(options)
	}

	timeout := h.timeout
	if options.timeout > 0 {
		timeout = options.timeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"lint", chartPath}

	for _, valuesPath := range options.valuesPaths {
		exists, err := h.readWriter.PathExists(valuesPath)
		if err != nil {
			return fmt.Errorf("check values file path: %w", err)
		}
		if !exists {
			return fmt.Errorf("values file does not exist: %s", valuesPath)
		}
		args = append(args, "--values", valuesPath)
	}

	_, stderr, exitCode := h.exec.ExecuteWithContext(ctx, helmCmd, args...)
	if exitCode != 0 {
		return fmt.Errorf("helm lint: %w", errors.FromStderr(stderr, exitCode))
	}

	return nil
}

// helmDryRunOutput represents the YAML output structure from helm dry-run.
type helmDryRunOutput struct {
	Manifest string `yaml:"manifest"`
}

// DryRun performs a helm upgrade --install --dry-run=server to validate
// the chart against the Kubernetes API server without actually installing it.
// Returns only the manifest (raw YAML) for compatibility with Template output.
func (h *Helm) DryRun(ctx context.Context, releaseName, chartPath string, opts ...HelmOption) (string, error) {
	options := &helmOptions{}
	for _, opt := range opts {
		opt(options)
	}

	timeout := h.timeout
	if options.timeout > 0 {
		timeout = options.timeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := []string{"upgrade", "--install", "--dry-run=server", "-o", "yaml", releaseName, chartPath}

	if options.namespace != "" {
		args = append(args, "--namespace", options.namespace)
	}

	if options.createNamespace {
		args = append(args, "--create-namespace")
	}

	for _, valuesPath := range options.valuesPaths {
		exists, err := h.readWriter.PathExists(valuesPath)
		if err != nil {
			return "", fmt.Errorf("check values file path: %w", err)
		}
		if !exists {
			return "", fmt.Errorf("values file does not exist: %s", valuesPath)
		}
		args = append(args, "--values", valuesPath)
	}

	if options.kubeconfigPath != "" {
		exists, err := h.readWriter.PathExists(options.kubeconfigPath)
		if err != nil {
			return "", fmt.Errorf("check kubeconfig path: %w", err)
		}
		if !exists {
			return "", fmt.Errorf("kubeconfig does not exist: %s", options.kubeconfigPath)
		}
		args = append(args, "--kubeconfig", options.kubeconfigPath)
	}

	stdout, stderr, exitCode := h.exec.ExecuteWithContext(ctx, helmCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("helm dry-run: %w", errors.FromStderr(stderr, exitCode))
	}

	var output helmDryRunOutput
	if err := yaml.Unmarshal([]byte(stdout), &output); err != nil {
		return "", fmt.Errorf("parse dry-run output: %w", err)
	}

	return output.Manifest, nil
}

// Resolve ensures a chart is pulled and its dependencies are updated.
func (h *Helm) Resolve(ctx context.Context, chartRef string, opts ...ClientOption) error {
	return h.cache.Pull(ctx, chartRef, opts...)
}

// IsResolved returns true if the chart has been fully resolved (pulled and dependencies updated).
func (h *Helm) IsResolved(chartRef string) (bool, error) {
	return h.cache.IsResolved(chartRef)
}

// GetChartPath returns the local filesystem path for a cached chart.
func (h *Helm) GetChartPath(chartRef string) string {
	return h.cache.GetChartPath(chartRef)
}

// RemoveChart removes a cached helm chart by its reference.
// The chart reference format is: oci://registry/chart:version or registry/chart:version
func (h *Helm) RemoveChart(chartRef string) error {
	return h.cache.RemoveChartByRef(chartRef)
}
