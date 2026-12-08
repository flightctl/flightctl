package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	apiserver "github.com/flightctl/flightctl/internal/api_server"
	"github.com/flightctl/flightctl/internal/api_server/agentserver"
	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/api_server/registryseed"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/crypto"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/instrumentation/metrics"
	"github.com/flightctl/flightctl/internal/instrumentation/metrics/domain"
	encmetrics "github.com/flightctl/flightctl/internal/instrumentation/metrics/encryption"
	"github.com/flightctl/flightctl/internal/instrumentation/metrics/system"
	instpprof "github.com/flightctl/flightctl/internal/instrumentation/pprof"
	"github.com/flightctl/flightctl/internal/instrumentation/profiling"
	"github.com/flightctl/flightctl/internal/instrumentation/tracing"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/rendered"
	canaryservice "github.com/flightctl/flightctl/internal/service/canary"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	resourcesyncstore "github.com/flightctl/flightctl/internal/store/resourcesync"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
)

//nolint:gocyclo
func main() {
	ctx := context.Background()

	cfg, err := config.LoadOrGenerate(config.ConfigFile())
	if err != nil {
		log.InitLogs().Fatalf("reading configuration: %v", err)
	}

	log := log.InitLogs(cfg.Service.LogLevel)
	log.Println("Starting API service")
	defer log.Println("API service stopped")
	log.Printf("Using config: %s", cfg)

	ca, err := crypto.LoadInternalCA(cfg.CA)
	if err != nil {
		log.Fatalf("loading client-signer certificates: %v", err)
	}
	caClient := crypto.NewCAClient(cfg.CA, ca)

	serverCerts, err := config.LoadServerCertificates(cfg, log)
	if err != nil {
		log.Fatalf("loading server certificates: %v", err)
	}

	tracerShutdown := tracing.InitTracer(log, cfg, "flightctl-api")
	defer func() {
		if err := tracerShutdown(ctx); err != nil {
			log.Fatalf("failed to shut down tracer: %v", err)
		}
	}()

	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT)
	profiling.Start(ctx, log, cfg, "flightctl-api", instpprof.DefaultPortAPI)

	if cfg.RegistryCredentials != nil {
		registryseed.ResolveStartup(ctx, cfg.RegistryCredentials.Seed, k8sclient.NewK8SClient, log)
	}

	if err := encryption.InitGlobalEncryption(log, cfg); err != nil {
		log.Fatalf("initializing encryption: %v", err)
	}

	var encCollector prometheus.Collector
	if cfg.Metrics != nil && cfg.Metrics.Enabled {
		if encMgr := encryption.GlobalManager(); encMgr != nil {
			ec := encmetrics.NewEncryptionCollector(encMgr)
			encMgr.SetMetricsRecorder(ec)
			encCollector = ec
		}
	}

	log.Println("Initializing data store")
	db, err := store.InitDB(cfg, log)
	if err != nil {
		log.Fatalf("initializing data store: %v", err)
	}
	defer func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	}()

	if err := canaryservice.InitEncryption(ctx, db, log); err != nil {
		log.Fatalf("initializing encryption canary store: %v", err)
	}

	tlsConfig, agentTlsConfig, err := crypto.TLSConfigForServer(ca.GetCABundleX509(), serverCerts)
	if err != nil {
		log.Fatalf("failed creating TLS config: %v", err)
	}

	processID := fmt.Sprintf("api-%s-%s", util.GetHostname(), uuid.New().String())
	provider, err := queues.NewRedisProvider(ctx, log, processID, cfg.KV.Hostname, cfg.KV.Port, cfg.KV.Password, queues.DefaultRetryConfig())
	if err != nil {
		log.Fatalf("failed connecting to Redis queue: %v", err)
	}

	kvStore, err := kvstore.NewKVStore(ctx, log, cfg.KV.Hostname, cfg.KV.Port, cfg.KV.Password)
	if err != nil {
		log.Fatalf("creating kvstore: %v", err)
	}
	if err = rendered.Bus.Initialize(ctx, kvStore, provider, time.Duration(cfg.Service.RenderedWaitTimeout), log); err != nil {
		log.Fatalf("creating rendered version manager: %v", err)
	}
	if err = rendered.Bus.Instance().Start(ctx); err != nil {
		log.Fatalf("starting rendered version manager: %v", err)
	}

	// create the agent service listener as tcp (combined HTTP+gRPC)
	network := "tcp"
	agentAddress := cfg.Service.AgentEndpointAddress
	if strings.HasPrefix(cfg.Service.AgentEndpointAddress, "unix://") {
		network = "unix"
		agentAddress = strings.TrimPrefix(cfg.Service.AgentEndpointAddress, "unix://")
		if _, err := os.Stat(agentAddress); err == nil {
			if err := os.Remove(agentAddress); err != nil {
				log.Fatalf("Failed to remove previous unix socket at %s: %v", agentAddress, err)
			}
		}
	}
	agentListener, err := net.Listen(network, agentAddress)
	if err != nil {
		log.Fatalf("creating listener: %s", err)
	}

	agentServer, err := agentserver.New(ctx, log, cfg, db, caClient, agentListener, provider, agentTlsConfig)
	if err != nil {
		log.Fatalf("initializing agent server: %v", err)
	}

	go func() {
		var (
			listener net.Listener
			err      error
		)
		if cfg.Service.DisableTLS {
			listener, err = net.Listen("tcp", cfg.Service.Address)
		} else {
			listener, err = middleware.NewTLSListener(cfg.Service.Address, tlsConfig)
		}
		if err != nil {
			log.Fatalf("creating listener: %s", err)
		}
		// we pass the grpc server for now, to let the console sessions to establish a connection in grpc
		server := apiserver.New(log, cfg, db, caClient, listener, provider, agentServer.GetGRPCServer(), agentServer.LogSessions())
		if err := server.Run(ctx); err != nil {
			log.Fatalf("Error running server: %s", err)
		}
		cancel()
	}()

	go func() {
		if err := agentServer.Run(ctx); err != nil {
			log.Fatalf("Error running server: %s", err)
		}
		cancel()
	}()

	if cfg.Metrics != nil && cfg.Metrics.Enabled {
		var collectors []prometheus.Collector
		if cfg.Metrics.DeviceCollector != nil && cfg.Metrics.DeviceCollector.Enabled {
			collectors = append(collectors, domain.NewDeviceCollector(ctx, devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store")), log, cfg))
		}
		if cfg.Metrics.FleetCollector != nil && cfg.Metrics.FleetCollector.Enabled {
			collectors = append(collectors, domain.NewFleetCollector(ctx, fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store")), log, cfg))
		}
		if cfg.Metrics.RepositoryCollector != nil && cfg.Metrics.RepositoryCollector.Enabled {
			collectors = append(collectors, domain.NewRepositoryCollector(ctx, repositorystore.NewRepositoryStore(db, log.WithField("pkg", "repository-store")), log, cfg))
		}
		if cfg.Metrics.ResourceSyncCollector != nil && cfg.Metrics.ResourceSyncCollector.Enabled {
			collectors = append(collectors, domain.NewResourceSyncCollector(ctx, resourcesyncstore.NewResourceSyncStore(db, log.WithField("pkg", "resourcesync-store")), log, cfg))
		}
		if cfg.Metrics.SystemCollector != nil && cfg.Metrics.SystemCollector.Enabled {
			if systemMetricsCollector := system.NewSystemCollector(ctx, cfg); systemMetricsCollector != nil {
				collectors = append(collectors, systemMetricsCollector)
				defer func() {
					if err := systemMetricsCollector.Shutdown(); err != nil {
						log.Errorf("Failed to shutdown system metrics collector: %v", err)
					}
				}()
			}
		}
		if cfg.Metrics.HttpCollector != nil && cfg.Metrics.HttpCollector.Enabled {
			if httpMetricsCollector := metrics.NewHTTPMetricsCollector(ctx, cfg, "flightctl-api", log); httpMetricsCollector != nil {
				collectors = append(collectors, httpMetricsCollector)
				defer func() {
					if err := httpMetricsCollector.Shutdown(); err != nil {
						log.Errorf("Failed to shutdown HTTP metrics collector: %v", err)
					}
				}()
			}
		}

		if encCollector != nil {
			collectors = append(collectors, encCollector)
		}

		go func() {
			if err := tracing.RunMetricsServer(ctx, log, cfg.Metrics.Address, collectors...); err != nil {
				log.Errorf("Error running metrics server: %s", err)
			}
			cancel()
		}()
	}

	<-ctx.Done()
}
