package main

import (
	"context"
	"fmt"
	"os"

	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/sirupsen/logrus"
)

const usage = `Usage: aux-service <command> <service>...
  commands: start, stop,
            prepare (start before Flight Control is deployed; run start or connect afterwards),
            connect (make Flight Control use a registry that prepare started; only for registry)
       aux-service preload <bundle>
            (add the layers of an OCI bundle to the registry before the bundle with the images arrives)
  services: all, registry, git-server, prometheus, tracing, keycloak, trustify, model-registry`

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(1)
	}

	command := os.Args[1]
	if command == "preload" {
		if err := auxiliary.PreloadRegistry(context.Background(), os.Args[2]); err != nil {
			logrus.Fatalf("Failed to preload the registry: %v", err)
		}
		return
	}
	services, err := parseServices(os.Args[2:])
	if err != nil {
		logrus.Fatal(err)
	}

	switch command {
	case "start":
		runStart(services)
	case "prepare":
		runPrepare(services)
	case "connect":
		runConnect(services)
	case "stop":
		runStop(services)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n%s\n", command, usage)
		os.Exit(1)
	}
}

func runStart(services []auxiliary.Service) {
	ctx := context.Background()

	// Tracing uses TracingProvider (starts aux + configures flightctl).
	if onlyTracing(services) {
		runStartTracing(ctx)
		return
	}

	// If "all", start non-tracing aux then tracing via provider.
	if containsService(services, auxiliary.ServiceTracing) {
		others := withoutService(services, auxiliary.ServiceTracing)
		if len(others) > 0 {
			svcs, err := auxiliary.StartServices(ctx, others)
			if err != nil {
				logrus.Fatalf("Failed to start services: %v", err)
			}
			printServiceURLs(svcs)
		}
		runStartTracing(ctx)
		return
	}

	svcs, err := auxiliary.StartServices(ctx, services)
	if err != nil {
		logrus.Fatalf("Failed to start services: %v", err)
	}
	printServiceURLs(svcs)
}

func runPrepare(services []auxiliary.Service) {
	if containsService(services, auxiliary.ServiceTracing) {
		logrus.Fatal("Tracing configures Flight Control and cannot be prepared before it is deployed")
	}
	svcs, err := auxiliary.PrepareServices(context.Background(), services)
	if err != nil {
		logrus.Fatalf("Failed to prepare services: %v", err)
	}
	printServiceURLs(svcs)
}

func runConnect(services []auxiliary.Service) {
	if len(services) != 1 || services[0] != auxiliary.ServiceRegistry {
		logrus.Fatal("Only the registry is connected to Flight Control")
	}
	registry, err := auxiliary.ConnectRegistry(context.Background())
	if err != nil {
		logrus.Fatalf("Failed to connect the registry: %v", err)
	}
	fmt.Printf("registry: %s\n", registry.URL)
}

func runStartTracing(ctx context.Context) {
	providers, err := setup.NewProvidersForEnvironment(nil)
	if err != nil {
		logrus.Fatalf("Could not create providers: %v", err)
	}
	provider := infra.NewTracingProvider(providers.Infra, providers.Lifecycle)
	svcs, err := provider.StartTracing(ctx)
	if err != nil {
		logrus.Fatalf("Failed to start tracing: %v", err)
	}
	if svcs.Jaeger != nil {
		fmt.Printf("jaeger: %s\n", svcs.Jaeger.URL)
		fmt.Printf("jaeger-otlp: %s\n", svcs.Jaeger.OTLPEndpoint)
	}
}

func runStop(services []auxiliary.Service) {
	// Tracing uses TracingProvider (reconfigures flightctl then stops aux).
	if onlyTracing(services) {
		runStopTracing()
		return
	}

	if containsService(services, auxiliary.ServiceTracing) {
		runStopTracing()
		services = withoutService(services, auxiliary.ServiceTracing)
		if len(services) == 0 {
			fmt.Println("Stopped aux services")
			return
		}
	}

	if err := auxiliary.StopServices(services); err != nil {
		logrus.Fatalf("Failed to stop services: %v", err)
	}
	fmt.Println("Stopped aux services")
}

func runStopTracing() {
	providers, err := setup.NewProvidersForEnvironment(nil)
	if err != nil {
		logrus.Fatalf("Could not create providers: %v", err)
	}
	provider := infra.NewTracingProvider(providers.Infra, providers.Lifecycle)
	if err := provider.StopTracing(); err != nil {
		logrus.Fatalf("Failed to stop tracing: %v", err)
	}
}

func printServiceURLs(svcs *auxiliary.Services) {
	if svcs.Registry != nil {
		fmt.Printf("registry: %s\n", svcs.Registry.URL)
	}
	if svcs.GitServer != nil {
		fmt.Printf("git-server: %s\n", svcs.GitServer.URL)
	}
	if svcs.Prometheus != nil {
		fmt.Printf("prometheus: %s\n", svcs.Prometheus.URL)
	}
	if svcs.Keycloak != nil {
		fmt.Printf("keycloak: %s\n", svcs.Keycloak.URL)
	}
	if svcs.Trustify != nil {
		fmt.Printf("trustify: %s\n", svcs.Trustify.URL)
	}
	if svcs.ModelRegistry != nil {
		fmt.Printf("model-registry: %s\n", svcs.ModelRegistry.URL)
	}
}

func onlyTracing(services []auxiliary.Service) bool {
	return len(services) == 1 && services[0] == auxiliary.ServiceTracing
}

func containsService(services []auxiliary.Service, name auxiliary.Service) bool {
	for _, s := range services {
		if s == name {
			return true
		}
	}
	return false
}

func withoutService(services []auxiliary.Service, name auxiliary.Service) []auxiliary.Service {
	out := make([]auxiliary.Service, 0, len(services))
	for _, s := range services {
		if s != name {
			out = append(out, s)
		}
	}
	return out
}

func parseServices(args []string) ([]auxiliary.Service, error) {
	var services []auxiliary.Service
	for _, arg := range args {
		switch arg {
		case "all":
			return auxiliary.AllServices, nil
		case "registry":
			services = append(services, auxiliary.ServiceRegistry)
		case "git-server":
			services = append(services, auxiliary.ServiceGitServer)
		case "prometheus":
			services = append(services, auxiliary.ServicePrometheus)
		case "tracing":
			services = append(services, auxiliary.ServiceTracing)
		case "keycloak":
			services = append(services, auxiliary.ServiceKeycloak)
		case "trustify":
			services = append(services, auxiliary.ServiceTrustify)
		case "model-registry":
			services = append(services, auxiliary.ServiceModelRegistry)
		default:
			return nil, fmt.Errorf("unknown service %q; valid values: all, registry, git-server, prometheus, tracing, keycloak, trustify, model-registry", arg)
		}
	}
	return services, nil
}
