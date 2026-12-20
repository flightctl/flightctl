package registryconfig

import (
	"fmt"
	"strings"

	"github.com/distribution/reference"
	"github.com/flightctl/flightctl/internal/domain"
)

// PullEndpoint returns the registry key used by both discovery and composition.
func PullEndpoint(need PullNeed) (string, error) {
	registry, _, err := parseNeed(need)
	return registry, err
}

func parseNeed(need PullNeed) (registry, path string, err error) {
	raw := need.Reference
	switch need.Consumer {
	case ConsumerContainer, ConsumerHelmImage, ConsumerOS:
		raw = strings.TrimPrefix(raw, "docker://")
	case ConsumerHelmChart:
		raw = strings.TrimPrefix(raw, "oci://")
		if !strings.Contains(raw, "/") {
			return "", "", fmt.Errorf("missing Helm chart path")
		}
	default:
		return "", "", fmt.Errorf("unsupported consumer")
	}
	if need.Destination == "" {
		return "", "", fmt.Errorf("missing destination")
	}
	named, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return "", "", &inputError{message: "invalid OCI reference", cause: err}
	}
	host := reference.Domain(named)
	if need.Consumer == ConsumerHelmChart {
		// Helm uses an explicit registry host, including single-label DNS names.
		host, _, _ = strings.Cut(raw, "/")
	}
	registry, err = normalizeRegistry(host)
	if err != nil {
		return "", "", fmt.Errorf("invalid OCI reference: %w", err)
	}
	if registry == "docker.io" && reference.Domain(named) != registry {
		// Canonical aliases also use Docker Hub's implicit library/ namespace.
		named, err = reference.ParseNormalizedNamed(registry + "/" + reference.Path(named))
		if err != nil {
			return "", "", &inputError{message: "invalid OCI reference", cause: err}
		}
	}
	path = reference.Path(named)
	if need.Consumer == ConsumerHelmChart && registry != reference.Domain(named) {
		// Docker normalization includes a single-label Helm host in the path.
		path = strings.TrimPrefix(path, host+"/")
	}
	return registry, path, nil
}

func normalizeRegistry(raw string) (string, error) {
	host := strings.ToLower(raw)
	if host == "" || strings.ContainsAny(host, "/@?#") {
		return "", fmt.Errorf("invalid registry")
	}
	switch host {
	case "registry-1.docker.io", "index.docker.io":
		return "docker.io", nil
	}
	// Repository endpoints are explicit, including single-label DNS names.
	if _, err := reference.Parse(host + "/flightctl-scope"); err != nil {
		return "", &inputError{message: "invalid registry", cause: err}
	}
	if !strings.ContainsAny(host, ".:") && host != "localhost" {
		return host, nil
	}
	named, err := reference.ParseNormalizedNamed(host + "/flightctl-scope")
	if err != nil {
		return "", &inputError{message: "invalid registry", cause: err}
	}
	return reference.Domain(named), nil
}

// RepositoryScopeLocation returns the authored registry and optional path for an OCI scope.
func RepositoryScopeLocation(spec domain.OciRepoSpec) (string, error) {
	if _, _, err := repositoryScope(spec); err != nil {
		return "", err
	}
	for _, path := range []*string{spec.Namespace, spec.Repository} {
		if path != nil && *path != "" {
			return spec.Registry + "/" + *path, nil
		}
	}
	return spec.Registry, nil
}

// RepositoryScopeEndpoint returns the normalized registry key for an authored scope.
func RepositoryScopeEndpoint(location string) (string, error) {
	host, path, hasPath := strings.Cut(location, "/")
	registry, err := normalizeRegistry(host)
	if err != nil {
		return "", fmt.Errorf("normalize registry: %w", err)
	}
	if hasPath {
		if path == "" {
			return "", fmt.Errorf("invalid scope")
		}
		// Events carry only the location. Validate the path without adding a namespace suffix.
		if _, err := parseScopePath(registry, path, false); err != nil {
			return "", err
		}
	}
	return registry, nil
}

func repositoryScope(spec domain.OciRepoSpec) (registry, scope string, err error) {
	registry, err = normalizeRegistry(spec.Registry)
	if err != nil {
		return "", "", fmt.Errorf("normalize registry: %w", err)
	}
	namespace, repository := "", ""
	if spec.Namespace != nil {
		namespace = *spec.Namespace
	}
	if spec.Repository != nil {
		repository = *spec.Repository
	}
	if namespace != "" && repository != "" {
		return "", "", fmt.Errorf("conflicting scope fields")
	}
	path := repository
	if namespace != "" {
		path = namespace
	}
	if path == "" {
		return registry, "", nil
	}
	scope, err = parseScopePath(registry, path, namespace != "")
	if err != nil {
		return "", "", err
	}
	if registry == "docker.io" && namespace == "" {
		normalized, err := reference.ParseNormalizedNamed(registry + "/" + path)
		if err != nil {
			return "", "", &inputError{message: "invalid scope", cause: err}
		}
		scope = reference.Path(normalized)
	}
	return registry, scope, nil
}

func parseScopePath(registry, path string, namespace bool) (string, error) {
	if strings.Trim(path, "/") != path || strings.ContainsAny(path, ":@") {
		return "", fmt.Errorf("invalid scope")
	}
	// The suffix validates a namespace as a prefix, without adding Docker Hub's library/.
	const suffix = "/flightctl-scope"
	raw := registry + "/" + path
	if namespace {
		raw += suffix
	}
	parsed, err := reference.Parse(raw)
	if err != nil {
		return "", &inputError{message: "invalid scope", cause: err}
	}
	named, ok := parsed.(reference.Named)
	if !ok {
		return "", fmt.Errorf("invalid scope")
	}
	scope := reference.Path(named)
	if namespace {
		scope = strings.TrimSuffix(scope, suffix)
	}
	return scope, nil
}
