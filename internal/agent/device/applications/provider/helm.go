package provider

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/chartutil"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/samber/lo"
	"gopkg.in/yaml.v3"
)

const (
	helmValuesPath     = "/var/lib/flightctl/helm/values"
	helmValuesFileName = "flightctl-values.yaml"

	dryRunTimeout = 90 * time.Second
)

// helmPullOptions returns a lazy function for resolving Helm chart pull options.
// Resolver may be nil when extracting metadata from already-pulled images (e.g., image pruning).
func helmPullOptions(resolver dependency.PullConfigResolver) dependency.ClientOptsFn {
	if resolver == nil {
		return nil
	}
	return resolver.Options(
		dependency.PullConfigSpec{
			Paths:                      []string{consts.HelmRegistryConfigPath, consts.RootContainersAuthPath},
			OptionFn:                   client.WithPullSecret,
			UseDeliveredRegistryConfig: true,
		},
		dependency.PullConfigSpec{
			Paths:    []string{consts.HelmRepositoryConfigPath},
			OptionFn: client.WithRepositoryConfig,
		},
	)
}

// CRIImageOptions resolves configuration shared by CRI image pulls and inspection.
// Resolver may be nil when extracting metadata from already-pulled images (e.g., image pruning).
func CRIImageOptions(resolver dependency.PullConfigResolver) dependency.ClientOptsFn {
	if resolver == nil {
		return nil
	}
	return resolver.Options(
		dependency.CRIConfigSpec(),
		dependency.PullConfigSpec{
			Paths:    []string{consts.RootContainersAuthPath},
			OptionFn: client.WithPullSecret,
		},
	)
}

func helmImagePullOptions(resolver dependency.PullConfigResolver) dependency.ClientOptsFn {
	if resolver == nil {
		return nil
	}
	return resolver.Options(dependency.CRIConfigSpec(), dependency.PullConfigSpec{
		Paths:                      registryconfig.ContainerAuthPaths("/root"),
		OptionFn:                   client.WithPullSecret,
		UseDeliveredRegistryConfig: true,
		User:                       v1beta1.RootUsername,
	})
}

var helmBinaryDeps = []dependencyBins{
	{variants: []string{"helm"}},
	{variants: []string{"kubectl", "oc"}},
	{variants: []string{"crictl"}},
}

// GetHelmProviderValuesPath returns the absolute path to the provider-generated values file
// for a given application name.
func GetHelmProviderValuesPath(appName string) string {
	return filepath.Join(helmValuesPath, appName, helmValuesFileName)
}

var _ Provider = (*helmProvider)(nil)
var _ appProvider = (*helmProvider)(nil)

type helmProvider struct {
	log            *log.PrefixLogger
	clients        client.CLIClients
	rw             fileio.ReadWriter
	commandChecker commandChecker
	spec           *ApplicationSpec
	namespace      string
}

func newHelmProvider(
	ctx context.Context,
	log *log.PrefixLogger,
	clients client.CLIClients,
	apiSpec *v1beta1.ApplicationProviderSpec,
	rwFactory fileio.ReadWriterFactory,
) (*helmProvider, error) {
	helmApp, err := (*apiSpec).AsHelmApplication()
	if err != nil {
		return nil, fmt.Errorf("getting helm application: %w", err)
	}

	imageSpec, err := helmApp.AsImageApplicationProviderSpec()
	if err != nil {
		return nil, fmt.Errorf("getting helm image spec: %w", err)
	}

	appName := lo.FromPtr(helmApp.Name)
	if appName == "" {
		appName, err = chartutil.SanitizeReleaseName(imageSpec.Image)
		if err != nil {
			return nil, fmt.Errorf("creating release name: %w", err)
		}
	}

	namespace := chartutil.AppNamespace(helmApp.Namespace, appName)

	chartPath := clients.Helm().GetChartPath(imageSpec.Image)

	volumeManager, err := NewVolumeManager(log, appName, v1beta1.AppTypeHelm, v1beta1.CurrentProcessUsername, nil)
	if err != nil {
		return nil, err
	}

	rw, err := rwFactory(v1beta1.CurrentProcessUsername)
	if err != nil {
		return nil, fmt.Errorf("creating read/writer: %w", err)
	}

	return &helmProvider{
		log:            log,
		clients:        clients,
		rw:             rw,
		commandChecker: client.IsCommandAvailable,
		namespace:      namespace,
		spec: &ApplicationSpec{
			Name:              appName,
			ID:                fmt.Sprintf("%s_%s", namespace, appName),
			AppType:           v1beta1.AppTypeHelm,
			Image:             imageSpec.Image,
			Path:              chartPath,
			HelmApp:           &helmApp,
			Volume:            volumeManager,
			DesiredState:      (*apiSpec).GetDesiredState(),
			RestartGeneration: (*apiSpec).GetRestartGeneration(),
		},
	}, nil
}

func (p *helmProvider) chartRef() string {
	return p.spec.Image
}

func (p *helmProvider) values() map[string]interface{} {
	return lo.FromPtr(p.spec.HelmApp.Values)
}

func (p *helmProvider) valuesFiles() []string {
	return lo.FromPtr(p.spec.HelmApp.ValuesFiles)
}

func (p *helmProvider) valuesDir() string {
	return filepath.Join(helmValuesPath, p.spec.Name)
}

func (p *helmProvider) EnsureDependencies(ctx context.Context) error {
	if err := ensureDependenciesFromAppType(helmBinaryDeps, p.commandChecker); err != nil {
		return err
	}
	version, err := p.clients.Helm().Version(ctx)
	if err != nil {
		return fmt.Errorf("%w: helm version: %w", errors.ErrAppDependency, err)
	}
	if !version.GreaterOrEqual(3, 8) {
		return fmt.Errorf("%w: helm version >= 3.8 required for OCI support, found %d.%d.%d",
			errors.ErrAppDependency, version.Major, version.Minor, version.Patch)
	}
	return nil
}

func (p *helmProvider) Verify(ctx context.Context) error {
	if err := p.EnsureDependencies(ctx); err != nil {
		return err
	}

	var apiSpec v1beta1.ApplicationProviderSpec
	err := apiSpec.FromHelmApplication(*p.spec.HelmApp)
	if err != nil {
		return fmt.Errorf("validating application spec: %w", err)
	}
	if errs := v1beta1.ValidateHelmApplicationForAgent(apiSpec, p.spec.Name, false); len(errs) > 0 {
		return fmt.Errorf("validating helm application: %w", errors.Join(errs...))
	}

	resolved, err := p.clients.Helm().IsResolved(p.chartRef())
	if err != nil {
		return fmt.Errorf("check chart resolved: %w", err)
	}
	if !resolved {
		return fmt.Errorf("chart %s not resolved", p.chartRef())
	}

	kubeconfigPath, err := p.clients.Kube().ResolveKubeconfig()
	if err != nil {
		p.log.Warnf("Cluster not available for Helm app %s: %v (will retry)", p.spec.Name, err)
		return fmt.Errorf("%w: %w", errors.ErrKubeconfigNotFound, err)
	}

	chartPath := p.spec.Path
	valuesPaths, cleanup, err := resolveHelmValues(p.spec.Name, chartPath, p.valuesFiles(), p.spec.HelmApp.Values, "", p.rw)
	if err != nil {
		return fmt.Errorf("resolving values: %w", err)
	}
	defer cleanup()

	var lintOpts []client.HelmOption
	if len(valuesPaths) > 0 {
		lintOpts = append(lintOpts, client.WithValuesFiles(valuesPaths))
	}

	if err := p.clients.Helm().Lint(ctx, chartPath, lintOpts...); err != nil {
		return fmt.Errorf("helm lint failed: %w", err)
	}

	dryRunOpts := []client.HelmOption{
		client.WithKubeconfig(kubeconfigPath),
		client.WithNamespace(p.namespace),
		client.WithCreateNamespace(),
		client.WithHelmTimeout(dryRunTimeout),
		client.WithValuesFiles(valuesPaths),
	}

	if _, err := p.clients.Helm().DryRun(ctx, p.spec.Name, chartPath, dryRunOpts...); err != nil {
		return fmt.Errorf("helm dry-run validation failed: %w", err)
	}

	return nil
}

func (p *helmProvider) Install(ctx context.Context) error {
	values := p.values()
	if len(values) == 0 {
		return nil
	}

	valuesDir := p.valuesDir()
	if err := p.rw.MkdirAll(valuesDir, fileio.DefaultDirectoryPermissions); err != nil {
		return fmt.Errorf("create values directory: %w", err)
	}

	if err := writeFlightctlHelmValues(ctx, &values, valuesDir, p.rw); err != nil {
		return fmt.Errorf("write helm values file: %w", err)
	}

	return nil
}

func (p *helmProvider) Remove(ctx context.Context) error {
	valuesDir := p.valuesDir()
	exists, err := p.rw.PathExists(valuesDir)
	if err != nil {
		return fmt.Errorf("check values directory: %w", err)
	}
	if exists {
		if err := p.rw.RemoveAll(valuesDir); err != nil {
			return fmt.Errorf("remove values directory: %w", err)
		}
	}
	return nil
}

func (p *helmProvider) Name() string {
	return p.spec.Name
}

func (p *helmProvider) ID() string {
	return p.spec.ID
}

func (p *helmProvider) Spec() *ApplicationSpec {
	return p.spec
}

func (p *helmProvider) collectOCITargets(ctx context.Context, configProvider dependency.PullConfigResolver) (dependency.OCIPullTargetsByUser, error) {
	var targets dependency.OCIPullTargetsByUser
	targets = targets.Add(v1beta1.CurrentProcessUsername, dependency.OCIPullTarget{
		Type:         dependency.OCITypeHelmChart,
		Reference:    p.spec.Image,
		PullPolicy:   v1beta1.PullIfNotPresent,
		ClientOptsFn: helmPullOptions(configProvider),
	})

	return targets, nil
}

func (p *helmProvider) extractNestedTargets(ctx context.Context, configProvider dependency.PullConfigResolver) (*AppData, error) {
	kubeconfigPath, err := p.clients.Kube().ResolveKubeconfig()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errors.ErrKubeconfigNotFound, err)
	}

	valuesPaths, cleanup, err := resolveHelmValues(p.spec.Name, p.spec.Path, p.valuesFiles(), p.spec.HelmApp.Values, "", p.rw)
	if err != nil {
		return nil, fmt.Errorf("resolving values: %w", err)
	}
	defer cleanup()

	dryRunOpts := []client.HelmOption{
		client.WithKubeconfig(kubeconfigPath),
		client.WithNamespace(p.namespace),
		client.WithHelmTimeout(dryRunTimeout),
		client.WithCreateNamespace(),
		client.WithValuesFiles(valuesPaths),
	}

	manifests, err := p.clients.Helm().DryRun(ctx, p.spec.Name, p.spec.Path, dryRunOpts...)
	if err != nil {
		return nil, err
	}

	images, err := chartutil.ExtractImagesFromManifests(manifests)
	if err != nil {
		return nil, fmt.Errorf("extract images from manifests: %w", err)
	}

	var targets []dependency.OCIPullTarget
	for _, img := range images {
		targets = append(targets, dependency.OCIPullTarget{
			Type:         dependency.OCITypeCRIImage,
			Reference:    img,
			PullPolicy:   v1beta1.PullIfNotPresent,
			ClientOptsFn: helmImagePullOptions(configProvider),
		})
	}

	p.log.Debugf("Extracted %d images from Helm chart %s", len(targets), p.chartRef())

	return &AppData{Targets: targets}, nil
}

func (p *helmProvider) parentIsAvailable(ctx context.Context) (string, string, bool, error) {
	resolved, err := p.clients.Helm().IsResolved(p.chartRef())
	if err != nil {
		return "", "", false, fmt.Errorf("check chart resolved: %w: %w", errors.WithElement(p.chartRef()), err)
	}
	if !resolved {
		return p.chartRef(), "", false, nil
	}
	// Helm charts don't have a digest concept like container images
	return p.chartRef(), "", true, nil
}

func writeFlightctlHelmValues(_ context.Context, values *map[string]any, dir string, rw fileio.ReadWriter) error {
	if values != nil && len(*values) > 0 {
		data, err := yaml.Marshal(values)
		if err != nil {
			return fmt.Errorf("marshal values: %w", err)
		}
		if err := rw.WriteFile(filepath.Join(dir, helmValuesFileName), data, fileio.DefaultFilePermissions); err != nil {
			return fmt.Errorf("write flightctl values: %w", err)
		}
	}
	return nil
}

// resolveHelmValues resolves values files to absolute paths and writes inline values.
// It validates that chart-relative values files exist in the chart directory.
// If tempPath is provided, inline values are written there; otherwise a temp directory is created.
// Returns the list of absolute values file paths, a cleanup function (may be nil), and any error.
func resolveHelmValues(
	appName string,
	chartPath string,
	valuesFiles []string,
	values *map[string]interface{},
	tempPath string,
	rw fileio.ReadWriter,
) ([]string, func(), error) {
	var paths []string

	absChartPath, err := filepath.Abs(filepath.Clean(chartPath))
	if err != nil {
		return nil, nil, fmt.Errorf("resolve chart path: %w", err)
	}

	for _, vf := range valuesFiles {
		if filepath.IsAbs(vf) {
			return nil, nil, fmt.Errorf("values file path must be relative: %s", vf)
		}

		absJoined, err := filepath.Abs(filepath.Join(absChartPath, filepath.Clean(vf)))
		if err != nil {
			return nil, nil, fmt.Errorf("resolve values file path %s: %w", vf, err)
		}

		rel, err := filepath.Rel(absChartPath, absJoined)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, nil, fmt.Errorf("values file path escapes chart directory: %s", vf)
		}

		exists, err := rw.PathExists(absJoined)
		if err != nil {
			return nil, nil, fmt.Errorf("check values file %s: %w", vf, err)
		}
		if !exists {
			return nil, nil, fmt.Errorf("values file not found in chart: %s", vf)
		}
		paths = append(paths, absJoined)
	}

	cleanupFn := func() {}
	if values != nil && len(*values) > 0 {
		if tempPath != "" {
			valuesPath := filepath.Join(tempPath, helmValuesFileName)
			valuesData, err := yaml.Marshal(values)
			if err != nil {
				return nil, nil, fmt.Errorf("marshal inline values: %w", err)
			}
			if err := rw.WriteFile(valuesPath, valuesData, fileio.DefaultFilePermissions); err != nil {
				return nil, nil, fmt.Errorf("write inline values: %w", err)
			}
			paths = append(paths, valuesPath)
		} else {
			valuesPath, cleanup, err := writeHelmValuesTemp(rw, appName, *values)
			if err != nil {
				return nil, nil, fmt.Errorf("write inline values: %w", err)
			}
			cleanupFn = cleanup
			paths = append(paths, valuesPath)
		}
	}

	return paths, cleanupFn, nil
}

// writeHelmValuesTemp writes Helm values to a temporary file for use with helm dry-run.
func writeHelmValuesTemp(rw fileio.ReadWriter, appName string, values map[string]interface{}) (string, func(), error) {
	valuesData, err := yaml.Marshal(values)
	if err != nil {
		return "", nil, fmt.Errorf("marshal values: %w", err)
	}

	tmpDir, err := rw.MkdirTemp("helm_values")
	if err != nil {
		return "", nil, fmt.Errorf("create temp dir: %w", err)
	}

	valuesPath := filepath.Join(tmpDir, appName+"-values.yaml")
	if err := rw.WriteFile(valuesPath, valuesData, fileio.DefaultFilePermissions); err != nil {
		_ = rw.RemoveAll(tmpDir)
		return "", nil, fmt.Errorf("write values file: %w", err)
	}

	cleanup := func() {
		_ = rw.RemoveAll(tmpDir)
	}

	return valuesPath, cleanup, nil
}
