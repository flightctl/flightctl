package periodic

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/deviceendpoint"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/tasks/packagemode"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/mock/gomock"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestMergeTasksWithConfig(t *testing.T) {
	defaultResourceSyncInterval := periodicTasks[PeriodicTaskTypeResourceSync].Interval

	tests := []struct {
		name                         string
		configJSON                   string
		expectedResourceSyncInterval time.Duration
	}{
		{
			name:                         "nil config returns defaults",
			configJSON:                   "",
			expectedResourceSyncInterval: defaultResourceSyncInterval,
		},
		{
			name:                         "empty config returns defaults",
			configJSON:                   `{}`,
			expectedResourceSyncInterval: defaultResourceSyncInterval,
		},
		{
			name:                         "nil periodic config returns defaults",
			configJSON:                   `{"periodic": null}`,
			expectedResourceSyncInterval: defaultResourceSyncInterval,
		},
		{
			name: "zero interval returns defaults",
			configJSON: `{
				"periodic": {
					"tasks": {
						"resourceSync": {
							"schedule": {
								"interval": "0s"
							}
						}
					}
				}
			}`,
			expectedResourceSyncInterval: defaultResourceSyncInterval,
		},
		{
			name: "custom interval overrides default",
			configJSON: `{
				"periodic": {
					"tasks": {
						"resourceSync": {
							"schedule": {
								"interval": "7m"
							}
						}
					}
				}
			}`,
			expectedResourceSyncInterval: 7 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg *config.Config
			if tt.configJSON != "" {
				cfg = &config.Config{}
				err := json.Unmarshal([]byte(tt.configJSON), cfg)
				require.NoError(t, err)
			}

			result := MergeTasksWithConfig(cfg)

			require.NotNil(t, result)
			require.Contains(t, result, PeriodicTaskTypeResourceSync)
			require.Equal(t, tt.expectedResourceSyncInterval, result[PeriodicTaskTypeResourceSync].Interval)

			for taskType, defaultMeta := range periodicTasks {
				if taskType == PeriodicTaskTypeVulnerabilitySync {
					require.NotContains(t, result, taskType)
					continue
				}
				require.Contains(t, result, taskType)
				if taskType != PeriodicTaskTypeResourceSync {
					require.Equal(t, defaultMeta.Interval, result[taskType].Interval)
				}
			}
		})
	}
}

func TestMergeTasksWithConfig_DependencySync(t *testing.T) {
	defaultDependencySyncInterval := periodicTasks[PeriodicTaskTypeDependencySyncGit].Interval

	tests := []struct {
		name             string
		configJSON       string
		expectedInterval time.Duration
	}{
		{
			name:             "When no override is configured it should retain the default interval",
			configJSON:       `{}`,
			expectedInterval: defaultDependencySyncInterval,
		},
		{
			name: "When interval is zero it should retain the default interval",
			configJSON: `{
				"periodic": {
					"tasks": {
						"dependencySync": {
							"schedule": {
								"interval": "0s"
							}
						}
					}
				}
			}`,
			expectedInterval: defaultDependencySyncInterval,
		},
		{
			name: "When a custom interval is configured it should apply to both dependency-sync-git and dependency-sync-http",
			configJSON: `{
				"periodic": {
					"tasks": {
						"dependencySync": {
							"schedule": {
								"interval": "5s"
							}
						}
					}
				}
			}`,
			expectedInterval: 5 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{}
			require.NoError(t, json.Unmarshal([]byte(tt.configJSON), cfg))

			result := MergeTasksWithConfig(cfg)

			require.Contains(t, result, PeriodicTaskTypeDependencySyncGit)
			require.Contains(t, result, PeriodicTaskTypeDependencySyncHttp)
			require.Equal(t, tt.expectedInterval, result[PeriodicTaskTypeDependencySyncGit].Interval)
			require.Equal(t, tt.expectedInterval, result[PeriodicTaskTypeDependencySyncHttp].Interval)
		})
	}
}

func TestMergeTasksWithConfig_VulnerabilitySync(t *testing.T) {
	tests := []struct {
		name       string
		configJSON string
		expectTask bool
	}{
		{
			name:       "When config is nil it should exclude vulnerability-sync",
			configJSON: "",
			expectTask: false,
		},
		{
			name:       "When VulnerabilityReporting is nil it should exclude vulnerability-sync",
			configJSON: `{}`,
			expectTask: false,
		},
		{
			name:       "When VulnerabilityReporting is disabled it should exclude vulnerability-sync",
			configJSON: `{"vulnerabilityReporting": {"enabled": false}}`,
			expectTask: false,
		},
		{
			name:       "When VulnerabilityReporting is enabled it should include vulnerability-sync with default interval",
			configJSON: `{"vulnerabilityReporting": {"enabled": true}}`,
			expectTask: true,
		},
		{
			name:       "When VulnerabilityReporting is enabled with custom interval it should use custom interval",
			configJSON: `{"vulnerabilityReporting": {"enabled": true, "syncInterval": "30m"}}`,
			expectTask: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg *config.Config
			if tt.configJSON != "" {
				cfg = &config.Config{}
				err := json.Unmarshal([]byte(tt.configJSON), cfg)
				require.NoError(t, err)
			}

			result := MergeTasksWithConfig(cfg)

			if tt.expectTask {
				require.Contains(t, result, PeriodicTaskTypeVulnerabilitySync)
			} else {
				require.NotContains(t, result, PeriodicTaskTypeVulnerabilitySync)
			}
		})
	}
}

func TestDeltaPrepareDeadlineTaskMetadata(t *testing.T) {
	meta, ok := periodicTasks[PeriodicTaskTypeDeltaPrepareDeadline]
	require.True(t, ok)
	require.True(t, meta.SystemWide)
	require.Equal(t, time.Minute, meta.Interval)
	require.Contains(t, MergeTasksWithConfig(nil), PeriodicTaskTypeDeltaPrepareDeadline)
}

func TestLabelMappingScanTaskMetadataAndConfiguration(t *testing.T) {
	meta, ok := periodicTasks[PeriodicTaskTypeLabelMappingScan]
	require.True(t, ok)
	require.False(t, meta.SystemWide)
	require.Equal(t, config.DefaultLabelMappingScanTaskInterval, meta.Interval)
	require.Contains(t, MergeTasksWithConfig(nil), PeriodicTaskTypeLabelMappingScan)

	defaults := labelMappingScanConfigFromConfig(config.NewDefault())
	require.Equal(t, 1000, defaults.PageSize)
	require.Equal(t, 30*time.Second, defaults.TimeBudget)

	cfg := &config.Config{}
	require.NoError(t, json.Unmarshal([]byte(`{
		"periodic": {"tasks": {"labelMappingScan": {
			"schedule": {"interval": "7m"},
			"pageSize": 250,
			"timeBudget": "15s"
		}}}
	}`), cfg))

	configured := MergeTasksWithConfig(cfg)[PeriodicTaskTypeLabelMappingScan]
	require.Equal(t, 7*time.Minute, configured.Interval)
	taskConfig := labelMappingScanConfigFromConfig(cfg)
	require.Equal(t, 250, taskConfig.PageSize)
	require.Equal(t, 15*time.Second, taskConfig.TimeBudget)
}

func TestDeviceEndpointBackfillTaskMetadataAndConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configJSON string
		interval   time.Duration
		pageSize   int32
		timeBudget time.Duration
	}{
		{"When periodic settings are absent it should use defaults", "", time.Minute, 100, 10 * time.Second},
		{"When the task is omitted it should use defaults", `{"periodic":{}}`, time.Minute, 100, 10 * time.Second},
		{"When all settings are configured it should use them", `{"periodic":{"tasks":{"deviceEndpointBackfill":{"schedule":{"interval":"30s"},"pageSize":250,"timeBudget":"15s"}}}}`, 30 * time.Second, 250, 15 * time.Second},
		{"When only the page size is set it should keep the other defaults", `{"periodic":{"tasks":{"deviceEndpointBackfill":{"pageSize":20}}}}`, time.Minute, 20, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg *config.Config
			if tc.configJSON != "" {
				require.NoError(t, json.Unmarshal([]byte(tc.configJSON), &cfg))
			}
			meta, ok := MergeTasksWithConfig(cfg)[PeriodicTaskTypeDeviceEndpointBackfill]
			require.True(t, ok)
			require.False(t, meta.SystemWide)
			require.Equal(t, tc.interval, meta.Interval)
			require.Equal(t, config.DeviceEndpointBackfillConfig{PageSize: tc.pageSize, TimeBudget: tc.timeBudget}, cfg.GetDeviceEndpointBackfillConfig())
		})
	}
}

func TestDeviceEndpointBackfillExecutorWithTraceEnforcement(t *testing.T) {
	// Surface trace enforcement as a query error so a regression cannot exit the test process.
	t.Setenv("GORM_TRACE_ENFORCE_FATAL", "")
	previousProvider := otel.GetTracerProvider()
	provider := sdktrace.NewTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		require.NoError(t, provider.Shutdown(context.Background()))
	})

	db, err := gorm.Open(postgres.Open("host=localhost"), &gorm.Config{DryRun: true, DisableAutomaticPing: true})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.Use(store.NewTraceContextEnforcer()))

	ctrl := gomock.NewController(t)
	checkpoints := checkpointservice.NewMockService(ctrl)
	devices := deviceservice.NewMockService(ctrl)
	orgID := uuid.Nil
	key := "org/" + orgID.String()
	missing := domain.StatusResourceNotFound("Checkpoint", "missing")
	gomock.InOrder(
		checkpoints.EXPECT().GetCheckpoint(gomock.Any(), gomock.Any(), key).Return(nil, missing),
		checkpoints.EXPECT().GetCheckpoint(gomock.Any(), gomock.Any(), "cutoff").Return(nil, missing),
		checkpoints.EXPECT().GetCheckpoint(gomock.Any(), gomock.Any(), "worker-compatible").Return([]byte("true"), domain.StatusOK()),
		checkpoints.EXPECT().GetDatabaseTime(gomock.Any()).Return(time.Now().UTC(), domain.StatusOK()),
		checkpoints.EXPECT().CompareAndSetCheckpoint(gomock.Any(), gomock.Any(), "cutoff", nil, gomock.Any()).Return(true, domain.StatusOK()),
		devices.EXPECT().ListDevices(gomock.Any(), orgID, gomock.Any(), nil).Return(&domain.DeviceList{}, domain.StatusOK()),
		checkpoints.EXPECT().CompareAndSetCheckpoint(gomock.Any(), gomock.Any(), key, nil, []byte(`{"complete":true}`)).Return(true, domain.StatusOK()),
	)
	backfill, err := tasks.NewDeviceEndpointBackfill(devices, checkpoints, events.NewMockService(ctrl), deviceendpoint.NewStore(db).CheckReady, config.NewDefault().GetDeviceEndpointBackfillConfig())
	require.NoError(t, err)
	(&DeviceEndpointBackfillExecutor{backfill: backfill}).Execute(t.Context(), logrus.New(), orgID)
}

func TestPackageModeTemplateMigrationTaskMetadataAndConfiguration(t *testing.T) {
	merged := MergeTasksWithConfig(nil)
	meta, ok := merged[PeriodicTaskTypePackageModeTemplateMigration]
	require.True(t, ok, "the migration task must be registered alongside the other periodic tasks")
	require.Equal(t, config.DefaultPackageModeTemplateMigrationInterval, meta.Interval)
	require.False(t, meta.SystemWide, "the migration runs per organization")

	t.Run("When nothing is configured it should use the documented defaults", func(t *testing.T) {
		resolved := packageModeTemplateMigrationConfigFromConfig(&config.Config{})
		require.Equal(t, int32(config.DefaultPackageModeTemplateMigrationPageSize), resolved.PageSize)
		require.Equal(t, config.DefaultPackageModeTemplateMigrationBatchSize, resolved.BatchSize)
		require.Equal(t, config.DefaultPackageModeTemplateMigrationTimeBudget, resolved.TimeBudget)
		require.False(t, resolved.DryRun)
	})

	t.Run("When a nil config is supplied it should still resolve defaults", func(t *testing.T) {
		resolved := packageModeTemplateMigrationConfigFromConfig(nil)
		require.Equal(t, int32(config.DefaultPackageModeTemplateMigrationPageSize), resolved.PageSize)
	})

	t.Run("When the task is configured it should use every configured setting", func(t *testing.T) {
		cfg := &config.Config{}
		require.NoError(t, json.Unmarshal([]byte(`{
			"periodic": {"tasks": {"packageModeTemplateMigration": {
				"schedule": {"interval": "9m"},
				"pageSize": 25,
				"batchSize": 5,
				"timeBudget": "12s",
				"dryRun": true
			}}}
		}`), cfg))

		configured := MergeTasksWithConfig(cfg)[PeriodicTaskTypePackageModeTemplateMigration]
		require.Equal(t, 9*time.Minute, configured.Interval,
			"a configured poll interval must reach the scheduler, not just the configuration file")

		resolved := packageModeTemplateMigrationConfigFromConfig(cfg)
		require.Equal(t, int32(25), resolved.PageSize)
		require.Equal(t, 5, resolved.BatchSize)
		require.Equal(t, 12*time.Second, resolved.TimeBudget)
		require.True(t, resolved.DryRun)
	})
}

func TestPackageModeTemplateMigrationEnablementAndReverseConfiguration(t *testing.T) {
	resolve := func(t *testing.T, raw string) packagemode.PackageModeTemplateMigrationConfig {
		t.Helper()
		cfg := &config.Config{}
		require.NoError(t, json.Unmarshal([]byte(raw), cfg))
		return packageModeTemplateMigrationConfigFromConfig(cfg)
	}

	t.Run("When nothing disables the task it should run", func(t *testing.T) {
		require.False(t, packageModeTemplateMigrationConfigFromConfig(&config.Config{}).Disabled)
		require.False(t, resolve(t, `{"periodic":{"tasks":{"packageModeTemplateMigration":{"pageSize":25}}}}`).Disabled)
	})

	t.Run("When the task is explicitly enabled it should run", func(t *testing.T) {
		require.False(t, resolve(t, `{"periodic":{"tasks":{"packageModeTemplateMigration":{"enabled":true}}}}`).Disabled)
	})

	t.Run("When the task is disabled it should be switched off", func(t *testing.T) {
		require.True(t, resolve(t, `{"periodic":{"tasks":{"packageModeTemplateMigration":{"enabled":false}}}}`).Disabled)
	})

	t.Run("When reverse is off it should stay a forward run", func(t *testing.T) {
		resolved := resolve(t, `{"periodic":{"tasks":{"packageModeTemplateMigration":{
			"reverse":{"target":"literal","operationId":"op-1"}}}}}`)
		require.False(t, resolved.Reverse)
		require.Empty(t, resolved.ReverseTarget)
		require.Empty(t, resolved.OperationID)
	})

	t.Run("When reverse is on it should carry the target and operation", func(t *testing.T) {
		resolved := resolve(t, `{"periodic":{"tasks":{"packageModeTemplateMigration":{
			"reverse":{"enabled":true,"target":"literal","operationId":"op-1"}}}}}`)
		require.True(t, resolved.Reverse)
		require.Equal(t, packagemode.OsGuardTargetLiteral, resolved.ReverseTarget)
		require.Equal(t, "op-1", resolved.OperationID)
	})

	t.Run("When the reverse target is unusable the task should refuse to run", func(t *testing.T) {
		resolved := resolve(t, `{"periodic":{"tasks":{"packageModeTemplateMigration":{
			"reverse":{"enabled":true,"target":"sideways","operationId":"op-1"}}}}}`)
		ctrl := gomock.NewController(t)
		// Both services have to be present: the constructor rejects a missing
		// one before it ever looks at the reverse target, so passing nil here
		// would let this case pass with reverse-target validation removed.
		_, err := packagemode.NewPackageModeFleetTemplateMigrationTask(
			fleetservice.NewMockService(ctrl), checkpointservice.NewMockService(ctrl), resolved, nil)
		require.Error(t, err, "a bad reverse target must not silently fall back to a forward run")
		require.ErrorContains(t, err, "reverse target",
			"the error must name the reverse target, not a missing service")
	})

	t.Run("When a service is missing the task should refuse to run", func(t *testing.T) {
		resolved := resolve(t, `{"periodic":{"tasks":{"packageModeTemplateMigration":{
			"reverse":{"enabled":true,"target":"literal","operationId":"op-1"}}}}}`)
		ctrl := gomock.NewController(t)

		_, err := packagemode.NewPackageModeFleetTemplateMigrationTask(
			fleetservice.NewMockService(ctrl), nil, resolved, nil)
		require.ErrorContains(t, err, "checkpoint service")

		_, err = packagemode.NewPackageModeFleetTemplateMigrationTask(
			nil, checkpointservice.NewMockService(ctrl), resolved, nil)
		require.ErrorContains(t, err, "fleet service")
	})
}
