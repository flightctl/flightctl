package flightctl_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const hostnameBaseDomain = "rhem.example.com"

var (
	hostnameRouteMode = []string{
		"--set-string", "global.enableOpenShiftExtensions=true",
		"--set-string", "global.exposeServicesMethod=route",
		"--api-versions", "route.openshift.io/v1",
	}
	hostnameGatewayMode = []string{
		"--set-string", "global.enableOpenShiftExtensions=false",
		"--set-string", "global.exposeServicesMethod=gateway",
		"--api-versions", "gateway.networking.k8s.io/v1",
	}
)

// hostnameChart renders the chart with a base domain that has a leading
// application label, which is the layout a single-level wildcard certificate
// does not cover.
func hostnameChart(t *testing.T, args ...string) (string, error) {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	command := []string{"template", "flightctl", filepath.Dir(file),
		"--namespace", "flightctl",
		"--kube-version", "1.32.0",
		"--disable-openapi-validation",
		"--set-string", "global.auth.type=none",
		"--set-string", "global.generateCertificates=builtin",
		"--set-string", "global.baseDomain=" + hostnameBaseDomain,
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	output, err := exec.CommandContext(ctx, "helm", append(command, args...)...).CombinedOutput()
	return string(output), err
}

// routeHosts returns the hostname of every generated Route, keyed by the Route
// name, for the given separator between the component prefix and the base
// domain.
func routeHosts(separator string) map[string]string {
	host := func(prefix string) string { return prefix + separator + hostnameBaseDomain }
	return map[string]string{
		"flightctl-api":                 host("api"),
		"flightctl-agent-api":           host("agent-api"),
		"flightctl-ui":                  host("ui"),
		"flightctl-cli-artifacts-route": host("cli-artifacts"),
		"flightctl-telemetry":           host("telemetry"),
		"flightctl-alertmanager-proxy":  host("alertmanager-proxy"),
		"flightctl-imagebuilder-api":    host("imagebuilder-api"),
		"flightctl-remote-access":       host("remote-access"),
		"flightctl-remote-access-agent": host("agent-remote-access"),
	}
}

func withHosts(separator string, overrides map[string]string) map[string]string {
	hosts := routeHosts(separator)
	for name, host := range overrides {
		hosts[name] = host
	}
	return hosts
}

func TestRouteHostnames(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		expected map[string]string
	}{
		{
			name:     "When no hostname is customized it should keep the dot-separated hostnames",
			expected: routeHosts("."),
		},
		{
			name:     "When the separator is a hyphen it should generate single-level hostnames",
			args:     []string{"--set-string", "global.hostnames.separator=-"},
			expected: routeHosts("-"),
		},
		{
			name: "When a prefix is customized it should only change that hostname",
			args: []string{"--set-string", "global.hostnames.prefixes.ui=console"},
			expected: withHosts(".", map[string]string{
				"flightctl-ui": "console." + hostnameBaseDomain,
			}),
		},
		{
			name: "When a prefix is empty it should keep the default prefix",
			args: []string{"--set-string", "global.hostnames.prefixes.ui="},
			expected: withHosts(".", map[string]string{
				"flightctl-ui": "ui." + hostnameBaseDomain,
			}),
		},
		{
			name: "When a hostname is overridden it should use it verbatim",
			args: []string{"--set-string", "global.hostnames.overrides.ui=console.example.com"},
			expected: withHosts(".", map[string]string{
				"flightctl-ui": "console.example.com",
			}),
		},
		{
			name: "When a hostname is overridden it should win over the prefix and the separator",
			args: []string{
				"--set-string", "global.hostnames.separator=-",
				"--set-string", "global.hostnames.prefixes.telemetry=metrics",
				"--set-string", "global.hostnames.overrides.telemetry=telemetry.example.com",
			},
			expected: withHosts("-", map[string]string{
				"flightctl-telemetry": "telemetry.example.com",
			}),
		},
		{
			name: "When every derived hostname is customized consistently it should use all of them",
			args: []string{
				"--set-string", "global.hostnames.separator=-",
				"--set-string", "global.hostnames.prefixes.ui=console",
				"--set-string", "global.hostnames.prefixes.cliArtifacts=cli",
			},
			expected: withHosts("-", map[string]string{
				"flightctl-ui":                  "console-" + hostnameBaseDomain,
				"flightctl-cli-artifacts-route": "cli-" + hostnameBaseDomain,
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := hostnameChart(t, append(append([]string{}, hostnameRouteMode...), tc.args...)...)
			require.NoError(t, err, output)
			docs := catalogDocuments(t, output)
			for name, host := range tc.expected {
				route := docs["Route/"+name]
				require.NotNil(t, route, name)
				require.Equal(t, host, route["spec"].(map[string]any)["host"], name)
			}
		})
	}
}

func TestHostnamesInServiceConfiguration(t *testing.T) {
	output, err := hostnameChart(t, append(append([]string{}, hostnameRouteMode...),
		"--set-string", "global.hostnames.separator=-")...)
	require.NoError(t, err, output)
	docs := catalogDocuments(t, output)

	apiService := runtimeConfig(t, docs, "ConfigMap/flightctl-api-config")["service"].(map[string]any)
	require.Equal(t, "https://api-"+hostnameBaseDomain+"/", apiService["baseUrl"])
	require.Equal(t, "https://agent-api-"+hostnameBaseDomain+"/", apiService["baseAgentEndpointUrl"])
	require.Equal(t, "https://ui-"+hostnameBaseDomain, apiService["baseUIUrl"])

	workerService := runtimeConfig(t, docs, "ConfigMap/flightctl-imagebuilder-worker-config")["service"].(map[string]any)
	require.Equal(t, "https://agent-api-"+hostnameBaseDomain+"/", workerService["baseAgentEndpointUrl"])

	uiConfig := docs["ConfigMap/flightctl-ui"]["data"].(map[string]any)
	require.Equal(t, "https://ui-"+hostnameBaseDomain, uiConfig["BASE_UI_URL"])
	require.Equal(t, "https://api-"+hostnameBaseDomain, uiConfig["FLIGHTCTL_SERVER_EXTERNAL"])

	cliArtifacts := podSpec(docs["Deployment/flightctl-cli-artifacts"])
	env := namedEntry(namedEntry(cliArtifacts["containers"], "flightctl-cli-artifacts")["env"], "CLI_ARTIFACTS_BASE_URL")
	require.NotNil(t, env)
	require.Equal(t, "https://cli-artifacts-"+hostnameBaseDomain, env["value"])
}

func TestHostnamesInCertificateSans(t *testing.T) {
	output, err := hostnameChart(t, append(append([]string{}, hostnameRouteMode...),
		"--set-string", "global.hostnames.separator=-")...)
	require.NoError(t, err, output)
	docs := catalogDocuments(t, output)

	generator := namedEntry(podSpec(docs["Job/flightctl-cert-generator-1"])["containers"], "cert-generator")
	require.NotNil(t, generator)
	command := generator["command"]
	for flag, expected := range map[string][]string{
		"--api-san":                {"api-" + hostnameBaseDomain, "agent-api-" + hostnameBaseDomain},
		"--ui-san":                 {"ui-" + hostnameBaseDomain},
		"--cli-artifacts-san":      {"cli-artifacts-" + hostnameBaseDomain},
		"--telemetry-san":          {"telemetry-" + hostnameBaseDomain},
		"--alertmanager-proxy-san": {"alertmanager-proxy-" + hostnameBaseDomain},
		"--imagebuilder-api-san":   {"imagebuilder-api-" + hostnameBaseDomain},
		"--remote-access-san":      {"remote-access-" + hostnameBaseDomain, "agent-remote-access-" + hostnameBaseDomain},
	} {
		values := flagValues(command, flag)
		for _, host := range expected {
			require.Contains(t, values, host, flag)
		}
	}
}

func TestHostnamesInCertManagerCertificates(t *testing.T) {
	output, err := hostnameChart(t, append(append([]string{}, hostnameRouteMode...),
		"--set-string", "global.generateCertificates=cert-manager",
		"--api-versions", "cert-manager.io/v1/Certificate",
		"--set-string", "global.hostnames.separator=-")...)
	require.NoError(t, err, output)
	docs := catalogDocuments(t, output)

	for name, host := range map[string]string{
		"Certificate/flightctl-api-server-tls":              "api-" + hostnameBaseDomain,
		"Certificate/flightctl-ui-server-tls":               "ui-" + hostnameBaseDomain,
		"Certificate/flightctl-remote-access-server-tls":    "remote-access-" + hostnameBaseDomain,
		"Certificate/flightctl-imagebuilder-api-server-tls": "imagebuilder-api-" + hostnameBaseDomain,
	} {
		certificate := docs[name]
		require.NotNil(t, certificate, name)
		require.Contains(t, certificate["spec"].(map[string]any)["dnsNames"], host, name)
	}
}

func TestApiDerivedSansFollowTheApiBasePath(t *testing.T) {
	// One host serving every service under its own path must not grow sibling
	// hostnames in the certificates: the CLI keeps the host and uses a path,
	// so a remote-access.<domain> SAN would name a host nobody connects to.
	output, err := hostnameChart(t,
		"--set-string", "global.enableOpenShiftExtensions=false",
		"--set-string", "global.exposeServicesMethod=none",
		"--set-string", "global.apiUrl=https://api-rhem.example.com/_/flightctl")
	require.NoError(t, err, output)
	docs := catalogDocuments(t, output)

	command := namedEntry(podSpec(docs["Job/flightctl-cert-generator-1"])["containers"], "cert-generator")["command"]
	for flag, host := range map[string]string{
		"--remote-access-san":    "remote-access-rhem.example.com",
		"--imagebuilder-api-san": "imagebuilder-api-rhem.example.com",
	} {
		require.NotContains(t, flagValues(command, flag), host,
			"%s must not name a sibling host the CLI never derives from a base-path API URL", flag)
		require.Contains(t, flagValues(command, flag), "api-rhem.example.com",
			"%s should cover the host the CLI actually connects to", flag)
	}
}

func TestHostnamesInOidcRedirectUris(t *testing.T) {
	output, err := hostnameChart(t, append(append([]string{}, hostnameRouteMode...),
		"--set-string", "global.hostnames.separator=-",
		"--api-versions", "oauth.openshift.io/v1",
		"--set-string", "global.auth.type=openshift",
		"--set-string", "global.auth.openshift.authorizationUrl=https://oauth.example.com/oauth/authorize",
		"--set-string", "global.auth.openshift.tokenUrl=https://oauth.example.com/oauth/token",
		"--set-string", "global.auth.openshift.clientSecret=secret")...)
	require.NoError(t, err, output)
	docs := catalogDocuments(t, output)

	client := docs["OAuthClient/flightctl-flightctl"]
	require.NotNil(t, client)
	require.Contains(t, client["redirectURIs"], "https://ui-"+hostnameBaseDomain+"/callback")
}

func TestGatewayHostnames(t *testing.T) {
	type listener struct{ name, hostname string }
	for _, tc := range []struct {
		name      string
		args      []string
		listeners []listener
		sections  map[string]string
	}{
		{
			name: "When no hostname is customized it should keep one wildcard passthrough listener",
			listeners: []listener{
				{"ui", "ui." + hostnameBaseDomain},
				{"cli-artifacts", "cli-artifacts." + hostnameBaseDomain},
				{"api", "*." + hostnameBaseDomain},
			},
			sections: map[string]string{
				"flightctl-api-route":                 "api",
				"flightctl-api-route-agent":           "api",
				"flightctl-remote-access-route":       "api",
				"flightctl-remote-access-route-agent": "api",
			},
		},
		{
			name: "When a wildcard cannot cover the hostnames it should give each one its own listener",
			args: []string{"--set-string", "global.hostnames.separator=-"},
			listeners: []listener{
				{"ui", "ui-" + hostnameBaseDomain},
				{"cli-artifacts", "cli-artifacts-" + hostnameBaseDomain},
				{"api", "api-" + hostnameBaseDomain},
				{"agent-api", "agent-api-" + hostnameBaseDomain},
				{"remote-access", "remote-access-" + hostnameBaseDomain},
				{"agent-remote-access", "agent-remote-access-" + hostnameBaseDomain},
			},
			sections: map[string]string{
				"flightctl-api-route":                 "api",
				"flightctl-api-route-agent":           "agent-api",
				"flightctl-remote-access-route":       "remote-access",
				"flightctl-remote-access-route-agent": "agent-remote-access",
			},
		},
		{
			name: "When remote access is disabled it should omit its listeners",
			args: []string{"--set-string", "global.hostnames.separator=-", "--set", "remoteAccess.enabled=false"},
			listeners: []listener{
				{"ui", "ui-" + hostnameBaseDomain},
				{"cli-artifacts", "cli-artifacts-" + hostnameBaseDomain},
				{"api", "api-" + hostnameBaseDomain},
				{"agent-api", "agent-api-" + hostnameBaseDomain},
			},
			sections: map[string]string{
				"flightctl-api-route":       "api",
				"flightctl-api-route-agent": "agent-api",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := hostnameChart(t, append(append([]string{}, hostnameGatewayMode...), tc.args...)...)
			require.NoError(t, err, output)
			docs := catalogDocuments(t, output)

			gateway := docs["Gateway/flightctl-gateway"]
			require.NotNil(t, gateway)
			var got []listener
			for _, entry := range gateway["spec"].(map[string]any)["listeners"].([]any) {
				value := entry.(map[string]any)
				got = append(got, listener{value["name"].(string), value["hostname"].(string)})
			}
			require.Equal(t, tc.listeners, got)

			for name, section := range tc.sections {
				route := docs["TLSRoute/"+name]
				require.NotNil(t, route, name)
				parents := route["spec"].(map[string]any)["parentRefs"].([]any)
				require.Equal(t, section, parents[0].(map[string]any)["sectionName"], name)
			}
		})
	}
}

func TestHostnameValidation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		expected string
	}{
		{
			name:     "When the API prefix breaks the client derivation it should reject",
			args:     []string{"--set-string", "global.hostnames.prefixes.api=edge-api"},
			expected: `the api hostname "edge-api.rhem.example.com" has to start with "api." or "api-"`,
		},
		{
			name:     "When the API hostname is overridden without the api prefix it should reject",
			args:     []string{"--set-string", "global.hostnames.overrides.api=edge.example.com"},
			expected: `the api hostname "edge.example.com" has to start with "api." or "api-"`,
		},
		{
			name:     "When the agent API prefix breaks the client derivation it should reject",
			args:     []string{"--set-string", "global.hostnames.prefixes.agentApi=devices"},
			expected: `the agentApi hostname "devices.rhem.example.com" has to start with "agent-api."`,
		},
		{
			name:     "When the remote access hostname is not the derived one it should reject",
			args:     []string{"--set-string", "global.hostnames.prefixes.remoteAccess=ra"},
			expected: `Set global.hostnames.overrides.remoteAccess to "remote-access.rhem.example.com"`,
		},
		{
			name:     "When the image builder hostname is not the derived one it should reject",
			args:     []string{"--set-string", "global.hostnames.overrides.imagebuilderApi=builder.example.com"},
			expected: `Set global.hostnames.overrides.imagebuilderApi to "imagebuilder-api.rhem.example.com"`,
		},
		{
			name: "When the separator is a hyphen the derived hostnames should stay consistent",
			args: []string{"--set-string", "global.hostnames.separator=-"},
		},
		{
			name: "When the API hostname is customized and the derived components are disabled it should accept",
			args: []string{
				"--set-string", "global.hostnames.overrides.api=edge.example.com",
				"--set", "remoteAccess.enabled=false",
				"--set", "imageBuilderApi.enabled=false",
			},
		},
		{
			name: "When only hostnames nothing is derived from are customized it should accept",
			args: []string{
				"--set-string", "global.hostnames.overrides.ui=console.example.com",
				"--set-string", "global.hostnames.overrides.telemetry=metrics.example.com",
				"--set-string", "global.hostnames.overrides.cliArtifacts=cli.example.com",
				"--set-string", "global.hostnames.overrides.alertmanagerProxy=alerts.example.com",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := hostnameChart(t, append(append([]string{}, hostnameRouteMode...), tc.args...)...)
			if tc.expected == "" {
				require.NoError(t, err, output)
				return
			}
			require.Error(t, err, output)
			require.Contains(t, output, tc.expected)
		})
	}
}

func TestHostnameValidationSkippedWithoutGeneratedRoutes(t *testing.T) {
	// With an external ingress the chart generates no routes, so the operator
	// owns the hostnames and the derivation of the client endpoints.
	output, err := hostnameChart(t,
		"--set-string", "global.enableOpenShiftExtensions=false",
		"--set-string", "global.exposeServicesMethod=none",
		"--set-string", "global.hostnames.overrides.api=edge.example.com")
	require.NoError(t, err, output)
}

func TestHostnameInvalidValues(t *testing.T) {
	for _, setting := range []string{
		"global.hostnames.separator=_",
		"global.hostnames.separator=..",
		"global.hostnames.prefixes.unknown=value",
		"global.hostnames.prefixes.ui=console.edge",
		"global.hostnames.prefixes.ui=-console",
		"global.hostnames.prefixes.ui=Console",
		"global.hostnames.overrides.unknown=value",
		"global.hostnames.overrides.ui=Console.example.com",
		"global.hostnames.overrides.ui=console..example.com",
		"global.hostnames.overrides.ui=https://console.example.com",
	} {
		t.Run("When "+setting+" it should reject", func(t *testing.T) {
			output, err := hostnameChart(t, append(append([]string{}, hostnameRouteMode...), "--set-string", setting)...)
			require.Error(t, err, output)
			require.Contains(t, output, "hostnames")
		})
	}
}
