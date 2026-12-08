package main

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// rendererConfigMaps are the ConfigMaps of the services that parse or render
// fleet templates. Each has to carry the renderer capability configuration,
// or that service would decide on an inventory the others never report into.
var rendererConfigMaps = map[string]string{
	"flightctl-api":          "flightctl-api-config",
	"flightctl-worker":       "flightctl-worker-config",
	"flightctl-periodic":     "flightctl-periodic-config",
	"flightctl-delta-worker": "flightctl-delta-worker-config",
}

type renderedRendererCapability struct {
	RendererCapability struct {
		Topology         string   `yaml:"topology"`
		Namespaces       []string `yaml:"namespaces"`
		ReportInterval   string   `yaml:"reportInterval"`
		CacheTTL         string   `yaml:"cacheTTL"`
		PlannedDowngrade bool     `yaml:"plannedDowngrade"`
	} `yaml:"rendererCapability"`
}

// TestRendererCapabilityHelmRendering exercises the real chart on the
// Kubernetes deployment path: every renderer must be told how to enumerate
// the running renderers, and must be given the identity it reports under.
func TestRendererCapabilityHelmRendering(t *testing.T) {
	helmPath, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed; make lint-helm runs the chart rendering checks")
	}
	chartDir := rendererCapabilityChartDir(t)

	t.Run("When the chart is rendered with defaults it should configure every renderer", func(t *testing.T) {
		resources := renderChart(t, helmPath, chartDir, "", false)

		for service, configMap := range rendererConfigMaps {
			rendered := decodeRendererCapability(t, resources, configMap)
			if rendered.RendererCapability.Topology != "kubernetes" {
				t.Fatalf("%s topology = %q, want %q", service, rendered.RendererCapability.Topology, "kubernetes")
			}
			if len(rendered.RendererCapability.Namespaces) == 0 {
				t.Fatalf("%s has no namespace to list renderer pods in", service)
			}
			if rendered.RendererCapability.PlannedDowngrade {
				t.Fatalf("%s withholds capabilities on an ordinary install", service)
			}
		}
	})

	t.Run("When a planned downgrade is set it should render for every renderer", func(t *testing.T) {
		values := writeHelmValues(t, "rendererCapability:\n  plannedDowngrade: true\n")
		resources := renderChart(t, helmPath, chartDir, values, false)

		for service, configMap := range rendererConfigMaps {
			rendered := decodeRendererCapability(t, resources, configMap)
			if !rendered.RendererCapability.PlannedDowngrade {
				t.Fatalf("%s did not render the planned downgrade", service)
			}
		}
	})

	t.Run("When the chart is rendered it should grant namespace-scoped pod reads", func(t *testing.T) {
		resources := renderChart(t, helmPath, chartDir, "", false)

		var foundRole, foundBinding bool
		for _, resource := range resources {
			if resource.Metadata.Name != "flightctl-renderer-inventory" {
				continue
			}
			switch resource.Kind {
			case "Role":
				foundRole = true
			case "RoleBinding":
				foundBinding = true
			case "ClusterRole", "ClusterRoleBinding":
				t.Fatalf("the renderer inventory grant must stay namespace-scoped, got %s", resource.Kind)
			}
		}
		if !foundRole || !foundBinding {
			t.Fatalf("renderer inventory Role=%v RoleBinding=%v, want both", foundRole, foundBinding)
		}
	})

}

func rendererCapabilityChartDir(t *testing.T) string {
	t.Helper()
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not locate chart test source")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(sourceFile), "../../flightctl"))
}

func decodeRendererCapability(t *testing.T, resources []helmManifestResource, configMapName string) renderedRendererCapability {
	t.Helper()
	for _, resource := range resources {
		if resource.Kind != "ConfigMap" || resource.Metadata.Name != configMapName {
			continue
		}
		var rendered renderedRendererCapability
		if err := yaml.Unmarshal([]byte(resource.Data["config.yaml"]), &rendered); err != nil {
			t.Fatalf("decode %s config.yaml: %v", configMapName, err)
		}
		return rendered
	}
	t.Fatalf("%s was not rendered", configMapName)
	return renderedRendererCapability{}
}

// TestRendererIdentityEnvIsPresentInTheManifest checks the downward API
// wiring. The gate matches pods to reports by pod name, so a renderer that
// does not know its own pod name would publish under an identity the
// inventory never lists. The manifest text is read directly because the
// shared manifest struct used by these tests does not model container
// environment.
func TestRendererIdentityEnvIsPresentInTheManifest(t *testing.T) {
	helmPath, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed; make lint-helm runs the chart rendering checks")
	}
	chartDir := rendererCapabilityChartDir(t)

	args := []string{
		"template", "flightctl", chartDir, "--namespace", "runtime",
		"--values", filepath.Join(chartDir, "lint-values.yaml"),
	}
	output, err := exec.Command(helmPath, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm %s failed: %v\n%s", strings.Join(args, " "), err, output)
	}

	manifest := string(output)
	for _, fieldPath := range []string{"metadata.name", "metadata.namespace"} {
		if !strings.Contains(manifest, fieldPath) {
			t.Fatalf("the rendered manifest does not reference the downward API field %s", fieldPath)
		}
	}
	// Counted with the trailing newline so that POD_NAME does not also match
	// POD_NAMESPACE.
	for _, variable := range []string{"name: POD_NAME\n", "name: POD_NAMESPACE\n"} {
		if got := strings.Count(manifest, variable); got < len(rendererConfigMaps) {
			t.Fatalf("%q is wired for %d containers, want at least %d",
				strings.TrimSpace(variable), got, len(rendererConfigMaps))
		}
	}
}

// TestRendererCapabilitySpansTheInternalNamespace covers the chart option
// that moves the worker, periodic and delta-worker services into a separate
// namespace while the API stays in the release namespace. Every renderer has
// to list both, or an older API would sit in a namespace the inventory never
// looks at and the gate would open with it still running. The pod read has
// to be granted in both namespaces too, to each service account where it
// actually lives.
func TestRendererCapabilitySpansTheInternalNamespace(t *testing.T) {
	helmPath, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed; make lint-helm runs the chart rendering checks")
	}
	chartDir := rendererCapabilityChartDir(t)

	values := writeHelmValues(t, "global:\n  internalNamespace: fctl-internal\n")
	resources := renderChart(t, helmPath, chartDir, values, false)

	for service, configMap := range rendererConfigMaps {
		got := decodeRendererCapability(t, resources, configMap).RendererCapability.Namespaces
		want := map[string]bool{"runtime": false, "fctl-internal": false}
		for _, namespace := range got {
			if _, known := want[namespace]; !known {
				t.Fatalf("%s lists unexpected namespace %q", service, namespace)
			}
			want[namespace] = true
		}
		for namespace, seen := range want {
			if !seen {
				t.Fatalf("%s does not list namespace %q, so a renderer there would be invisible", service, namespace)
			}
		}
	}

	bindings := map[string][]string{}
	roles := map[string]bool{}
	for _, resource := range resources {
		if resource.Metadata.Name != "flightctl-renderer-inventory" {
			continue
		}
		switch resource.Kind {
		case "Role":
			roles[resource.Metadata.Namespace] = true
		case "RoleBinding":
			bindings[resource.Metadata.Namespace] = nil
		case "ClusterRole", "ClusterRoleBinding":
			t.Fatalf("the renderer inventory grant must stay namespace-scoped, got %s", resource.Kind)
		}
	}
	for _, namespace := range []string{"runtime", "fctl-internal"} {
		if !roles[namespace] {
			t.Fatalf("no renderer inventory Role in namespace %q", namespace)
		}
		if _, ok := bindings[namespace]; !ok {
			t.Fatalf("no renderer inventory RoleBinding in namespace %q", namespace)
		}
	}
}
