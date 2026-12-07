package registryconfig

import (
	"context"
	"sync"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/userutil"
)

// Manager stages and applies native authentication, trust and transport
// configuration from rendered registry resources.
type Manager interface {
	// BeforeUpdate stages pull authentication and transport, installs native
	// pull prerequisites, and reconciles recorded outputs from earlier attempts.
	BeforeUpdate(ctx context.Context, current, desired *v1beta1.DeviceSpec, criOpts ...client.ClientOption) error
	// Sync returns the live paths of the generated outputs it successfully reconciled.
	Sync(ctx context.Context, desired *v1beta1.DeviceSpec, criOpts ...client.ClientOption) ([]string, error)
	// AfterUpdate releases staging for the spec instance passed to BeforeUpdate.
	AfterUpdate(ctx context.Context, desired *v1beta1.DeviceSpec) error
	StagedPath(livePath string) (string, bool)
	// IsManagedAuth reports whether the live file carries a recorded auth publication.
	IsManagedAuth(livePath string) (bool, error)
	// StagedTransport returns the transport settings staged for the spec
	// passed to BeforeUpdate.
	StagedTransport() client.RegistryTransport
	StageAuthoredAuth(user v1beta1.Username, data []byte) (string, error)
	Cleanup() error
}

type Option func(*manager)

func WithAccountLookup(lookup func(v1beta1.Username) (userutil.Account, error)) Option {
	return func(m *manager) { m.lookup = lookup }
}

// WithCRIRuntime configures local runtime detection and CRI-O policy activation.
func WithCRIRuntime(runtimeInfo func(context.Context, ...client.ClientOption) (*client.CRIRuntimeInfo, error), reloadCRIO func(context.Context) error, logger *log.PrefixLogger) Option {
	return func(m *manager) {
		m.runtimeInfo, m.reloadCRIO, m.log = runtimeInfo, reloadCRIO, logger
	}
}

type manager struct {
	factory     fileio.ReadWriterFactory
	dataDir     string
	lookup      func(v1beta1.Username) (userutil.Account, error)
	runtimeInfo func(context.Context, ...client.ClientOption) (*client.CRIRuntimeInfo, error)
	reloadCRIO  func(context.Context) error
	log         *log.PrefixLogger

	mu               sync.Mutex
	preparedFor      *v1beta1.DeviceSpec
	staged           map[string]*stagedOutput
	insecure         map[string]bool
	helmCharts       map[string]client.HelmChartTransport
	authored         map[v1beta1.Username]*stagedOutput
	stagingRecovered bool
}

func NewManager(factory fileio.ReadWriterFactory, dataDir string, opts ...Option) Manager {
	m := &manager{
		factory: factory,
		dataDir: dataDir,
		lookup:  userutil.LookupExecutionUser,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}
