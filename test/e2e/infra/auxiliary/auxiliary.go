// Package auxiliary provides shared testcontainer-based services for E2E tests.
// These run the same regardless of deployment (K8s or Quadlet): registry, git server, prometheus, jaeger.
// For deployment-specific infrastructure (where Flight Control runs), see the parent infra package
// and infra/k8s, infra/quadlet.
package auxiliary

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"github.com/onsi/ginkgo/v2"
	"github.com/sirupsen/logrus"
)

var (
	once sync.Once
	svcs *Services
)

// ApplyDeltaWorkerRegistryRemap is set by infra/setup. It writes remap config
// through InfraProvider and restarts the delta worker and render worker through Lifecycle.
var ApplyDeltaWorkerRegistryRemap func(ctx context.Context, registryURL string) error

// Services holds the E2E aux services (registry, git, prometheus, jaeger, keycloak, trustify, model registry, file server, telemetry HTTP collector).
// Same for all deployment types; created once and reused. Each service is nil until started.
// reuse is kept so Cleanup can no-op when reuse=true (containers stay running for the next run).
type Services struct {
	Registry               *Registry
	GitServer              *GitServer
	Prometheus             *Prometheus
	Jaeger                 *Jaeger
	Keycloak               *Keycloak
	Trustify               *Trustify
	ModelRegistry          *ModelRegistry
	FileServer             *FileServer
	TelemetryHTTPCollector *TelemetryHTTPCollector

	reuse bool
}

// Service identifies an aux service that can be started individually.
type Service string

const (
	ServiceRegistry               Service = "registry"
	ServiceGitServer              Service = "git-server"
	ServicePrometheus             Service = "prometheus"
	ServiceTracing                Service = "tracing"
	ServiceKeycloak               Service = "keycloak"
	ServiceTrustify               Service = "trustify"
	ServiceModelRegistry          Service = "model-registry"
	ServiceFileServer             Service = "file-server"
	ServiceTelemetryHTTPCollector Service = "telemetry-http-collector"
)

// AllServices is the default set of shared aux services (started by Get(ctx)).
// Does not include ServiceTracing, ServiceFileServer, ServiceKeycloak, ServiceTrustify,
// ServiceModelRegistry; start on-demand.
var AllServices = []Service{ServiceRegistry, ServiceGitServer, ServicePrometheus}

// Get returns the aux services, starting all of them if needed (singleton).
func Get(ctx context.Context) *Services {
	once.Do(func() {
		ConfigureDockerHost()
		var err error
		svcs, err = StartServices(ctx, AllServices)
		if err != nil {
			logrus.Fatalf("failed to start aux services: %v", err)
		}
	})
	return svcs
}

const seedMarkerEnv = "E2E_AUX_SEED_MARKER"

// seedMarkerPath returns the per-run marker file used to make registry
// population idempotent across the many suite processes on one CI shard.
// Empty means seeding is not coordinated (the historical behavior).
func seedMarkerPath() string {
	return strings.TrimSpace(os.Getenv(seedMarkerEnv))
}

// registryAlreadySeeded reports whether another process already populated the
// registry instance for this run. The marker contains the container ID, so a
// registry recreated after the marker was written is seeded again instead of
// being mistaken for the populated instance.
func registryAlreadySeeded(instance string) bool {
	path := seedMarkerPath()
	if path == "" || instance == "" {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// A missing marker means this run has not seeded the registry yet.
		// Any other read error must stay visible in CI logs.
		if !errors.Is(err, os.ErrNotExist) {
			logrus.Warnf("Failed to read registry seed marker %s: %v", path, err)
		}
		return false
	}
	return strings.TrimSpace(string(data)) == instance
}

func markRegistrySeeded(instance string) error {
	path := seedMarkerPath()
	if path == "" || instance == "" {
		return nil
	}
	return os.WriteFile(path, []byte(instance+"\n"), 0o600)
}

// seedRegistry populates the registry once per run. StartServices
// holds a lock when E2E_AUX_SEED_MARKER is set so concurrent suite processes do
// not duplicate uploads.
func (s *Services) seedRegistry(ctx context.Context) error {
	instance := s.Registry.instanceID()
	if s.Registry.Reused && registryAlreadySeeded(instance) {
		logrus.Infof("Auxiliary registry already seeded for this run (%s); skipping image/chart upload", seedMarkerPath())
		return nil
	}
	uploaded, err := s.UploadImages(ctx)
	if err != nil {
		return fmt.Errorf("failed to upload images: %w", err)
	}
	if err := s.UploadCharts(); err != nil {
		return fmt.Errorf("failed to upload charts: %w", err)
	}
	if !s.Registry.Reused {
		if err := s.UploadQuadlets(ctx); err != nil {
			return fmt.Errorf("failed to upload quadlets: %w", err)
		}
	}
	// Also check the external images when the registry is reused: it may predate
	// an image that was added to the list. Images it already has are not copied.
	if err := s.MirrorExternalTestImages(ctx); err != nil {
		return fmt.Errorf("failed to mirror external test images: %w", err)
	}
	if !uploaded {
		// CI starts the services while the image bundles are still being built.
		// Without the marker, the next start uploads them.
		return nil
	}
	if err := markRegistrySeeded(instance); err != nil {
		logrus.Warnf("Failed to write auxiliary seed marker %s: %v", seedMarkerPath(), err)
	}
	return nil
}

// StartServices starts only the requested aux services with reuse=true.
// Image bundles and charts are uploaded once per run when E2E_AUX_SEED_MARKER
// is set; without it they are uploaded on every call so fixtures match the
// current checkout even when the registry was populated by an earlier run.
// With the marker, parallel suite processes also take turns, so only the first
// one creates the containers and the others reuse them.
func StartServices(ctx context.Context, services []Service) (*Services, error) {
	path := seedMarkerPath()
	if path == "" {
		return startServices(ctx, services, false)
	}
	var s *Services
	err := withFileLock(path+".start.lock", func() error {
		var err error
		s, err = startServices(ctx, services, false)
		return err
	})
	return s, err
}

// PrepareServices is StartServices for the time before Flight Control is
// deployed: it does everything except configuring the deployment to use the
// registry. Call StartServices once the deployment is up to do that.
func PrepareServices(ctx context.Context, services []Service) (*Services, error) {
	return startServices(ctx, services, true)
}

// ConnectRegistry configures the deployment to use the registry, and leaves the
// content of the registry alone. After PrepareServices this does not have to
// wait until the images are there.
func ConnectRegistry(ctx context.Context) (*Registry, error) {
	registry := &Registry{}
	if err := registry.Start(ctx, GetDockerNetwork(), true); err != nil {
		return nil, fmt.Errorf("failed to start registry: %w", err)
	}
	return registry, nil
}

func startServices(ctx context.Context, services []Service, beforeDeployment bool) (*Services, error) {
	network := GetDockerNetwork()
	reuse := true
	s := &Services{reuse: reuse}
	for _, svc := range services {
		switch svc {
		case ServiceRegistry:
			s.Registry = &Registry{deferRemap: beforeDeployment}
			if err := s.Registry.Start(ctx, network, reuse); err != nil {
				return nil, fmt.Errorf("failed to start registry: %w", err)
			}
			if err := s.seedRegistry(ctx); err != nil {
				return nil, err
			}
		case ServiceGitServer:
			s.GitServer = &GitServer{}
			if err := s.GitServer.Start(ctx, network, reuse); err != nil {
				return nil, fmt.Errorf("failed to start git server: %w", err)
			}
		case ServicePrometheus:
			s.Prometheus = &Prometheus{}
			if err := s.Prometheus.Start(ctx, network, reuse); err != nil {
				return nil, fmt.Errorf("failed to start prometheus: %w", err)
			}
		case ServiceTracing:
			s.Jaeger = &Jaeger{}
			if err := s.Jaeger.Start(ctx, network, reuse); err != nil {
				return nil, fmt.Errorf("failed to start jaeger: %w", err)
			}
		case ServiceKeycloak:
			s.Keycloak = &Keycloak{}
			if err := s.Keycloak.Start(ctx, network, reuse); err != nil {
				return nil, fmt.Errorf("failed to start keycloak: %w", err)
			}
		case ServiceTrustify:
			s.Trustify = &Trustify{}
			if err := s.Trustify.Start(ctx, network, reuse); err != nil {
				return nil, fmt.Errorf("failed to start trustify: %w", err)
			}
		case ServiceModelRegistry:
			s.ModelRegistry = &ModelRegistry{}
			if err := s.ModelRegistry.Start(ctx, network, reuse); err != nil {
				return nil, fmt.Errorf("failed to start model registry: %w", err)
			}
		case ServiceFileServer:
			s.FileServer = &FileServer{}
			if err := s.FileServer.Start(ctx, network, reuse); err != nil {
				return nil, fmt.Errorf("failed to start file server: %w", err)
			}
		case ServiceTelemetryHTTPCollector:
			s.TelemetryHTTPCollector = &TelemetryHTTPCollector{}
			if err := s.TelemetryHTTPCollector.Start(ctx, network, reuse); err != nil {
				return nil, fmt.Errorf("failed to start telemetry HTTP collector: %w", err)
			}
		default:
			return nil, fmt.Errorf("unknown service: %q", svc)
		}
	}
	return s, nil
}

// Cleanup terminates containers when not reusing; with reuse=true containers stay running.
func (s *Services) Cleanup(ctx context.Context) {
	if s.reuse {
		logrus.Info("Aux reuse enabled: leaving containers running")
		return
	}
	logrus.Info("Terminating aux containers")
	ShutdownAll(ctx)
}

// serviceContainerNames maps each Service to its podman container name.
var serviceContainerNames = map[Service]string{
	ServiceRegistry:               registryContainerName,
	ServiceGitServer:              gitServerContainerName,
	ServicePrometheus:             prometheusContainerName,
	ServiceTracing:                jaegerContainerName,
	ServiceKeycloak:               keycloakContainerName,
	ServiceTrustify:               trustifyAPIContainer,
	ServiceModelRegistry:          modelRegistryContainerName,
	ServiceFileServer:             fileServerContainerName,
	ServiceTelemetryHTTPCollector: telemetryHTTPCollectorContainerName,
}

// telemetryCollectorContainerNameForProcess returns a process-specific
// container name for parallel E2E workers.
func telemetryCollectorContainerNameForProcess(baseName string) string {
	if baseName == "" {
		return ""
	}
	process := ginkgo.GinkgoParallelProcess()
	if process < 1 {
		process = 1
	}
	if value, err := strconv.Atoi(os.Getenv("GINKGO_PARALLEL_PROCESS")); err == nil && value > 0 {
		process = value
	}
	return fmt.Sprintf("%s-%d", baseName, process)
}

// telemetryHTTPCollectorContainerNameForProcess returns the current worker's
// HTTP collector container name.
func telemetryHTTPCollectorContainerNameForProcess() string {
	return telemetryCollectorContainerNameForProcess(telemetryHTTPCollectorContainerName)
}

// StopServices force-removes the containers for the requested aux services.
func StopServices(services []Service) error {
	var removeErr error
	for _, svc := range services {
		names, ok := serviceContainerNamesForStop(svc)
		if !ok {
			return fmt.Errorf("unknown service: %q", svc)
		}
		for _, name := range names {
			logrus.Infof("Stopping aux container %s", name)
			if err := podmanRemove(name); err != nil {
				logrus.Warnf("Could not remove %s: %v", name, err)
				removeErr = errors.Join(removeErr, fmt.Errorf("remove %s: %w", name, err))
			}
		}
		if svc == ServiceRegistry {
			logrus.Infof("Stopping satellite container %s", privateRegistryContainerName)
			if err := podmanRemove(privateRegistryContainerName); err != nil {
				logrus.Warnf("Could not remove %s: %v", privateRegistryContainerName, err)
				removeErr = errors.Join(removeErr, fmt.Errorf("remove %s: %w", privateRegistryContainerName, err))
			}
		}
		if svc == ServiceTrustify {
			StopTrustifyContainers()
		}
		if svc == ServiceModelRegistry {
			StopModelRegistryContainers()
		}
	}
	return removeErr
}

// serviceContainerNamesForStop returns all container names owned by a service.
func serviceContainerNamesForStop(svc Service) ([]string, bool) {
	name, ok := serviceContainerNames[svc]
	if !ok {
		return nil, false
	}
	if svc != ServiceTelemetryHTTPCollector {
		return []string{name}, true
	}
	return []string{telemetryHTTPCollectorContainerNameForProcess()}, true
}

func podmanRemove(containerName string) error {
	//nolint:gosec // G204: containerName is only from serviceContainerNames or package constants (fixed e2e aux names).
	cmd := exec.Command(containerRuntimeCLIName(), "rm", "-f", "-v", containerName)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
