package periodic

import (
	"context"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/delta_worker/model"
	"github.com/flightctl/flightctl/internal/delta_worker/service/deltaprepare"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instance/localprojection"
	periodicmetrics "github.com/flightctl/flightctl/internal/instrumentation/metrics/periodic"
	"github.com/flightctl/flightctl/internal/instrumentation/metrics/worker"
	"github.com/flightctl/flightctl/internal/instrumentation/tracing"
	"github.com/flightctl/flightctl/internal/rollout/device_selection"
	"github.com/flightctl/flightctl/internal/rollout/disruption_budget"
	catalogservice "github.com/flightctl/flightctl/internal/service/catalog"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	dependencyrefservice "github.com/flightctl/flightctl/internal/service/dependencyref"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	eventservice "github.com/flightctl/flightctl/internal/service/event"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	labelsyncmappingservice "github.com/flightctl/flightctl/internal/service/labelsyncmapping"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	resourcesyncservice "github.com/flightctl/flightctl/internal/service/resourcesync"
	syncstateservice "github.com/flightctl/flightctl/internal/service/syncstate"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	vulnerabilityfindingservice "github.com/flightctl/flightctl/internal/service/vulnerabilityfinding"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/tasks/packagemode"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/vulnerability"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/flightctl/flightctl/pkg/reqid"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// QueueMaintenanceInterval is the interval for queue maintenance tasks
// It's set to 2x EventProcessingTimeout to ensure timely processing of timed out messages
const QueueMaintenanceInterval = 2 * tasks.EventProcessingTimeout

type PeriodicTaskType string

const (
	PeriodicTaskTypeRepositoryTester             PeriodicTaskType = "repository-tester"
	PeriodicTaskTypeResourceSync                 PeriodicTaskType = "resource-sync"
	PeriodicTaskTypeDeviceConnection             PeriodicTaskType = "device-connection"
	PeriodicTaskTypeRolloutDeviceSelection       PeriodicTaskType = "rollout-device-selection"
	PeriodicTaskTypeDisruptionBudget             PeriodicTaskType = "disruption-budget"
	PeriodicTaskTypeEventCleanup                 PeriodicTaskType = "event-cleanup"
	PeriodicTaskTypeQueueMaintenance             PeriodicTaskType = "queue-maintenance"
	PeriodicTaskTypeVulnerabilitySync            PeriodicTaskType = "vulnerability-sync"
	PeriodicTaskTypeDependencySyncGit            PeriodicTaskType = "dependency-sync-git"
	PeriodicTaskTypeDependencySyncHttp           PeriodicTaskType = "dependency-sync-http"
	PeriodicTaskTypeDeltaPrepareDeadline         PeriodicTaskType = "delta-prepare-deadline"
	PeriodicTaskTypeLabelMappingScan             PeriodicTaskType = "label-sync-mapping-scan"
	PeriodicTaskTypePackageModeTemplateMigration PeriodicTaskType = "package-mode-fleet-template-migration"
	PeriodicTaskTypeDeviceEndpointBackfill       PeriodicTaskType = "device-endpoint-backfill"
	PeriodicTaskTypeLocalDeviceProjection        PeriodicTaskType = "local-device-projection"
	PeriodicTaskTypeLocalDeviceReconciliation    PeriodicTaskType = "local-device-reconciliation"
)

type PeriodicTaskMetadata struct {
	Interval   time.Duration
	SystemWide bool // If true, task runs once for the entire system, not per organization
}

var periodicTasks = map[PeriodicTaskType]PeriodicTaskMetadata{
	PeriodicTaskTypeRepositoryTester:             {Interval: 2 * time.Minute, SystemWide: false},
	PeriodicTaskTypeResourceSync:                 {Interval: 2 * time.Minute, SystemWide: false},
	PeriodicTaskTypeDeviceConnection:             {Interval: tasks.DeviceConnectionPollingInterval, SystemWide: false},
	PeriodicTaskTypeRolloutDeviceSelection:       {Interval: device_selection.RolloutDeviceSelectionInterval, SystemWide: false},
	PeriodicTaskTypeDisruptionBudget:             {Interval: disruption_budget.DisruptionBudgetReconcilationInterval, SystemWide: false},
	PeriodicTaskTypeEventCleanup:                 {Interval: tasks.EventCleanupPollingInterval, SystemWide: true},
	PeriodicTaskTypeQueueMaintenance:             {Interval: QueueMaintenanceInterval, SystemWide: true},
	PeriodicTaskTypeVulnerabilitySync:            {Interval: tasks.VulnerabilitySyncInterval, SystemWide: true},
	PeriodicTaskTypeDependencySyncGit:            {Interval: config.DefaultDependencySyncTaskInterval, SystemWide: false},
	PeriodicTaskTypeDependencySyncHttp:           {Interval: config.DefaultDependencySyncTaskInterval, SystemWide: false},
	PeriodicTaskTypeDeltaPrepareDeadline:         {Interval: tasks.DeltaPrepareDeadlinePollingInterval, SystemWide: true},
	PeriodicTaskTypeLabelMappingScan:             {Interval: config.DefaultLabelMappingScanTaskInterval, SystemWide: false},
	PeriodicTaskTypePackageModeTemplateMigration: {Interval: config.DefaultPackageModeTemplateMigrationInterval, SystemWide: false},
	PeriodicTaskTypeDeviceEndpointBackfill:       {Interval: config.DefaultDeviceEndpointBackfillInterval, SystemWide: false},
	PeriodicTaskTypeLocalDeviceProjection:        {Interval: localprojection.DefaultProjectionInterval, SystemWide: true},
	PeriodicTaskTypeLocalDeviceReconciliation:    {Interval: localprojection.DefaultReconciliationInterval, SystemWide: true},
}

// MergeTasksWithConfig merges configured task intervals with defaults.
// Configured intervals override defaults; unconfigured tasks use defaults.
func MergeTasksWithConfig(cfg *config.Config) map[PeriodicTaskType]PeriodicTaskMetadata {
	merged := make(map[PeriodicTaskType]PeriodicTaskMetadata, len(periodicTasks))
	for k, v := range periodicTasks {
		merged[k] = v
	}

	vulnEnabled := cfg != nil && cfg.VulnerabilityReporting != nil && cfg.VulnerabilityReporting.Enabled
	if !vulnEnabled {
		delete(merged, PeriodicTaskTypeVulnerabilitySync)
	}

	if cfg == nil {
		return merged
	}

	if cfg.Periodic != nil {
		periodicTasks := cfg.Periodic.Tasks
		if periodicTasks.ResourceSync.Schedule.Interval > 0 {
			meta := merged[PeriodicTaskTypeResourceSync]
			meta.Interval = time.Duration(periodicTasks.ResourceSync.Schedule.Interval)
			merged[PeriodicTaskTypeResourceSync] = meta
		}
		if periodicTasks.DependencySync.Schedule.Interval > 0 {
			interval := time.Duration(periodicTasks.DependencySync.Schedule.Interval)
			for _, taskType := range []PeriodicTaskType{PeriodicTaskTypeDependencySyncGit, PeriodicTaskTypeDependencySyncHttp} {
				meta := merged[taskType]
				meta.Interval = interval
				merged[taskType] = meta
			}
		}
		if periodicTasks.RepositoryTester.Schedule.Interval > 0 {
			meta := merged[PeriodicTaskTypeRepositoryTester]
			meta.Interval = time.Duration(periodicTasks.RepositoryTester.Schedule.Interval)
			merged[PeriodicTaskTypeRepositoryTester] = meta
		}
		if periodicTasks.DeltaPrepareDeadline.Schedule.Interval > 0 {
			meta := merged[PeriodicTaskTypeDeltaPrepareDeadline]
			meta.Interval = time.Duration(periodicTasks.DeltaPrepareDeadline.Schedule.Interval)
			merged[PeriodicTaskTypeDeltaPrepareDeadline] = meta
		}
		if periodicTasks.LabelMappingScan.Schedule.Interval > 0 {
			meta := merged[PeriodicTaskTypeLabelMappingScan]
			meta.Interval = time.Duration(periodicTasks.LabelMappingScan.Schedule.Interval)
			merged[PeriodicTaskTypeLabelMappingScan] = meta
		}
		if periodicTasks.PackageModeTemplateMigration.Schedule.Interval > 0 {
			meta := merged[PeriodicTaskTypePackageModeTemplateMigration]
			meta.Interval = time.Duration(periodicTasks.PackageModeTemplateMigration.Schedule.Interval)
			merged[PeriodicTaskTypePackageModeTemplateMigration] = meta
		}
		if periodicTasks.DeviceEndpointBackfill.Schedule.Interval > 0 {
			meta := merged[PeriodicTaskTypeDeviceEndpointBackfill]
			meta.Interval = time.Duration(periodicTasks.DeviceEndpointBackfill.Schedule.Interval)
			merged[PeriodicTaskTypeDeviceEndpointBackfill] = meta
		}
	}

	if vulnEnabled && cfg.VulnerabilityReporting.SyncInterval > 0 {
		meta := merged[PeriodicTaskTypeVulnerabilitySync]
		meta.Interval = time.Duration(cfg.VulnerabilityReporting.SyncInterval)
		merged[PeriodicTaskTypeVulnerabilitySync] = meta
	}

	return merged
}

func labelMappingScanConfigFromConfig(cfg *config.Config) tasks.LabelMappingScanConfig {
	result := tasks.LabelMappingScanConfig{
		PageSize:   config.DefaultLabelMappingScanPageSize,
		TimeBudget: config.DefaultLabelMappingScanTimeBudget,
	}
	if cfg.Periodic != nil {
		settings := cfg.Periodic.Tasks.LabelMappingScan
		if settings.PageSize != nil {
			result.PageSize = *settings.PageSize
		}
		if settings.TimeBudget != nil {
			result.TimeBudget = time.Duration(*settings.TimeBudget)
		}
	}
	return result
}

type PeriodicTaskReference struct {
	Type  PeriodicTaskType
	OrgID uuid.UUID
}

type PeriodicTaskExecutor interface {
	Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID)
}

type RepositoryTesterExecutor struct {
	log           logrus.FieldLogger
	repositorySvc repositoryservice.Service
}

// createTaskContext creates a task context with request ID and event actor
func createTaskContext(ctx context.Context, taskType PeriodicTaskType) context.Context {
	taskName := string(taskType)
	reqid.OverridePrefix(taskName)
	requestID := reqid.NextRequestID()
	ctx = context.WithValue(ctx, middleware.RequestIDKey, requestID)

	return context.WithValue(ctx, consts.EventActorCtxKey, taskName)
}

func (e *RepositoryTesterExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeRepositoryTester)
	repoTester := tasks.NewRepoTester(e.log, e.repositorySvc, nil)
	repoTester.TestRepositories(taskCtx, orgId)
}

type ResourceSyncExecutor struct {
	repositorySvc   repositoryservice.Service
	fleetSvc        fleetservice.Service
	resourcesyncSvc resourcesyncservice.Service
	catalogSvc      catalogservice.Service
	log             logrus.FieldLogger
	cfg             *config.Config
}

func (e *ResourceSyncExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeResourceSync)
	var ignoreResourceUpdates []string
	if e.cfg != nil && e.cfg.GitOps != nil {
		ignoreResourceUpdates = e.cfg.GitOps.IgnoreResourceUpdates
	}
	resourceSync := tasks.NewResourceSync(e.repositorySvc, e.fleetSvc, e.resourcesyncSvc, e.catalogSvc, e.log, e.cfg, ignoreResourceUpdates)
	resourceSync.Poll(taskCtx, orgId)
}

type DeviceConnectionExecutor struct {
	log       logrus.FieldLogger
	deviceSvc deviceservice.Service
}

type LabelMappingScanExecutor struct {
	log        logrus.FieldLogger
	reconciler labelsyncmappingservice.Service
	deviceSvc  deviceservice.Service
	checkpoint checkpointservice.Service
	config     *config.Config
}

func (e *LabelMappingScanExecutor) Execute(ctx context.Context, _ logrus.FieldLogger, orgID uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeLabelMappingScan)
	task, err := tasks.NewLabelMappingScanTask(e.reconciler, e.deviceSvc, e.checkpoint, labelMappingScanConfigFromConfig(e.config), e.log)
	if err != nil {
		e.log.WithError(err).Error("Failed to create label-sync mapping scan task")
		return
	}
	task.Poll(taskCtx, orgID)
}

type DeviceEndpointBackfillExecutor struct {
	backfill *tasks.DeviceEndpointBackfill
}

func (e *DeviceEndpointBackfillExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgID uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeDeviceEndpointBackfill)
	taskCtx, span := tracing.StartSpan(taskCtx, "flightctl/periodic", string(PeriodicTaskTypeDeviceEndpointBackfill))
	defer span.End()
	if err := e.backfill.RunBatch(taskCtx, orgID); err != nil {
		log.WithError(err).WithField("org_id", orgID).Warn("Device endpoint backfill batch could not finish")
	}
}

// LocalDeviceProjectionExecutor resolves dirty local device keys into the
// federated inventory.
type LocalDeviceProjectionExecutor struct {
	log    logrus.FieldLogger
	worker *localprojection.Worker
}

func (e *LocalDeviceProjectionExecutor) Execute(ctx context.Context, _ logrus.FieldLogger, _ uuid.UUID) {
	if e.worker == nil {
		e.log.Error("Local projection worker is not configured")
		return
	}
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeLocalDeviceProjection)
	result, err := e.worker.Project(taskCtx)
	if err != nil {
		e.log.WithError(err).Warn("Local device projection completed with errors")
		return
	}
	if result.Keys > 0 {
		e.log.WithFields(logrus.Fields{
			"keys":      result.Keys,
			"projected": result.Projected,
			"deleted":   result.Deleted,
		}).Debug("Local device projection completed")
	}
}

// LocalDeviceReconciliationExecutor repairs local projections whose dirty key
// was missed, then resolves the repaired keys.
type LocalDeviceReconciliationExecutor struct {
	log    logrus.FieldLogger
	worker *localprojection.Worker
}

func (e *LocalDeviceReconciliationExecutor) Execute(ctx context.Context, _ logrus.FieldLogger, _ uuid.UUID) {
	if e.worker == nil {
		e.log.Error("Local projection worker is not configured")
		return
	}
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeLocalDeviceReconciliation)
	result, err := e.worker.Reconcile(taskCtx)
	if err != nil {
		e.log.WithError(err).Warn("Local device reconciliation completed with errors")
		return
	}
	if result.MissingKeys > 0 || result.OrphanedKeys > 0 {
		e.log.WithFields(logrus.Fields{
			"missing_keys":  result.MissingKeys,
			"orphaned_keys": result.OrphanedKeys,
			"projected":     result.Projection.Projected,
			"deleted":       result.Projection.Deleted,
		}).Info("Local device reconciliation repaired projections")
	}
}

type PackageModeTemplateMigrationExecutor struct {
	log        logrus.FieldLogger
	fleetSvc   fleetservice.Service
	deviceSvc  deviceservice.Service
	checkpoint checkpointservice.Service
	config     *config.Config
}

func (e *PackageModeTemplateMigrationExecutor) Execute(ctx context.Context, _ logrus.FieldLogger, orgID uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypePackageModeTemplateMigration)
	task, err := packagemode.NewPackageModeFleetTemplateMigrationTask(e.fleetSvc, e.checkpoint, packageModeTemplateMigrationConfigFromConfig(e.config), e.log,
		packagemode.WithPackageModeMemberProbe(e.deviceSvc))
	if err != nil {
		e.log.WithError(err).Error("Failed to create package-mode fleet template migration task")
		return
	}
	task.Poll(taskCtx, orgID)
}

func packageModeTemplateMigrationConfigFromConfig(cfg *config.Config) packagemode.PackageModeTemplateMigrationConfig {
	result := packagemode.PackageModeTemplateMigrationConfig{
		PageSize:   config.DefaultPackageModeTemplateMigrationPageSize,
		BatchSize:  config.DefaultPackageModeTemplateMigrationBatchSize,
		TimeBudget: config.DefaultPackageModeTemplateMigrationTimeBudget,
	}
	if cfg != nil && cfg.Periodic != nil {
		settings := cfg.Periodic.Tasks.PackageModeTemplateMigration
		if settings.PageSize != nil {
			result.PageSize = *settings.PageSize
		}
		if settings.BatchSize != nil {
			result.BatchSize = *settings.BatchSize
		}
		if settings.TimeBudget != nil {
			result.TimeBudget = time.Duration(*settings.TimeBudget)
		}
		result.DryRun = settings.DryRun
		result.Disabled = settings.Enabled != nil && !*settings.Enabled
		if settings.Reverse.Enabled {
			result.Reverse = true
			result.ReverseTarget = packagemode.OsGuardTarget(settings.Reverse.Target)
			result.OperationID = settings.Reverse.OperationID
		}
	}
	return result
}

func (e *DeviceConnectionExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeDeviceConnection)
	deviceConnection := tasks.NewDeviceConnection(e.log, e.deviceSvc)
	deviceConnection.Poll(taskCtx, orgId)
}

type RolloutDeviceSelectionExecutor struct {
	deviceSvc deviceservice.Service
	fleetSvc  fleetservice.Service
	eventSvc  eventservice.Service
	log       logrus.FieldLogger
}

func (e *RolloutDeviceSelectionExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeRolloutDeviceSelection)
	rolloutDeviceSelection := device_selection.NewReconciler(e.deviceSvc, e.fleetSvc, e.eventSvc, e.log)
	rolloutDeviceSelection.Reconcile(taskCtx, orgId)
}

type DisruptionBudgetExecutor struct {
	deviceSvc deviceservice.Service
	fleetSvc  fleetservice.Service
	eventSvc  eventservice.Service
	log       logrus.FieldLogger
}

func (e *DisruptionBudgetExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeDisruptionBudget)
	disruptionBudget := disruption_budget.NewReconciler(e.deviceSvc, e.fleetSvc, e.eventSvc, e.log)
	disruptionBudget.Reconcile(taskCtx, orgId)
}

type EventCleanupExecutor struct {
	log                  logrus.FieldLogger
	eventSvc             eventservice.Service
	eventRetentionPeriod util.Duration
}

func (e *EventCleanupExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeEventCleanup)
	// Note: Event cleanup is system-wide, orgId is not used
	eventCleanup := tasks.NewEventCleanup(e.log, e.eventSvc, e.eventRetentionPeriod)
	eventCleanup.Poll(taskCtx)
}

type DeltaPrepareDeadlineExecutor struct {
	log        logrus.FieldLogger
	deltaStore interface {
		ListWaitingPastDeadline(context.Context, int, time.Time) ([]model.DeltaPrepare, error)
	}
	prepareSvc deltaprepare.Service
	fleetSvc   fleetservice.Service
	deviceSvc  deviceservice.Service
	tvSvc      templateversionservice.Service
	eventSvc   eventservice.Service
}

func (e *DeltaPrepareDeadlineExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeDeltaPrepareDeadline)
	tasks.NewDeltaPrepareDeadline(e.log, e.deltaStore, e.prepareSvc, e.fleetSvc, e.deviceSvc, e.tvSvc, e.eventSvc).Poll(taskCtx)
}

type QueueMaintenanceExecutor struct {
	log                    logrus.FieldLogger
	checkpointSvc          checkpointservice.Service
	eventSvc               eventservice.Service
	organizationSvc        organizationservice.Service
	deltaGenerationTimeout time.Duration
	completionTimeout      time.Duration
	queuesProvider         queues.Provider
	workerClient           worker_client.WorkerClient
	workerMetrics          *worker.WorkerCollector
}

func (e *QueueMaintenanceExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeQueueMaintenance)

	// Create and execute the queue maintenance task
	// Note: Queue maintenance is system-wide, orgId is not used
	task := tasks.NewQueueMaintenanceTask(e.log, e.checkpointSvc, e.eventSvc, e.organizationSvc, e.deltaGenerationTimeout, e.completionTimeout, e.queuesProvider, e.workerClient, e.workerMetrics)

	if err := task.Execute(taskCtx); err != nil {
		e.log.WithError(err).Error("Queue maintenance task failed")
	}
}

type VulnerabilitySyncExecutor struct {
	log           logrus.FieldLogger
	scanner       vulnerability.Scanner
	findingSvc    vulnerabilityfindingservice.Service
	checkpointSvc checkpointservice.Service
	eventSvc      eventservice.Service
	// backend is the resolved vulnerability backend whose name is stamped as
	// the source on every finding produced by the sync.
	backend config.VulnerabilityBackend
}

func (e *VulnerabilitySyncExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeVulnerabilitySync)
	checkpoint := &serviceCheckpointAdapter{svc: e.checkpointSvc}
	vulnSync := tasks.NewVulnerabilitySync(e.log, e.scanner, e.findingSvc, checkpoint, e.eventSvc, e.backend)
	vulnSync.Poll(taskCtx)
}

// serviceCheckpointAdapter adapts checkpoint.Service to tasks.CheckpointStore interface.
type serviceCheckpointAdapter struct {
	svc checkpointservice.Service
}

func (a *serviceCheckpointAdapter) Set(ctx context.Context, consumer, key string, value []byte) error {
	st := a.svc.SetCheckpoint(ctx, consumer, key, value)
	return statusToError(st)
}

func (a *serviceCheckpointAdapter) Get(ctx context.Context, consumer, key string) ([]byte, error) {
	data, st := a.svc.GetCheckpoint(ctx, consumer, key)
	return data, statusToError(st)
}

func (a *serviceCheckpointAdapter) GetDatabaseTime(ctx context.Context) (time.Time, error) {
	t, st := a.svc.GetDatabaseTime(ctx)
	return t, statusToError(st)
}

// statusToError converts a domain.Status to an error if it indicates a failure.
func statusToError(st domain.Status) error {
	if st.Code >= 200 && st.Code < 300 {
		return nil
	}
	if st.Code == 404 {
		return flterrors.ErrResourceNotFound
	}
	return fmt.Errorf("%s: %s", st.Reason, st.Message)
}

type DependencySyncGitExecutor struct {
	log              logrus.FieldLogger
	dependencyrefSvc dependencyrefservice.Service
	eventSvc         eventservice.Service
	syncstateSvc     syncstateservice.Service
	cfg              *config.Config
	metrics          *periodicmetrics.DependencySyncCollector
}

func (e *DependencySyncGitExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeDependencySyncGit)
	depSync := tasks.NewDependencySyncGit(e.log, e.dependencyrefSvc, e.eventSvc, e.syncstateSvc, e.cfg, e.metrics)
	depSync.Poll(taskCtx, orgId)
}

type DependencySyncHttpExecutor struct {
	log              logrus.FieldLogger
	dependencyrefSvc dependencyrefservice.Service
	eventSvc         eventservice.Service
	syncstateSvc     syncstateservice.Service
	cfg              *config.Config
	metrics          *periodicmetrics.DependencySyncCollector
}

func (e *DependencySyncHttpExecutor) Execute(ctx context.Context, log logrus.FieldLogger, orgId uuid.UUID) {
	taskCtx := createTaskContext(ctx, PeriodicTaskTypeDependencySyncHttp)
	depSync := tasks.NewDependencySyncHttp(e.log, e.dependencyrefSvc, e.eventSvc, e.syncstateSvc, e.cfg, e.metrics)
	depSync.Poll(taskCtx, orgId)
}

func InitializeTaskExecutors(
	log logrus.FieldLogger,
	repositorySvc repositoryservice.Service,
	fleetSvc fleetservice.Service,
	resourcesyncSvc resourcesyncservice.Service,
	catalogSvc catalogservice.Service,
	deviceSvc deviceservice.Service,
	eventSvc eventservice.Service,
	checkpointSvc checkpointservice.Service,
	labelSyncMappingSvc labelsyncmappingservice.Service,
	organizationSvc organizationservice.Service,
	dependencyrefSvc dependencyrefservice.Service,
	syncstateSvc syncstateservice.Service,
	cfg *config.Config,
	queuesProvider queues.Provider,
	workerClient worker_client.WorkerClient,
	workerMetrics *worker.WorkerCollector,
	findingSvc vulnerabilityfindingservice.Service,
	scanner vulnerability.Scanner,
	depSyncMetrics *periodicmetrics.DependencySyncCollector,
	deltaStore interface {
		ListWaitingPastDeadline(context.Context, int, time.Time) ([]model.DeltaPrepare, error)
	},
	prepareSvc deltaprepare.Service,
	tvSvc templateversionservice.Service,
	endpointBackfill *tasks.DeviceEndpointBackfill,
	localProjectionWorker *localprojection.Worker,
) map[PeriodicTaskType]PeriodicTaskExecutor {
	executors := map[PeriodicTaskType]PeriodicTaskExecutor{
		PeriodicTaskTypeLocalDeviceProjection: &LocalDeviceProjectionExecutor{
			log:    log.WithField("pkg", "local-device-projection"),
			worker: localProjectionWorker,
		},
		PeriodicTaskTypeLocalDeviceReconciliation: &LocalDeviceReconciliationExecutor{
			log:    log.WithField("pkg", "local-device-reconciliation"),
			worker: localProjectionWorker,
		},
		PeriodicTaskTypeRepositoryTester: &RepositoryTesterExecutor{
			log:           log.WithField("pkg", "repository-tester"),
			repositorySvc: repositorySvc,
		},
		PeriodicTaskTypeResourceSync: &ResourceSyncExecutor{
			repositorySvc:   repositorySvc,
			fleetSvc:        fleetSvc,
			resourcesyncSvc: resourcesyncSvc,
			catalogSvc:      catalogSvc,
			log:             log.WithField("pkg", "resource-sync"),
			cfg:             cfg,
		},
		PeriodicTaskTypeDeviceConnection: &DeviceConnectionExecutor{
			log:       log.WithField("pkg", "device-connection"),
			deviceSvc: deviceSvc,
		},
		PeriodicTaskTypeLabelMappingScan: &LabelMappingScanExecutor{
			log:        log.WithField("pkg", "label-sync-mapping-scan"),
			reconciler: labelSyncMappingSvc,
			deviceSvc:  deviceSvc,
			checkpoint: checkpointSvc,
			config:     cfg,
		},
		PeriodicTaskTypeDeviceEndpointBackfill: &DeviceEndpointBackfillExecutor{backfill: endpointBackfill},
		PeriodicTaskTypePackageModeTemplateMigration: &PackageModeTemplateMigrationExecutor{
			log:        log.WithField("pkg", "package-mode-fleet-template-migration"),
			fleetSvc:   fleetSvc,
			deviceSvc:  deviceSvc,
			checkpoint: checkpointSvc,
			config:     cfg,
		},
		PeriodicTaskTypeRolloutDeviceSelection: &RolloutDeviceSelectionExecutor{
			deviceSvc: deviceSvc,
			fleetSvc:  fleetSvc,
			eventSvc:  eventSvc,
			log:       log.WithField("pkg", "rollout-device-selection"),
		},
		PeriodicTaskTypeDisruptionBudget: &DisruptionBudgetExecutor{
			deviceSvc: deviceSvc,
			fleetSvc:  fleetSvc,
			eventSvc:  eventSvc,
			log:       log.WithField("pkg", "disruption-budget"),
		},
		PeriodicTaskTypeEventCleanup: &EventCleanupExecutor{
			log:                  log.WithField("pkg", "event-cleanup"),
			eventSvc:             eventSvc,
			eventRetentionPeriod: cfg.Service.EventRetentionPeriod,
		},
		PeriodicTaskTypeDeltaPrepareDeadline: &DeltaPrepareDeadlineExecutor{
			log:        log.WithField("pkg", "delta-prepare-deadline"),
			deltaStore: deltaStore,
			prepareSvc: prepareSvc,
			fleetSvc:   fleetSvc,
			deviceSvc:  deviceSvc,
			tvSvc:      tvSvc,
			eventSvc:   eventSvc,
		},
		PeriodicTaskTypeQueueMaintenance: &QueueMaintenanceExecutor{
			log:                    log.WithField("pkg", "queue-maintenance"),
			checkpointSvc:          checkpointSvc,
			eventSvc:               eventSvc,
			organizationSvc:        organizationSvc,
			deltaGenerationTimeout: cfg.DeltaGeneration.EffectiveTimeout(),
			completionTimeout:      cfg.DeltaGeneration.EffectiveCompletionTimeout(),
			queuesProvider:         queuesProvider,
			workerClient:           workerClient,
			workerMetrics:          workerMetrics,
		},
	}

	if cfg.VulnerabilityReporting != nil && cfg.VulnerabilityReporting.Enabled && scanner != nil && findingSvc != nil {
		executors[PeriodicTaskTypeVulnerabilitySync] = &VulnerabilitySyncExecutor{
			log:           log.WithField("pkg", "vulnerability-sync"),
			scanner:       scanner,
			findingSvc:    findingSvc,
			checkpointSvc: checkpointSvc,
			eventSvc:      eventSvc,
			backend:       cfg.VulnerabilityReporting.EffectiveBackend(),
		}
	}

	executors[PeriodicTaskTypeDependencySyncGit] = &DependencySyncGitExecutor{
		log:              log.WithField("pkg", "dependency-sync-git"),
		dependencyrefSvc: dependencyrefSvc,
		eventSvc:         eventSvc,
		syncstateSvc:     syncstateSvc,
		cfg:              cfg,
		metrics:          depSyncMetrics,
	}

	executors[PeriodicTaskTypeDependencySyncHttp] = &DependencySyncHttpExecutor{
		log:              log.WithField("pkg", "dependency-sync-http"),
		dependencyrefSvc: dependencyrefSvc,
		eventSvc:         eventSvc,
		syncstateSvc:     syncstateSvc,
		cfg:              cfg,
		metrics:          depSyncMetrics,
	}

	return executors
}
