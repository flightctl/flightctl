package registry_seed_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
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
		return seedSource{}, errors.New("the worker config has no installation seed Secret source")
	}
	return seedSource{Namespace: ref.Namespace, Name: ref.Name, Key: ref.Key}, nil
}

// requireSeedSource skips the spec when the deployment has no installation seed source.
func requireSeedSource() seedSource {
	source, err := readSeedSource()
	if err != nil {
		Skip(fmt.Sprintf("%v (deploy with registryCredentials.seed enabled; see the suite README)", err))
	}
	return source
}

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
				continue
			}
			if subject.Name != "flightctl-api" || subject.Namespace != releaseNamespace {
				continue
			}
			roleRules, err := rbac.GetRolePolicyRules(ctx, source.Namespace, binding.RoleName)
			if err != nil {
				return fmt.Errorf("read role %s bound to the API service account: %w", binding.RoleName, err)
			}
			if secretsRuleCovers(roleRules, source.Name) {
				return fmt.Errorf("the API service account must not access the source Secret through role %s", binding.RoleName)
			}
		}
	}
	if !workerBound {
		return fmt.Errorf("the worker service account is not bound to the installation seed role %s", roleName)
	}
	return nil
}

// secretsRuleCovers reports whether any rule grants access to the named Secret.
func secretsRuleCovers(rules []infra.RolePolicyRule, secretName string) bool {
	for _, rule := range rules {
		for _, resource := range rule.Resources {
			if resource != "secrets" {
				continue
			}
			if len(rule.ResourceNames) == 0 {
				return true
			}
			for _, name := range rule.ResourceNames {
				if name == secretName {
					return true
				}
			}
		}
	}
	return false
}
