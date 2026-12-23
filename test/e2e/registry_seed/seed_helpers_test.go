package registry_seed_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	seedconfig "github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/login"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/yaml"
)

const (
	// seedLabel selects the installation credential seeding suite in CI.
	seedLabel = "registry-seed"
	// seedRedHatRegistry is the registry seeded by the default allowlist.
	seedRedHatRegistry = "registry.redhat.io"
)

// seedSource identifies the deployment's configured installation source Secret.
type seedSource struct {
	Namespace string
	Name      string
	Key       string
}

// seedCredential is one registry entry of the installation source document.
type seedCredential struct {
	Username string
	// Password empty encodes a user-only entry the seeder must reject.
	Password string
}

// readSeedSource reads the installation seed source from the worker's service config.
func readSeedSource() (seedSource, error) {
	providers := setup.GetDefaultProviders()
	config, err := providers.Infra.GetServiceConfig(infra.ServiceWorker)
	if err != nil {
		return seedSource{}, fmt.Errorf("read worker config: %w", err)
	}
	var parsed struct {
		RegistryCredentials *struct {
			Seed *struct {
				Source *struct {
					SecretRef *struct {
						Namespace string `json:"namespace"`
						Name      string `json:"name"`
						Key       string `json:"key"`
					} `json:"secretRef"`
				} `json:"source"`
			} `json:"seed"`
		} `json:"registryCredentials"`
	}
	if err := yaml.Unmarshal([]byte(config), &parsed); err != nil {
		return seedSource{}, fmt.Errorf("decode worker config: %w", err)
	}
	ref := lo.FromPtr(lo.FromPtr(lo.FromPtr(parsed.RegistryCredentials).Seed).Source).SecretRef
	if ref == nil {
		return seedSource{}, errNoSeedSource
	}
	return seedSource{Namespace: ref.Namespace, Name: ref.Name, Key: ref.Key}, nil
}

// errNoSeedSource reports that the deployment has no installation seed source;
// it is the only condition that legitimately skips a spec.
var errNoSeedSource = errors.New("the worker config has no installation seed Secret source")

// seedSourceForEnvironment returns the deployment's installation seed source.
// Quadlet deployments read the rootful host auth file instead of a Secret and
// get an empty source. The error is errNoSeedSource when the deployment has
// no source configured; the spec decides whether that means skip. Retrieval
// and decoding errors are returned for the spec to fail on.
func seedSourceForEnvironment() (seedSource, error) {
	if infra.IsQuadletEnvironment() {
		return seedSource{}, nil
	}
	return readSeedSource()
}

// seedSourceSkipReason explains why a spec skips when the deployment has no
// installation seed source configured.
const seedSourceSkipReason = "the deployment has no installation seed source configured (deploy with registryCredentials.seed enabled; see the suite README)"

// dockerAuthDocument builds a Docker config document with one entry per registry.
func dockerAuthDocument(entries map[string]seedCredential) ([]byte, error) {
	auths := make(map[string]map[string]string, len(entries))
	for seededRegistry, credential := range entries {
		raw := credential.Username
		if credential.Password != "" {
			raw += ":" + credential.Password
		}
		auths[seededRegistry] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(raw))}
	}
	document, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		return nil, fmt.Errorf("encode the installation source document: %w", err)
	}
	return document, nil
}

// updateSeedSource writes the installation source Secret content.
func updateSeedSource(ctx context.Context, source seedSource, document []byte) error {
	providers := setup.GetDefaultProviders()
	return providers.Secrets.CreateSecret(ctx, source.Namespace, source.Name, map[string]string{source.Key: string(document)})
}

// restartSeedWorker restarts the worker and waits for it to become ready.
func restartSeedWorker() error {
	providers := setup.GetDefaultProviders()
	if err := providers.Lifecycle.Restart(infra.ServiceWorker); err != nil {
		return err
	}
	return providers.Lifecycle.WaitForReady(infra.ServiceWorker, util.DURATION_TIMEOUT)
}

// configureSeeding sets the worker's installation seed state, preserving the
// configured source, and restores the original configuration on cleanup.
// A nil registries list restores the default allowlist.
func configureSeeding(enabled bool, registries []string) error {
	providers := setup.GetDefaultProviders()
	const service = infra.ServiceWorker
	original, err := providers.Infra.GetServiceConfig(service)
	if err != nil {
		return fmt.Errorf("read worker config: %w", err)
	}
	DeferCleanup(func() error {
		if err := providers.Infra.SetServiceConfig(service, "config.yaml", original); err != nil {
			return err
		}
		return restartSeedWorker()
	})
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(original), &cfg); err != nil {
		return fmt.Errorf("decode worker config: %w", err)
	}
	credentials, _ := cfg["registryCredentials"].(map[string]any)
	if credentials == nil {
		credentials = map[string]any{}
		cfg["registryCredentials"] = credentials
	}
	seed, _ := credentials["seed"].(map[string]any)
	if seed == nil {
		seed = map[string]any{}
		credentials["seed"] = seed
	}
	seed["enabled"] = enabled
	if enabled {
		if _, hasSource := seed["source"]; !hasSource {
			if !infra.IsQuadletEnvironment() {
				return errors.New("the worker config has no installation seed source")
			}
			// The Quadlet render omits registryCredentials while disabled; the
			// worker reads the filtered helper output from its read-only secret mount.
			seed["source"] = map[string]any{"authFile": infra.InstallationPullAuthMountPath}
		}
	}
	if registries == nil {
		delete(seed, "registries")
	} else {
		seed["registries"] = registries
	}
	updated, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode worker config: %w", err)
	}
	if err := providers.Infra.SetServiceConfig(service, "config.yaml", string(updated)); err != nil {
		return fmt.Errorf("write worker config: %w", err)
	}
	return restartSeedWorker()
}

// installationSeeds returns the installation seed Repositories visible in the
// current organization, keyed by their seeded registry.
func installationSeeds(h *e2e.Harness) (map[string]v1beta1.Repository, error) {
	list, err := h.ListRepositories()
	if err != nil {
		return nil, err
	}
	seeds := make(map[string]v1beta1.Repository)
	for _, item := range list.Items {
		if origin, marked := lo.FromPtr(item.Metadata.Annotations)[v1beta1.RepositoryAnnotationInstallationSeed]; marked {
			seeds[origin] = item
		}
	}
	return seeds, nil
}

// waitForSeed waits for the installation seed of the given registry in the current organization.
func waitForSeed(ctx context.Context, h *e2e.Harness, seededRegistry string) (v1beta1.Repository, error) {
	var seed v1beta1.Repository
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.DURATION_TIMEOUT, true, func(context.Context) (bool, error) {
		seeds, err := installationSeeds(h)
		if err != nil {
			return false, err
		}
		found, ok := seeds[seededRegistry]
		if !ok {
			return false, nil
		}
		seed = found
		return true, nil
	})
	if err != nil {
		return seed, fmt.Errorf("wait for the %s installation seed: %w", seededRegistry, err)
	}
	return seed, nil
}

// seedCheck verifies the installation seed structure shared by every scenario.
func seedCheck(seed v1beta1.Repository, seededRegistry string) error {
	if name := lo.FromPtr(seed.Metadata.Name); name == "" {
		return errors.New("installation seed has no name")
	}
	if origin := lo.FromPtr(seed.Metadata.Annotations)[v1beta1.RepositoryAnnotationInstallationSeed]; origin != seededRegistry {
		return fmt.Errorf("installation seed origin %q, want %q", origin, seededRegistry)
	}
	spec, err := seed.Spec.AsOciRepoSpec()
	if err != nil {
		return fmt.Errorf("decode installation seed spec: %w", err)
	}
	if spec.Type != v1beta1.OciRepoSpecTypeOci || spec.Registry != seededRegistry {
		return fmt.Errorf("installation seed is not the OCI Repository for %s", seededRegistry)
	}
	if lo.FromPtr(spec.AccessMode) != v1beta1.Read {
		return fmt.Errorf("installation seed access mode %q, want Read", lo.FromPtr(spec.AccessMode))
	}
	if !lo.FromPtr(spec.DevicePullAccess) {
		return errors.New("installation seed delivery must be explicitly enabled")
	}
	if spec.OciAuth == nil {
		return errors.New("installation seed has no credential")
	}
	return nil
}

// assertSeedSecretGrants verifies the worker has get-only access to the source
// Secret and the API service account has none.
func assertSeedSecretGrants(ctx context.Context, source seedSource) error {
	providers := setup.GetDefaultProviders()
	rbac := providers.RBAC
	internalNamespace := providers.Infra.GetInternalNamespace()
	releaseNamespace := providers.Infra.GetExternalNamespace()
	roleName := fmt.Sprintf("flightctl-worker-registry-seed-%s", releaseNamespace)

	rules, err := rbac.GetRolePolicyRules(ctx, source.Namespace, roleName)
	if err != nil {
		return fmt.Errorf("read the installation seed role: %w", err)
	}
	if len(rules) != 1 {
		return fmt.Errorf("installation seed role must have exactly one rule, got %d", len(rules))
	}
	if len(rules[0].Verbs) != 1 || rules[0].Verbs[0] != "get" {
		return fmt.Errorf("installation seed role must grant get only, got %v", rules[0].Verbs)
	}
	if len(rules[0].Resources) != 1 || rules[0].Resources[0] != "secrets" {
		return fmt.Errorf("installation seed role must target secrets only, got %v", rules[0].Resources)
	}
	if len(rules[0].ResourceNames) != 1 || rules[0].ResourceNames[0] != source.Name {
		return fmt.Errorf("installation seed role must name only the source Secret %s, got %v", source.Name, rules[0].ResourceNames)
	}

	bindings, err := rbac.ListRoleBindings(ctx, source.Namespace)
	if err != nil {
		return fmt.Errorf("list role bindings in the source namespace: %w", err)
	}
	workerBound := false
	for _, binding := range bindings {
		for _, subject := range binding.Subjects {
			if subject.Kind != "ServiceAccount" {
				continue
			}
			if subject.Name == "flightctl-worker" && subject.Namespace == internalNamespace && binding.RoleName == roleName {
				workerBound = true
			}
		}
	}
	if !workerBound {
		return fmt.Errorf("the worker service account is not bound to the installation seed role %s", roleName)
	}

	// SubjectAccessReview is authoritative for the API's lack of access:
	// role-rule inspection alone misses wildcards, ClusterRole bindings,
	// cluster-level grants, and grants routed through service-account groups.
	if reviewer, ok := rbac.(infra.SecretAccessReviewer); ok {
		apiAllowed, err := reviewer.CanGetSecret(ctx, source.Namespace, releaseNamespace, "flightctl-api", source.Name)
		if err != nil {
			return fmt.Errorf("check the API service account's Secret access: %w", err)
		}
		if apiAllowed {
			return fmt.Errorf("the API service account must not access the source Secret")
		}
		workerAllowed, err := reviewer.CanGetSecret(ctx, source.Namespace, internalNamespace, "flightctl-worker", source.Name)
		if err != nil {
			return fmt.Errorf("check the worker service account's Secret access: %w", err)
		}
		if !workerAllowed {
			return fmt.Errorf("the worker service account must be able to get the source Secret")
		}
	}
	return nil
}

// seedWorkloadBase is the aux-registry base image used for seed fixtures.
const seedWorkloadBase = "flightctl-tests/alpine:v1"

// seedAppName is the container application consuming the seeded credential.
const seedAppName = "seed-private-container"

// seedImage is a private workload published to a registry endpoint.
type seedImage struct {
	endpoint   string
	repository string
	manifest   string
	layer      string
}

// publishSeedWorkload publishes a marker image under the spec-owned scope that stays running.
func publishSeedWorkload(ctx context.Context, scope string) (seedImage, error) {
	return publishSeedImage(ctx, scope, registry.URL+"/"+seedWorkloadBase, "sleep", "3600")
}

// publishSeedLauncher publishes a private launcher image for VM applications.
func publishSeedLauncher(ctx context.Context, scope string) (seedImage, error) {
	return publishSeedImage(ctx, scope, seedconfig.DefaultVirtLauncherImage)
}

// publishSeedImage builds one spec-specific layer from the given source and pushes it.
func publishSeedImage(ctx context.Context, scope, source string, command ...string) (seedImage, error) {
	tag := registry.URL + "/" + scope + ":" + "fixture"
	dir := GinkgoT().TempDir()
	marker := path.Base(scope)
	if err := os.WriteFile(path.Join(dir, "marker"), []byte(scope), 0600); err != nil {
		return seedImage{}, err
	}
	containerfile := fmt.Sprintf("FROM %s\nCOPY marker /%s\n", source, marker)
	if len(command) > 0 {
		encoded, err := json.Marshal(command)
		if err != nil {
			return seedImage{}, err
		}
		containerfile += fmt.Sprintf("CMD %s\n", encoded)
	}
	if err := os.WriteFile(path.Join(dir, "Containerfile"), []byte(containerfile), 0600); err != nil {
		return seedImage{}, err
	}
	if out, err := seedFixtureCommand(ctx, "podman", "build", "--tls-verify=false", "--tag", tag, dir); err != nil {
		return seedImage{}, fmt.Errorf("build seed fixture: %w: %s", err, out)
	}
	DeferCleanup(func(cleanupCtx SpecContext) error {
		_, err := seedFixtureCommand(cleanupCtx, "podman", "image", "rm", "--ignore", tag)
		return err
	}, NodeTimeout(util.TIMEOUT))
	if out, err := seedFixtureCommand(ctx, "podman", "push", "--tls-verify=false", tag); err != nil {
		return seedImage{}, fmt.Errorf("push seed fixture: %w: %s", err, out)
	}
	DeferCleanup(func(cleanupCtx SpecContext) error {
		_, err := seedFixtureCommand(cleanupCtx, "skopeo", "delete", "--tls-verify=false", "docker://"+tag)
		return err
	}, NodeTimeout(util.TIMEOUT))
	return trackSeedFixture(ctx, scope)
}

// seedFixtureCommand runs host-side tooling for the disposable seed fixture.
func seedFixtureCommand(ctx context.Context, command string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, command, args...).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", command, args[0], err, out)
	}
	return out, nil
}

// trackSeedFixture inspects the published fixture for its exact manifest and layer digests.
func trackSeedFixture(ctx context.Context, scope string) (seedImage, error) {
	ref := "docker://" + registry.URL + "/" + scope + ":fixture"
	out, err := seedFixtureCommand(ctx, "skopeo", "inspect", "--tls-verify=false", "--raw", ref)
	if err != nil {
		return seedImage{}, err
	}
	var manifest ocispec.Manifest
	if err := json.Unmarshal(out, &manifest); err != nil {
		return seedImage{}, fmt.Errorf("decode seed fixture %s: %w", ref, err)
	}
	if len(manifest.Layers) == 0 {
		return seedImage{}, fmt.Errorf("seed fixture %s has no layers", ref)
	}
	layer := manifest.Layers[len(manifest.Layers)-1].Digest
	if err := layer.Validate(); err != nil {
		return seedImage{}, fmt.Errorf("invalid final layer digest for %s: %w", ref, err)
	}
	return seedImage{
		endpoint:   registry.Authenticated.HostPort,
		repository: scope,
		manifest:   digest.FromBytes(out).String(),
		layer:      layer.String(),
	}, nil
}

// reference addresses the immutable image through the selected endpoint.
func (i seedImage) reference() string {
	return i.endpoint + "/" + i.repository + "@" + i.manifest
}

// seedPullCheck requires a fresh manifest and layer GET as the given principal.
func seedPullCheck(ctx context.Context, endpoint auxiliary.RegistryEndpoint, image seedImage, since time.Time, username string) error {
	requests, err := endpoint.Requests(ctx, image.repository, since)
	if err != nil {
		return err
	}
	manifestPath := "/v2/" + image.repository + "/manifests/" + image.manifest
	layerPath := "/v2/" + image.repository + "/blobs/" + image.layer
	var manifest, layer bool
	for _, request := range requests {
		if request.Method != http.MethodGet || request.Status != http.StatusOK {
			continue
		}
		if request.Path != manifestPath && request.Path != layerPath {
			continue
		}
		if request.Username != username || request.Scheme != string(v1beta1.Https) {
			return fmt.Errorf("unexpected principal or scheme for %s: %+v", image.reference(), request)
		}
		manifest = manifest || request.Path == manifestPath
		layer = layer || request.Path == layerPath
	}
	if !manifest || !layer {
		return fmt.Errorf("expected manifest and layer GET as %s for %s; observed %+v", username, image.reference(), requests)
	}
	return nil
}

// enrollSeedDevice starts the prepared guest, enrolls it, and waits for registry configuration support.
func enrollSeedDevice(ctx context.Context, h *e2e.Harness) (string, error) {
	if err := h.SetupVMFromPool(GinkgoParallelProcess()); err != nil {
		return "", err
	}
	if err := h.StartAgentWithRetry(); err != nil {
		return "", err
	}
	deviceID, _ := h.EnrollAndWaitForOnlineStatus()
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.TIMEOUT, true, func(context.Context) (bool, error) {
		device, err := h.GetDevice(deviceID)
		if err != nil {
			return false, err
		}
		return device.Status != nil && lo.FromPtr(device.Status.SystemInfo.ConfigResourcesSupported), nil
	})
	if err != nil {
		return "", fmt.Errorf("guest %s must report configResourcesSupported: %w", deviceID, err)
	}
	return deviceID, nil
}

// updateInstallationSource writes the installation source credential document —
// the source Secret on Helm deployments or the rootful host auth file on
// Quadlet deployments.
func updateInstallationSource(ctx context.Context, source seedSource, document []byte) error {
	if infra.IsQuadletEnvironment() {
		pullAuth, ok := setup.GetDefaultProviders().Infra.(infra.InstallationPullAuthProvider)
		if !ok {
			return errors.New("the deployment does not expose the installation pull-auth fixture")
		}
		return pullAuth.SetInstallationPullAuth(ctx, document)
	}
	return updateSeedSource(ctx, source, document)
}

// deleteInstallationSeeds removes every installation seed visible in the current
// organization so the next enabled startup must recreate them.
func deleteInstallationSeeds(h *e2e.Harness) error {
	seeds, err := installationSeeds(h)
	if err != nil {
		return err
	}
	for _, seed := range seeds {
		if err := h.DeleteRepository(lo.FromPtr(seed.Metadata.Name)); err != nil {
			return err
		}
	}
	return nil
}

// rotateSeedCredential replaces the seed's stored credential, preserving its delivery setting.
func rotateSeedCredential(h *e2e.Harness, seededRegistry, username, password string) error {
	seeds, err := installationSeeds(h)
	if err != nil {
		return err
	}
	seed, ok := seeds[seededRegistry]
	if !ok {
		return fmt.Errorf("installation seed for %s is absent", seededRegistry)
	}
	spec, err := seed.Spec.AsOciRepoSpec()
	if err != nil {
		return fmt.Errorf("decode installation seed spec: %w", err)
	}
	auth := &v1beta1.OciAuth{}
	if err := auth.FromDockerAuth(v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: username, Password: password}); err != nil {
		return fmt.Errorf("encode rotated credential: %w", err)
	}
	spec.OciAuth = auth
	newSpec := v1beta1.RepositorySpec{}
	if err := newSpec.FromOciRepoSpec(spec); err != nil {
		return fmt.Errorf("encode installation seed spec: %w", err)
	}
	seed.Spec = newSpec
	return replaceSeedRepository(h, seed)
}

// configureSeedLauncher overrides launcher selection for the active renderers and
// restores the original configuration on cleanup.
func configureSeedLauncher(ref string) error {
	providers := setup.GetDefaultProviders()
	services := []infra.ServiceName{infra.ServiceWorker}
	deltaRunning, err := providers.Lifecycle.IsRunning(infra.ServiceDeltaWorker)
	if err != nil {
		return err
	}
	if deltaRunning {
		services = append(services, infra.ServiceDeltaWorker)
	}
	originals := make(map[infra.ServiceName]string, len(services))
	for _, service := range services {
		original, err := providers.Infra.GetServiceConfig(service)
		if err != nil {
			return err
		}
		originals[service] = original
	}
	DeferCleanup(func() error {
		var restoreErr error
		for _, service := range services {
			restoreErr = errors.Join(restoreErr, providers.Infra.SetServiceConfig(service, "config.yaml", originals[service]))
		}
		for _, service := range services {
			restoreErr = errors.Join(restoreErr, restartSeedWorkerFor(service))
		}
		return restoreErr
	})
	for _, service := range services {
		var cfg map[string]any
		if err := yaml.Unmarshal([]byte(originals[service]), &cfg); err != nil {
			return fmt.Errorf("decode %s config: %w", service, err)
		}
		worker, ok := cfg["worker"].(map[string]any)
		if !ok {
			return fmt.Errorf("%s must have a worker configuration section", service)
		}
		vmRender, _ := worker["vmRender"].(map[string]any)
		if vmRender == nil {
			vmRender = map[string]any{}
			worker["vmRender"] = vmRender
		}
		vmRender["launcherImage"] = ref
		// The fixture registry must serve the launcher for every OS during the spec.
		delete(vmRender, "launcherImages")
		updated, err := yaml.Marshal(cfg)
		if err != nil {
			return err
		}
		if err := providers.Infra.SetServiceConfig(service, "config.yaml", string(updated)); err != nil {
			return err
		}
	}
	for _, service := range services {
		if err := restartSeedWorkerFor(service); err != nil {
			return err
		}
	}
	return nil
}

// restartSeedWorkerFor restarts the given service and waits for it to become ready.
func restartSeedWorkerFor(service infra.ServiceName) error {
	providers := setup.GetDefaultProviders()
	if err := providers.Lifecycle.Restart(service); err != nil {
		return err
	}
	return providers.Lifecycle.WaitForReady(service, util.DURATION_TIMEOUT)
}

// waitForOrganizationID returns the API organization backing the given namespace.
// Not-found responses are expected while the organization is being created;
// other errors fail the poll so the real API failure is not hidden.
func waitForOrganizationID(ctx context.Context, h *e2e.Harness, namespace string) (string, error) {
	var orgID string
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, util.POLLING, util.DURATION_TIMEOUT, true, func(context.Context) (bool, error) {
		id, err := h.GetOrganizationIDForNamespace(namespace)
		if err != nil {
			if isOrganizationNotFound(err) {
				return false, nil
			}
			lastErr = err
			return false, nil
		}
		orgID = id
		return true, nil
	})
	if err != nil {
		if lastErr != nil {
			return "", fmt.Errorf("wait for the organization for namespace %s: %w (last error: %v)", namespace, err, lastErr)
		}
		return "", fmt.Errorf("wait for the organization for namespace %s: %w", namespace, err)
	}
	return orgID, nil
}

// switchOrganization points the harness at the given organization and restores
// the admin context on cleanup.
func switchOrganization(h *e2e.Harness, orgID string) error {
	if err := h.SetCurrentOrganization(orgID); err != nil {
		return err
	}
	DeferCleanup(func() error {
		_, err := login.LoginToAPIWithToken(h)
		return err
	})
	return nil
}

// isOrganizationNotFound reports whether the error is the expected transient
// not-found response while the organization backing a namespace is created.
func isOrganizationNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no organization found")
}
