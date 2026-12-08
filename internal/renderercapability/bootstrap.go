package renderercapability

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/sirupsen/logrus"
)

// Environment variables the deployment sets for a renderer process. Both are
// written by the deployment manifests themselves, from the Kubernetes downward
// API, so neither is something an operator fills in.
const (
	podNameEnvVar      = "POD_NAME"
	podNamespaceEnvVar = "POD_NAMESPACE"
	// serviceAccountNamespaceFile is the namespace every pod is given by the
	// service account projection, used when the downward API is not wired.
	serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace" //nolint:gosec
)

// AdvertisedCapabilities are the tokens this build advertises.
//
// A build advertises a token because it contains the code behind it, so a
// backport or a downstream rebuild advertises it as truthfully as a release
// does. This is why the evidence is a token and not a version string.
func AdvertisedCapabilities() []string {
	return []string{CapabilityDeviceHasImageMode}
}

// NewMembershipSource builds the inventory source the configured deployment
// topology calls for.
//
// An unrecognized topology yields a source that never produces an inventory,
// so an environment this code cannot enumerate keeps gated capabilities off.
// The Kubernetes client is constructed by the caller so that a process which
// cannot build one still gets a working, closed, gate.
func NewMembershipSource(cfg config.RendererCapabilityConfig, newClient func() (k8sclient.K8SClient, error)) MembershipSource {
	switch cfg.ResolvedTopology() {
	case config.RendererTopologyKubernetes:
		if newClient == nil {
			return NewUnknownTopologySource("no Kubernetes client is available to list renderer pods")
		}
		client, err := newClient()
		if err != nil {
			return NewUnknownTopologySource(fmt.Sprintf("the Kubernetes client could not be created: %v", err))
		}
		namespaces, err := resolveNamespaces(cfg.Namespaces)
		if err != nil {
			return NewUnknownTopologySource(err.Error())
		}
		source, err := NewKubernetesSource(client, namespaces)
		if err != nil {
			return NewUnknownTopologySource(err.Error())
		}
		return source
	case config.RendererTopologySingleHost:
		roster, err := parseRoster(cfg.Roster)
		if err != nil {
			return NewUnknownTopologySource(err.Error())
		}
		source, err := NewSingleHostSource(roster)
		if err != nil {
			return NewUnknownTopologySource(err.Error())
		}
		return source
	default:
		return NewUnknownTopologySource(
			"the deployment topology is not set, so the set of running renderers cannot be established")
	}
}

func parseRoster(names []string) ([]Role, error) {
	if len(names) == 0 {
		// Every supported single-host deployment runs all four renderers, so
		// an unset roster means the default rather than an empty one. An
		// empty roster would otherwise satisfy every capability vacuously.
		return RendererRoles(), nil
	}
	roles := make([]Role, 0, len(names))
	for _, name := range names {
		role, err := ParseRole(name)
		if err != nil {
			return nil, fmt.Errorf("the single-host renderer roster is invalid: %w", err)
		}
		roles = append(roles, role)
	}
	return roles, nil
}

// resolveNamespaces returns the namespaces the renderer pods can be in.
//
// The deployment names them, because only the deployment knows whether it
// spread its services over more than one. Falling back to this pod's own
// namespace covers a single-namespace deployment, and is deliberately not
// combined with a configured list: a deployment that names its namespaces has
// already accounted for the one this pod is in.
func resolveNamespaces(configured []string) ([]string, error) {
	var namespaces []string
	for _, namespace := range configured {
		if trimmed := strings.TrimSpace(namespace); trimmed != "" {
			namespaces = append(namespaces, trimmed)
		}
	}
	if len(namespaces) > 0 {
		return namespaces, nil
	}
	if ns := strings.TrimSpace(os.Getenv(podNamespaceEnvVar)); ns != "" {
		return []string{ns}, nil
	}
	data, err := os.ReadFile(serviceAccountNamespaceFile)
	if err == nil {
		if ns := strings.TrimSpace(string(data)); ns != "" {
			return []string{ns}, nil
		}
	}
	return nil, fmt.Errorf("the namespaces holding the renderer pods could not be determined")
}

// ownNamespace is the namespace this process runs in, used to build the
// identity it reports under.
func ownNamespace() string {
	if ns := strings.TrimSpace(os.Getenv(podNamespaceEnvVar)); ns != "" {
		return ns
	}
	if data, err := os.ReadFile(serviceAccountNamespaceFile); err == nil {
		if ns := strings.TrimSpace(string(data)); ns != "" {
			return ns
		}
	}
	return ""
}

// InstanceIdentity is the identity this process reports under.
//
// It has to be the same identity the inventory lists the process by, or a
// report could never be matched to the process that wrote it. Under
// Kubernetes that is the pod name; on a single host it is the role, whose
// container name the runtime already keeps unique.
func InstanceIdentity(cfg config.RendererCapabilityConfig, role Role) string {
	if cfg.ResolvedTopology() == config.RendererTopologySingleHost {
		return SingleHostInstance(role)
	}
	name := strings.TrimSpace(os.Getenv(podNameEnvVar))
	if name == "" {
		// A pod's hostname is its name unless the pod overrides it, which the
		// renderer workloads do not.
		name = util.GetHostname()
	}
	return KubernetesInstance(ownNamespace(), name)
}

// NewGate builds the gate a renderer or the API uses to decide a capability.
//
// Any failure yields a closed gate rather than an error, so a process always
// has a usable gate and a misconfiguration withholds capabilities instead of
// granting them.
func NewGate(cfg config.RendererCapabilityConfig, kv kvstore.KVStore, newClient func() (k8sclient.K8SClient, error)) Gate {
	if cfg.PlannedDowngrade {
		return ClosedGate{
			Reason: "a planned downgrade has turned renderer capabilities off in the service configuration",
		}
	}
	store, err := NewStore(kv, cfg.ReportTTL())
	if err != nil {
		return ClosedGate{
			Reason: fmt.Sprintf("renderer support reports cannot be read: %v", err),
		}
	}
	gate, err := New(NewMembershipSource(cfg, newClient), store, Options{
		CacheTTL: cfg.ResolvedCacheTTL(),
	})
	if err != nil {
		return ClosedGate{
			Reason: fmt.Sprintf("the renderer capability gate could not be created: %v", err),
		}
	}
	return gate
}

// StartProcess gives one renderer process its gate and starts publishing its
// support report in the background until ctx ends.
//
// Every renderer calls this with its own role, so that the process both
// contributes the evidence it owns and reads the evidence as a whole. The
// returned gate is always usable: a process that cannot establish renderer
// support gets a closed one rather than an error, so a misconfiguration
// withholds gated capabilities instead of granting them.
func StartProcess(ctx context.Context, cfg *config.Config, kv kvstore.KVStore, role Role, log logrus.FieldLogger) Gate {
	settings := cfg.RendererCapabilitySettings()
	if reporter := NewProcessReporter(settings, kv, role, log); reporter != nil {
		go reporter.Run(ctx)
	}
	return NewGate(settings, kv, k8sclient.NewK8SClient)
}

// NewProcessReporter builds the reporter one renderer process runs, or returns
// nil when this process has no way to publish.
//
// A process that cannot publish is not an error: it simply stops counting as a
// supporting renderer, which keeps gated capabilities off.
func NewProcessReporter(cfg config.RendererCapabilityConfig, kv kvstore.KVStore, role Role, log logrus.FieldLogger) *Reporter {
	store, err := NewStore(kv, cfg.ReportTTL())
	if err != nil {
		log.Warnf("Not publishing renderer support reports: %v", err)
		return nil
	}
	reporter, err := NewReporter(store, Report{
		Role:         role,
		Instance:     InstanceIdentity(cfg, role),
		Capabilities: AdvertisedCapabilities(),
	}, cfg.ResolvedReportInterval(), log)
	if err != nil {
		log.Warnf("Not publishing renderer support reports: %v", err)
		return nil
	}
	return reporter
}
