package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/containers/image/v5/docker/reference"
	"github.com/flightctl/flightctl/api/core/v1beta1"
	client "github.com/flightctl/flightctl/internal/api/client/agent"
	baseclient "github.com/flightctl/flightctl/internal/client"
	"github.com/flightctl/flightctl/internal/container"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/pkg/reqid"
	"github.com/flightctl/flightctl/pkg/version"
	"github.com/go-chi/chi/v5/middleware"
)

// RPCMetricsCallback defines the signature for RPC metrics callback functions.
type RPCMetricsCallback func(operation string, durationSeconds float64, err error)

// RenderedDeviceParams contains the agent-only rendered query parameters.
// Firmware readiness is omitted unless the agent has a current accepted report.
type RenderedDeviceParams struct {
	KnownRenderedVersion   *string
	FirmwareBootID         *string
	FirmwareReportSequence *int64
}

// RenderedDevice keeps private acquisition transport separate from the core Device
// so it cannot be persisted with ordinary rendered specs or status.
type RenderedDevice struct {
	Device            *v1beta1.Device
	FirmwareTransport json.RawMessage
}

// NewFromConfig returns a new Flight Control API client from the given config.
func NewFromConfig(config *baseclient.Config, log *log.PrefixLogger, opts ...HTTPClientOption) (*client.ClientWithResponses, error) {
	options := &httpClientOptions{}
	for _, opt := range opts {
		opt(options)
	}

	httpClient, err := baseclient.NewHTTPClientFromConfig(config)
	if err != nil {
		return nil, fmt.Errorf("NewFromConfig: creating HTTP client %w", err)
	}

	if options.retryConfig != nil {
		retryTransport := NewRetryTransport(httpClient.Transport, log, *options.retryConfig)
		httpClient.Transport = retryTransport
	}

	ref := client.WithRequestEditorFn(func(ctx context.Context, req *http.Request) error {
		req.Header.Set(middleware.RequestIDHeader, reqid.NextRequestID())
		for key, values := range options.httpHeaders {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
		return nil
	})
	// Trim trailing slash to avoid double slash when appending /api/v1
	serverURL := baseclient.JoinServerURL(config.Service.Server, client.ServerUrlApiv1)
	return client.NewClientWithResponses(serverURL, client.WithHTTPClient(httpClient), ref)
}

// Management is the client interface for managing devices.
type Management interface {
	GetFirmwarePolicy(ctx context.Context, name string, known firmwarepolicy.Receipt, rcb ...client.RequestEditorFn) (*firmwarepolicy.View, int, error)
	AcknowledgeFirmwarePolicy(ctx context.Context, name string, receipt firmwarepolicy.Receipt, rcb ...client.RequestEditorFn) (int, error)
	UpdateDeviceStatus(ctx context.Context, name string, device v1beta1.Device, rcb ...client.RequestEditorFn) error
	GetRenderedDevice(ctx context.Context, name string, params *RenderedDeviceParams, rcb ...client.RequestEditorFn) (device *RenderedDevice, status int, firmwarePolicyRequired bool, err error)
	GetAcquisitionRender(ctx context.Context, name, bootID string, sequence int64) (*v1beta1.Device, firmwaretransport.Binding, error)
	PatchDeviceStatusWithResult(ctx context.Context, name string, patch v1beta1.PatchRequest, rcb ...client.RequestEditorFn) (*v1beta1.Device, error)
	PatchDeviceStatus(ctx context.Context, name string, patch v1beta1.PatchRequest, rcb ...client.RequestEditorFn) error
	SetRPCMetricsCallback(cb RPCMetricsCallback)
	CreateCertificateSigningRequest(ctx context.Context, csr v1beta1.CertificateSigningRequest, rcb ...client.RequestEditorFn) (*v1beta1.CertificateSigningRequest, int, error)
	GetCertificateSigningRequest(ctx context.Context, name string, rcb ...client.RequestEditorFn) (*v1beta1.CertificateSigningRequest, int, error)
}

// Enrollment is client the interface for managing device enrollment.
type Enrollment interface {
	SetRPCMetricsCallback(cb RPCMetricsCallback)
	CreateEnrollmentRequest(ctx context.Context, req v1beta1.EnrollmentRequest, cb ...client.RequestEditorFn) (*v1beta1.EnrollmentRequest, error)
	GetEnrollmentRequest(ctx context.Context, id string, cb ...client.RequestEditorFn) (*v1beta1.EnrollmentRequest, error)
}

type Bootc interface {
	// Status returns the current bootc status.
	Status(ctx context.Context) (*container.BootcHost, error)
	// Switch targets a new container image reference to boot.
	Switch(ctx context.Context, image string) error
	// SwitchOCI stages a reconstructed OCI layout directory for the next boot.
	SwitchOCI(ctx context.Context, layoutDir string) error
	// SwitchRegistry stages the registry image so bootc records the spec name.
	SwitchRegistry(ctx context.Context, image string) error
	// Rollback stages the previous deployment for the next boot.
	Rollback(ctx context.Context) error
	// UsrOverlay adds a transient writable overlayfs on `/usr` that will be discarded on reboot.
	UsrOverlay(ctx context.Context) error
	// Apply restart or reboot into the new target image.
	Apply(ctx context.Context) error
}

// IsCommandAvailable checks if a command is available in the PATH.
func IsCommandAvailable(cmdName string) bool {
	_, err := exec.LookPath(cmdName)
	return err == nil
}

// ClientOption is a functional option for configuring the client.
type ClientOption func(*clientOptions)

type clientOptions struct {
	pullSecretPath       string
	pullSecretErr        error
	pullSecretRequired   bool
	signaturePolicyPath  string
	repositoryConfigPath string
	criConfigPath        string
	timeout              time.Duration
	defaultAuth          bool
	registryTransport    RegistryTransport
}

// RegistryTransport holds staged settings keyed by normalized registry endpoint.
type RegistryTransport struct {
	// Insecure marks endpoints that use containers/image insecure mode.
	Insecure   map[string]bool
	HelmCharts map[string]HelmChartTransport
}

// HelmChartTransport holds settings for direct OCI chart downloads.
type HelmChartTransport struct {
	AdditionalCADir string
	PlainHTTP       bool
	SkipTLSVerify   bool
}

// WithRegistryTransport passes staged transport settings for matching endpoints.
func WithRegistryTransport(t RegistryTransport) ClientOption {
	return func(opts *clientOptions) {
		opts.registryTransport = t
	}
}

// insecureFor reports whether staged transport relaxes verification for
// image. Runtimes resolve short names against their search registries, so
// only references that name their registry receive the override.
func (opts *clientOptions) insecureFor(image string) bool {
	if !namesRegistry(image) {
		return false
	}
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return false
	}
	return opts.registryTransport.Insecure[reference.Domain(named)]
}

// namesRegistry reports whether the first path component of image is a
// registry host, using the containers/image short-name rule.
func namesRegistry(image string) bool {
	first, _, ok := strings.Cut(image, "/")
	return ok && (strings.ContainsAny(first, ".:") || first == "localhost")
}

// appendTransportArgs appends containers/image CLI settings for image. The
// prefix selects a side of a copy, such as "src-" or "dest-". Verification is
// only ever relaxed, so authored or native policy is never overridden toward
// verification.
func (opts *clientOptions) appendTransportArgs(args []string, image, prefix string) []string {
	if opts.insecureFor(image) {
		args = append(args, "--"+prefix+"tls-verify=false")
	}
	return args
}

// WithPullSecret sets the path to the pull secret. If unset uses the default
// path for the runtime.
func WithPullSecret(path string) ClientOption {
	return func(opts *clientOptions) {
		opts.pullSecretPath = path
	}
}

// WithRequiredPullSecret requires the staged file or returns its preparation error.
func WithRequiredPullSecret(path string, err error) ClientOption {
	return func(opts *clientOptions) {
		opts.pullSecretPath = path
		opts.pullSecretErr = err
		opts.pullSecretRequired = true
	}
}

func (opts *clientOptions) pullSecret() (string, error) {
	if opts.pullSecretErr != nil {
		return "", opts.pullSecretErr
	}
	if opts.pullSecretRequired && opts.pullSecretPath == "" {
		return "", fmt.Errorf("required pull secret path is empty")
	}
	return opts.pullSecretPath, nil
}

// WithSignaturePolicy sets the signature policy file that an image pull must
// satisfy instead of the host default policy.
func WithSignaturePolicy(path string) ClientOption {
	return func(opts *clientOptions) {
		opts.signaturePolicyPath = path
	}
}

// WithDefaultAuth lets Skopeo consult the process user's standard containers
// auth files when no explicit pull secret is set. Skopeo otherwise disables
// default credential lookup for noninteractive operations.
func WithDefaultAuth() ClientOption {
	return func(opts *clientOptions) {
		opts.defaultAuth = true
	}
}

// WithRepositoryConfig sets the path to the Helm repository configuration file.
// This is used for authenticating with HTTP-based Helm chart repositories.
func WithRepositoryConfig(path string) ClientOption {
	return func(opts *clientOptions) {
		opts.repositoryConfigPath = path
	}
}

// WithCRIConfig sets the path to the crictl configuration file.
// This is used for configuring the CRI runtime endpoint.
func WithCRIConfig(path string) ClientOption {
	return func(opts *clientOptions) {
		opts.criConfigPath = path
	}
}

// Timeout sets a custom timeout for the client operation.
// When defined, this value overrides the default client timeout.
func Timeout(timeout time.Duration) ClientOption {
	return func(opts *clientOptions) {
		opts.timeout = timeout
	}
}

// HTTPClientOption is a functional option for configuring the HTTP client
type HTTPClientOption func(*httpClientOptions)

type httpClientOptions struct {
	retryConfig *poll.Config
	httpHeaders http.Header
}

// WithHTTPRetry configures custom retry settings for the HTTP client
func WithHTTPRetry(config poll.Config) HTTPClientOption {
	return func(opts *httpClientOptions) {
		opts.retryConfig = &config
	}
}

// WithUserAgent returns an HTTPClientOption that sets the User-Agent header
// for outgoing requests using the flightctl-agent version and runtime information.
func WithUserAgent() HTTPClientOption {
	return func(opts *httpClientOptions) {
		info := version.Get()
		userAgent := fmt.Sprintf("flightctl-agent/%s (%s/%s)", info.String(), runtime.GOOS, runtime.GOARCH)
		WithHeader("User-Agent", userAgent)(opts)
	}
}

// WithHeader returns an HTTPClientOption that sets the given HTTP header for outgoing requests.
func WithHeader(key, value string) HTTPClientOption {
	return func(opts *httpClientOptions) {
		if opts.httpHeaders == nil {
			opts.httpHeaders = http.Header{}
		}
		opts.httpHeaders.Add(key, value)
	}
}
