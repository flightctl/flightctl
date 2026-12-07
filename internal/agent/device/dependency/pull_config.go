package dependency

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/log"
)

// PullConfigSpec defines a config requirement with fallback paths.
type PullConfigSpec struct {
	// Paths in fallback order - first found/resolved wins.
	Paths []string
	// OptionFn creates a client option from the resolved path.
	OptionFn func(string) client.ClientOption
	// UseDeliveredRegistryConfig enables authored precedence, staged auth, and staged transport.
	// Paths are ordered authored candidates, with the managed destination
	// first; without paths only transport applies.
	UseDeliveredRegistryConfig bool
	User                       v1beta1.Username
}

// CRIConfigSpec describes the crictl endpoint configuration.
func CRIConfigSpec() PullConfigSpec {
	return PullConfigSpec{Paths: []string{client.DefaultCRIConfigPath}, OptionFn: client.WithCRIConfig}
}

// NewCRIRuntimeResolver resolves the same endpoint configuration as workload pulls.
// A nil spec probes the live crictl configuration.
func NewCRIRuntimeResolver(log *log.PrefixLogger, factory fileio.ReadWriterFactory, cri *client.CRI) func(context.Context, *v1beta1.DeviceSpec) (*client.CRIRuntimeInfo, error) {
	return func(ctx context.Context, desired *v1beta1.DeviceSpec) (*client.CRIRuntimeInfo, error) {
		if desired == nil {
			return cri.ImageRuntimeInfo(ctx, client.WithCRIConfig(client.DefaultCRIConfigPath))
		}
		resolver := NewPullConfigResolver(log, factory)
		defer resolver.Cleanup()
		resolver.BeforeUpdate(desired)
		return cri.ImageRuntimeInfo(ctx, resolver.Options(CRIConfigSpec())()...)
	}
}

// PullConfigResolver manages the lifecycle of pull configurations
// with centralized cleanup after update completion.
type PullConfigResolver interface {
	// BeforeUpdate initializes the resolver with the desired device spec.
	// Must be called before any Options calls.
	BeforeUpdate(desired *v1beta1.DeviceSpec)

	// Options returns a lazy function that resolves configs when called.
	// For each PullConfigSpec, tries paths in order until one is found.
	// Ordinary lookups are cached; delivered chart auth follows the live files.
	Options(specs ...PullConfigSpec) ClientOptsFn

	// Cleanup cleans up all resolved configurations (temp files).
	Cleanup()
}

// GeneratedConfigSource provides private staging for registry configuration.
type GeneratedConfigSource interface {
	StagedPath(livePath string) (string, bool)
	IsManagedAuth(livePath string) (bool, error)
	StagedTransport() client.RegistryTransport
	StageAuthoredAuth(user v1beta1.Username, data []byte) (string, error)
}

type PullConfigResolverOption func(*pullConfigResolver)

func WithGeneratedConfigSource(src GeneratedConfigSource) PullConfigResolverOption {
	return func(r *pullConfigResolver) { r.generated = src }
}

type resolvedConfig struct {
	path          string
	cleanup       func()
	inlineContent []byte
}

type pullConfigResolver struct {
	log       *log.PrefixLogger
	rwFactory fileio.ReadWriterFactory
	generated GeneratedConfigSource

	mu       sync.Mutex
	desired  *v1beta1.DeviceSpec
	authored config.AuthoredFiles
	resolved map[string]*resolvedConfig
}

// NewPullConfigResolver creates a new PullConfigResolver.
func NewPullConfigResolver(log *log.PrefixLogger, rwFactory fileio.ReadWriterFactory, opts ...PullConfigResolverOption) PullConfigResolver {
	r := &pullConfigResolver{log: log, rwFactory: rwFactory}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

func (r *pullConfigResolver) BeforeUpdate(desired *v1beta1.DeviceSpec) {
	r.mu.Lock()
	defer r.mu.Unlock()

	oldDesired := r.desired
	r.desired = desired
	r.authored = nil
	if desired != nil {
		var err error
		r.authored, err = config.NewAuthoredFiles(desired.Config)
		if err != nil {
			r.log.Warnf("Failed to index authored pull configuration: %v", err)
		}
	}

	if oldDesired == nil {
		r.resolved = make(map[string]*resolvedConfig)
		return
	}

	if r.resolved == nil {
		r.resolved = make(map[string]*resolvedConfig)
		return
	}

	for path, cached := range r.resolved {
		newFile, authored := r.authored.File(path)

		// exists only on disk
		if !authored && cached.inlineContent == nil {
			continue
		}

		// exists inline in the spec
		if authored {
			content, err := newFile.ContentsDecoded()
			if err == nil && bytes.Equal(content, cached.inlineContent) {
				continue
			}
		}

		if cached.cleanup != nil {
			cached.cleanup()
		}
		delete(r.resolved, path)
	}
}

func (r *pullConfigResolver) Options(specs ...PullConfigSpec) ClientOptsFn {
	return func() []client.ClientOption {
		r.mu.Lock()
		defer r.mu.Unlock()

		if r.desired == nil {
			return nil
		}

		var opts []client.ClientOption
		useDeliveredConfig := false
		useHelmChartTransport := false
		for _, spec := range specs {
			chartAuth := spec.UseDeliveredRegistryConfig && len(spec.Paths) > 0 && spec.Paths[0] == consts.HelmRegistryConfigPath
			useDeliveredConfig = useDeliveredConfig || spec.UseDeliveredRegistryConfig
			useHelmChartTransport = useHelmChartTransport || chartAuth
			if opt := r.resolveOption(spec, chartAuth); opt != nil {
				opts = append(opts, opt)
			}
		}
		if useDeliveredConfig && r.generated != nil {
			if transport := r.generated.StagedTransport(); len(transport.Insecure) > 0 || (useHelmChartTransport && len(transport.HelmCharts) > 0) {
				opts = append(opts, client.WithRegistryTransport(transport))
			}
		}
		return opts
	}
}

func (r *pullConfigResolver) resolveOption(spec PullConfigSpec, chartAuth bool) client.ClientOption {
	paths := spec.Paths
	if len(paths) == 0 {
		return nil
	}
	if spec.UseDeliveredRegistryConfig {
		if path, ok := r.authored.First(paths); ok {
			chosen, err := r.stageAuthoredAuth(spec.User, path)
			return client.WithRequiredPullSecret(chosen, err)
		}
		if r.generated != nil {
			if staged, ok := r.generated.StagedPath(paths[0]); ok {
				return client.WithRequiredPullSecret(staged, nil)
			}
		}
		if chartAuth {
			return r.resolveLiveChartAuth(spec)
		}
		// The runtime owns native lookup for disk-only fallback candidates.
		paths = paths[:1]
	}
	for _, path := range paths {
		if cached, ok := r.resolved[path]; ok {
			r.log.Debugf("Using cached inline config from device spec for %s", path)
			return spec.OptionFn(cached.path)
		}
		if resolved, ok := r.resolve(path); ok {
			r.resolved[path] = resolved
			return spec.OptionFn(resolved.path)
		}
	}
	return nil
}

func (r *pullConfigResolver) resolveLiveChartAuth(spec PullConfigSpec) client.ClientOption {
	// Read live paths on each pull so selection follows registry configuration syncs.
	for i, path := range spec.Paths {
		if i > 0 && r.generated != nil {
			managed, err := r.generated.IsManagedAuth(path)
			if err != nil {
				return client.WithRequiredPullSecret("", fmt.Errorf("check chart auth fallback %q: %w", path, err))
			}
			if managed {
				continue
			}
		}
		if resolved, ok := r.resolve(path); ok {
			return spec.OptionFn(resolved.path)
		}
	}
	return nil
}

func (r *pullConfigResolver) stageAuthoredAuth(user v1beta1.Username, path string) (string, error) {
	file, _ := r.authored.File(path)
	data, err := file.ContentsDecoded()
	if err != nil {
		return "", fmt.Errorf("decode authored pull secret %q: %w", path, err)
	}
	if r.generated == nil {
		return "", fmt.Errorf("no staging source for authored pull secret %q", path)
	}
	staged, err := r.generated.StageAuthoredAuth(user, data)
	if err != nil {
		return "", fmt.Errorf("stage authored pull secret %q: %w", path, err)
	}
	return staged, nil
}

func (r *pullConfigResolver) resolve(configPath string) (*resolvedConfig, bool) {
	specFile, authored := r.authored.File(configPath)
	if authored {
		readWriter, err := r.rwFactory(specFile.User)
		if err != nil {
			r.log.Warnf("Failed to create read/writer for user %s: %v", specFile.User, err)
			return nil, false
		}

		exists, err := readWriter.PathExists(configPath)
		if err != nil {
			r.log.Warnf("Failed to check path exists: %v", err)
			return nil, false
		}

		specContent, err := specFile.ContentsDecoded()
		if err != nil {
			r.log.Warnf("Failed to decode config file %s contents: %v", specFile.Path, err)
			return nil, false
		}

		if exists {
			diskContent, err := readWriter.ReadFile(configPath)
			if err != nil {
				r.log.Warnf("Failed to read existing config file: %v", err)
				return nil, false
			}

			if bytes.Equal(diskContent, specContent) {
				r.log.Debugf("Using on-disk config (identical to spec): %s", configPath)
				return &resolvedConfig{
					path:          configPath,
					cleanup:       nil,
					inlineContent: specContent,
				}, true
			}
		}

		path, cleanup, err := fileio.WriteTmpFile(readWriter, "config_", "config", specContent, 0600)
		if err != nil {
			r.log.Warnf("Failed to write temp config file: %v", err)
			return nil, false
		}
		r.log.Debugf("Using inline config from device spec for %s", configPath)
		return &resolvedConfig{
			path:          path,
			cleanup:       cleanup,
			inlineContent: specContent,
		}, true
	}

	rootRW, err := r.rwFactory(v1beta1.CurrentProcessUsername)
	if err != nil {
		r.log.Warnf("Failed to create root read/writer: %v", err)
		return nil, false
	}
	exists, err := rootRW.PathExists(configPath)
	if err != nil {
		r.log.Warnf("Failed to check path exists: %v", err)
		return nil, false
	}
	if exists {
		r.log.Debugf("Using on-disk config: %s", configPath)
		return &resolvedConfig{
			path:          configPath,
			cleanup:       nil,
			inlineContent: nil,
		}, true
	}

	r.log.Debugf("No config found for path: %s (not in spec, not on disk)", configPath)
	return nil, false
}

func (r *pullConfigResolver) Cleanup() {
	r.mu.Lock()
	defer r.mu.Unlock()

	for _, cached := range r.resolved {
		if cached.cleanup != nil {
			cached.cleanup()
		}
	}
	r.resolved = nil
	r.desired = nil
	r.authored = nil
}
