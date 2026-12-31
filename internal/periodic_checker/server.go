package periodic

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/delta_worker/service/deltaprepare"
	deltapreparestore "github.com/flightctl/flightctl/internal/delta_worker/store/deltaprepare"
	"github.com/flightctl/flightctl/internal/instance/localprojection"
	"github.com/flightctl/flightctl/internal/instance/reporter"
	periodicmetrics "github.com/flightctl/flightctl/internal/instrumentation/metrics/periodic"
	"github.com/flightctl/flightctl/internal/instrumentation/tracing"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/org/cache"
	"github.com/flightctl/flightctl/internal/rendered"
	catalogservice "github.com/flightctl/flightctl/internal/service/catalog"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	dependencyrefservice "github.com/flightctl/flightctl/internal/service/dependencyref"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	labelsyncmappingservice "github.com/flightctl/flightctl/internal/service/labelsyncmapping"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	resourcesyncservice "github.com/flightctl/flightctl/internal/service/resourcesync"
	syncstateservice "github.com/flightctl/flightctl/internal/service/syncstate"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	updatercatalogservice "github.com/flightctl/flightctl/internal/service/updatercatalog"
	vulnerabilityfindingservice "github.com/flightctl/flightctl/internal/service/vulnerabilityfinding"
	"github.com/flightctl/flightctl/internal/store"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	checkpointstore "github.com/flightctl/flightctl/internal/store/checkpoint"
	dependencyrefstore "github.com/flightctl/flightctl/internal/store/dependencyref"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/store/deviceendpoint"
	eventstore "github.com/flightctl/flightctl/internal/store/event"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	instancestore "github.com/flightctl/flightctl/internal/store/instance"
	labelsyncmappingstore "github.com/flightctl/flightctl/internal/store/labelsyncmapping"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	resourcesyncstore "github.com/flightctl/flightctl/internal/store/resourcesync"
	syncstatestore "github.com/flightctl/flightctl/internal/store/syncstate"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
	vulnerabilityfindingstore "github.com/flightctl/flightctl/internal/store/vulnerabilityfinding"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/vulnerability"
	"github.com/flightctl/flightctl/internal/vulnerability/backends"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
)

type Server struct {
	cfg *config.Config
	log logrus.FieldLogger
	db  *gorm.DB
}

// New returns a new instance of a flightctl server.
func New(
	cfg *config.Config,
	log logrus.FieldLogger,
	db *gorm.DB,
) *Server {
	return &Server{
		cfg: cfg,
		log: log,
		db:  db,
	}
}

// newLocalProjectionWorker builds the local projection worker and its
// dependencies. A construction failure leaves the worker nil; the periodic
// executors report it and skip the run.
func newLocalProjectionWorker(db *gorm.DB, log logrus.FieldLogger) *localprojection.Worker {
	worker, err := localprojection.NewWorker(
		localprojection.NewStore(db),
		store.NewFederatedDeviceStore(db, log.WithField("pkg", "federated-device-store")),
		localprojection.Config{},
		log.WithField("pkg", "local-projection"),
	)
	if err != nil {
		log.WithError(err).Error("Failed to create local projection worker")
		return nil
	}
	return worker
}

func (s *Server) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	ctx = context.WithValue(ctx, consts.EventSourceComponentCtxKey, "flightctl-periodic")
	ctx = context.WithValue(ctx, consts.EventActorCtxKey, "service:flightctl-periodic")
	defer cancel()

	processID := fmt.Sprintf("periodic-%s-%s", util.GetHostname(), uuid.New().String())
	queuesProvider, err := queues.NewRedisProvider(ctx, s.log, processID, s.cfg.KV.Hostname, s.cfg.KV.Port, s.cfg.KV.Password, queues.DefaultRetryConfig())
	if err != nil {
		return err
	}
	defer func() {
		queuesProvider.Stop()
		queuesProvider.Wait()
	}()

	kvStore, err := kvstore.NewKVStore(ctx, s.log, s.cfg.KV.Hostname, s.cfg.KV.Port, s.cfg.KV.Password)
	if err != nil {
		return err
	}
	defer kvStore.Close()

	queuePublisher, err := worker_client.QueuePublisher(ctx, queuesProvider)
	if err != nil {
		return err
	}
	defer queuePublisher.Close() // Close publisher on server shutdown

	labelSyncPublisher, err := worker_client.LabelSyncQueuePublisher(ctx, queuesProvider)
	if err != nil {
		return err
	}
	defer labelSyncPublisher.Close()
	workerClient := worker_client.NewWorkerClient(queuePublisher, s.log, worker_client.WithLabelSyncPublisher(labelSyncPublisher))
	if err = rendered.Bus.Initialize(ctx, kvStore, queuesProvider, time.Duration(s.cfg.Service.RenderedWaitTimeout), s.log); err != nil {
		return err
	}

	orgCache := cache.NewOrganizationTTL(cache.DefaultTTL)
	orgCache.Start()
	defer orgCache.Stop()

	repositoryStore := repositorystore.NewRepositoryStore(s.db, s.log.WithField("pkg", "repository-store"))
	fleetStore := fleetstore.NewFleetStore(s.db, s.log.WithField("pkg", "fleet-store"))
	resourceSyncStore := resourcesyncstore.NewResourceSyncStore(s.db, s.log.WithField("pkg", "resourcesync-store"))
	catalogStore := catalogstore.NewCatalogStore(s.db, s.log.WithField("pkg", "catalog-store"))
	deviceStore := devicestore.NewDeviceStore(s.db, s.log.WithField("pkg", "device-store"))
	localProjectionWorker := newLocalProjectionWorker(s.db, s.log)
	eventStore := eventstore.NewEventStore(s.db, s.log.WithField("pkg", "event-store"))
	checkpointStore := checkpointstore.NewCheckpointStore(s.db, s.log.WithField("pkg", "checkpoint-store"))
	organizationStore := organizationstore.NewOrganizationStore(s.db)
	dependencyRefStore := dependencyrefstore.NewDependencyRefStore(s.db, s.log.WithField("pkg", "dependencyref-store"))
	syncStateStore := syncstatestore.NewSyncStateStore(s.db, s.log.WithField("pkg", "syncstate-store"))
	tvStore := templateversionstore.NewTemplateVersionStore(s.db, s.log.WithField("pkg", "templateversion-store"))
	vulnerabilityFindingStore := vulnerabilityfindingstore.NewVulnerabilityFindingStore(s.db, s.log.WithField("pkg", "vulnerabilityfinding-store"))

	updaterProvider, err := updatercatalogservice.Bootstrap(ctx, s.db, s.cfg.FirmwareUpdaterCatalogFile)
	if err != nil {
		return fmt.Errorf("initialize approved updater catalog: %w", err)
	}

	eventsSvc := events.NewServiceHandler(eventStore, workerClient, s.log)
	labelSyncMappingStore := labelsyncmappingstore.NewStore(s.db, s.log.WithField("pkg", "labelsyncmapping-store"))
	labelSyncMappingEvaluator, err := labelsyncmappingservice.NewEvaluator()
	if err != nil {
		return fmt.Errorf("create label-sync mapping evaluator: %w", err)
	}
	labelSyncMappingHandler, err := labelsyncmappingservice.NewServiceHandler(labelSyncMappingStore, deviceStore, labelSyncMappingEvaluator, eventsSvc, s.log)
	if err != nil {
		return fmt.Errorf("create label-sync mapping service: %w", err)
	}
	labelSyncMappingSvc := labelsyncmappingservice.WrapWithTracing(labelSyncMappingHandler)

	repositorySvc := repositoryservice.WrapWithTracing(repositoryservice.NewServiceHandler(repositoryStore, eventsSvc, s.log))
	fleetSvc := fleetservice.WrapWithTracing(fleetservice.NewServiceHandler(fleetStore, catalogStore, eventsSvc, s.log,
		fleetservice.WithRepositoryService(repositorySvc), fleetservice.WithApprovedDescriptorProvider(updaterProvider)))
	catalogSvc := catalogservice.WrapWithTracing(catalogservice.NewServiceHandler(catalogStore, deviceStore, fleetStore, eventsSvc, s.log))
	resourceSyncSvc := resourcesyncservice.WrapWithTracing(resourcesyncservice.NewServiceHandler(resourceSyncStore, catalogSvc, fleetSvc, eventsSvc, s.log))
	deviceSvc := deviceservice.WrapWithTracing(deviceservice.NewDeviceServiceHandler(deviceStore, catalogStore, fleetStore, eventsSvc, kvStore, "", s.log, deviceservice.WithApprovedDescriptorProvider(updaterProvider)))
	eventSvc := eventservice.WrapWithTracing(eventservice.NewServiceHandler(eventStore, eventsSvc))
	checkpointSvc := checkpointservice.WrapWithTracing(checkpointservice.NewServiceHandler(checkpointStore))
	organizationSvc := organizationservice.WrapWithTracing(organizationservice.NewServiceHandler(organizationStore))
	dependencyrefSvc := dependencyrefservice.WrapWithTracing(dependencyrefservice.NewServiceHandler(dependencyRefStore, s.log))
	syncstateSvc := syncstateservice.WrapWithTracing(syncstateservice.NewServiceHandler(syncStateStore))
	tvSvc := templateversionservice.WrapWithTracing(templateversionservice.NewServiceHandler(tvStore, kvStore, eventsSvc, s.log))

	var secretInformerClientset kubernetes.Interface
	if s.cfg.Periodic != nil && s.cfg.Periodic.ClusterLevelSecretAccess {
		if restConfig, err := rest.InClusterConfig(); err != nil {
			s.log.WithError(err).Warn("Secret informer enabled but in-cluster config is unavailable")
		} else {
			clientset, err := kubernetes.NewForConfig(restConfig)
			if err != nil {
				s.log.WithError(err).Error("Failed to create K8s clientset for secret informer")
			} else {
				secretInformerClientset = clientset
			}
		}
	} else {
		s.log.Debug("Secret informer disabled by configuration")
	}

	var scanner vulnerability.Scanner
	if s.cfg.VulnerabilityReporting != nil && s.cfg.VulnerabilityReporting.Enabled {
		var err error
		scanner, err = backends.NewScanner(s.cfg.VulnerabilityReporting)
		if err != nil {
			s.log.WithError(err).Error("Failed to initialize vulnerability scanner, vulnerability sync will be disabled")
		} else if scanner == nil {
			s.log.Warn("Vulnerability syncing is enabled but the selected backend has no configuration; vulnerability-sync executor will be skipped")
		}
	} else {
		s.log.Debug("Vulnerability syncing is disabled")
	}

	depSyncMetrics := periodicmetrics.NewDependencySyncCollector()

	findingSvc := vulnerabilityfindingservice.WrapWithTracing(
		vulnerabilityfindingservice.NewServiceHandler(vulnerabilityFindingStore, deviceSvc, fleetSvc, eventsSvc, s.cfg.VulnerabilityReporting != nil && s.cfg.VulnerabilityReporting.Enabled, s.log))

	endpointBackfill, err := tasks.NewDeviceEndpointBackfill(deviceSvc, checkpointSvc, eventsSvc, deviceendpoint.NewStore(s.db).CheckReady, s.cfg.GetDeviceEndpointBackfillConfig())
	if err != nil {
		return err
	}

	// Initialize the task executors.
	deltaPrepareStore := deltapreparestore.NewStore(s.db, s.log.WithField("pkg", "delta-prepare-store"))
	deltaPrepareSvc := deltaprepare.WrapWithTracing(deltaprepare.NewServiceHandler(deltaPrepareStore, nil))
	periodicTaskExecutors := InitializeTaskExecutors(s.log,
		repositorySvc, fleetSvc, resourceSyncSvc, catalogSvc, deviceSvc, eventSvc,
		checkpointSvc, labelSyncMappingSvc, organizationSvc, dependencyrefSvc, syncstateSvc,
		s.cfg, queuesProvider, workerClient, nil, findingSvc, scanner, depSyncMetrics, deltaPrepareStore, deltaPrepareSvc, tvSvc, endpointBackfill, localProjectionWorker)

	// Create channel manager for task distribution
	channelManagerConfig := ChannelManagerConfig{
		Log: s.log,
	}
	if s.cfg.Periodic != nil {
		channelManagerConfig.ChannelBufferSize = s.cfg.Periodic.Consumers * 2
	}
	channelManager, err := NewChannelManager(channelManagerConfig)
	if err != nil {
		return err
	}
	defer channelManager.Close()

	// Periodic task consumer
	consumerConfig := PeriodicTaskConsumerConfig{
		ChannelManager: channelManager,
		Log:            s.log,
		Executors:      periodicTaskExecutors,
	}
	if s.cfg.Periodic != nil {
		consumerConfig.ConsumerCount = s.cfg.Periodic.Consumers
	}
	periodicTaskConsumer, err := NewPeriodicTaskConsumer(consumerConfig)
	if err != nil {
		return err
	}

	// Periodic task publisher
	publisherConfig := PeriodicTaskPublisherConfig{
		Log:            s.log,
		OrgService:     organizationSvc,
		TasksMetadata:  MergeTasksWithConfig(s.cfg),
		ChannelManager: channelManager,
		WorkerClient:   workerClient,
		TaskBackoff: &poll.Config{
			BaseDelay:    100 * time.Millisecond,
			Factor:       3,
			MaxDelay:     10 * time.Second,
			JitterFactor: 0.1,
		},
	}
	periodicTaskPublisher, err := NewPeriodicTaskPublisher(publisherConfig)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		periodicTaskConsumer.Run(ctx)
	}()
	go func() {
		defer wg.Done()
		periodicTaskPublisher.Run(ctx)
	}()
	if err := s.startInstanceReporter(ctx, &wg, organizationSvc); err != nil {
		return err
	}

	s.startMetricsServer(ctx, &wg, cancel, depSyncMetrics)

	if secretInformerClientset != nil {
		secretSync := tasks.NewDependencySyncSecret(s.log, dependencyrefSvc, eventSvc, syncstateSvc, s.cfg.Periodic.ReleaseNamespace, depSyncMetrics)
		wg.Add(1)
		go func() {
			defer wg.Done()
			secretSync.Run(ctx, secretInformerClientset)
		}()
		s.log.Info("Secret change detection informer started")
	}

	sigShutdown := make(chan os.Signal, 1)
	signal.Notify(sigShutdown, os.Interrupt, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT)
	<-sigShutdown
	s.log.Println("Shutdown signal received")
	cancel()

	// Wait for consumer and publisher to finish
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		s.log.Info("Shutdown of publisher and consumer complete")
	case <-time.After(10 * time.Second):
		s.log.Error("Shutdown timeout exceeded, forcing exit")
		return fmt.Errorf("shutdown timeout exceeded")
	}

	return nil
}

func (s *Server) startInstanceReporter(ctx context.Context, wg *sync.WaitGroup, organizations organizationservice.Service) error {
	reporterCfg := reporter.Config{Enabled: false}
	if s.cfg.InstanceReporting != nil {
		cfg, err := reporter.LoadConfig(*s.cfg.InstanceReporting)
		if err != nil {
			if cfg.Enabled {
				s.log.WithError(err).Error("Failed to load instance reporting credentials; retrying")
				reporterCfg = cfg
			} else {
				s.log.WithError(err).Error("Invalid instance reporting configuration; reporting disabled")
			}
		} else {
			reporterCfg = cfg
		}
	}
	instanceReporter, err := reporter.New(reporterCfg, reporter.Dependencies{
		Store:         instancestore.NewStore(s.db, s.log.WithField("pkg", "instance-store")),
		Organizations: organizations,
		Clients:       reporter.NewClientFactory(),
		Clock:         clock.RealClock{},
		Rand:          rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), uint64(time.Now().UnixNano()))), //nolint:gosec // G404: jitter only
		Log:           s.log.WithField("pkg", "instance-reporter"),
	})
	if err != nil {
		return fmt.Errorf("create instance reporter: %w", err)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := instanceReporter.Run(ctx); err != nil {
			s.log.WithError(err).Error("Instance reporter stopped")
		}
	}()
	return nil
}

func (s *Server) startMetricsServer(ctx context.Context, wg *sync.WaitGroup, cancel context.CancelFunc, depSyncMetrics *periodicmetrics.DependencySyncCollector) {
	if s.cfg.Metrics == nil || !s.cfg.Metrics.Enabled {
		return
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := tracing.RunMetricsServer(ctx, s.log, s.cfg.Metrics.Address, depSyncMetrics); err != nil {
			s.log.WithError(err).Error("Metrics server failed")
			cancel()
		}
	}()
}
