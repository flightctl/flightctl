package tasks

import (
	"context"
	"net/http"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	dependencyrefservice "github.com/flightctl/flightctl/internal/service/dependencyref"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"
)

func TestPopulateDependencyRefs_Fleet(t *testing.T) {
	okStatus := domain.Status{Code: http.StatusOK}
	orgId := uuid.New()
	fleetName := "test-fleet"
	fleetUID := uuid.New()

	t.Run("When fleet has non-parameterized git and HTTP config it should create fleet-level refs", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		repo := "my-repo"
		revision := "main"
		httpRepo := "http-repo"
		suffix := "/config.yaml"

		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName, Uid: lo.ToPtr(fleetUID.String())},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{
						Config: &[]domain.ConfigProviderSpec{
							makeGitConfigItem(t, "git-cfg", repo, revision),
							makeHttpConfigItem(t, "http-cfg", httpRepo, &suffix),
						},
					},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)

		require.NoError(t, err)
		require.Len(t, capturedRefs, 2)

		refsByResourceKey := map[string]model.DependencyRef{}
		for _, ref := range capturedRefs {
			refsByResourceKey[ref.ResourceKey] = ref
		}

		expectedGitKey := "git:my-repo/main"
		gitRef, ok := refsByResourceKey[expectedGitKey]
		require.True(t, ok)
		assert.Equal(t, "git", gitRef.RefType)
		assert.Equal(t, &fleetName, gitRef.FleetName)
		assert.Equal(t, &fleetUID, gitRef.FleetUID)

		expectedHTTPKey := "http:http-repo/config.yaml"
		httpRef, ok := refsByResourceKey[expectedHTTPKey]
		require.True(t, ok)
		assert.Equal(t, "http", httpRef.RefType)
	})

	t.Run("When fleet has multiple git configs it should produce refs with independent pointers", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{
						Config: &[]domain.ConfigProviderSpec{
							makeGitConfigItem(t, "git-cfg-1", "repo-a", "main"),
							makeGitConfigItem(t, "git-cfg-2", "repo-b", "develop"),
						},
					},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)

		require.NoError(t, err)
		require.Len(t, capturedRefs, 2)

		// Each ref must have its own DeviceName pointer, not shared.
		require.NotSame(t, capturedRefs[0].DeviceName, capturedRefs[1].DeviceName)
		require.NotSame(t, capturedRefs[0].FleetName, capturedRefs[1].FleetName)
	})

	t.Run("When fleet has parameterized git revision it should skip that ref", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{
						Config: &[]domain.ConfigProviderSpec{
							makeGitConfigItem(t, "git-cfg", "my-repo", "{{ .metadata.labels.branch }}"),
						},
					},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)

		require.NoError(t, err)
		assert.Empty(t, capturedRefs)
	})

	t.Run("When fleet has non-parameterized secret config it should create fleet-level ref", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{
						Config: &[]domain.ConfigProviderSpec{
							makeSecretConfigItem(t, "secret-cfg", "prod", "db-creds"),
						},
					},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)

		require.NoError(t, err)
		require.Len(t, capturedRefs, 1)
		assert.Equal(t, "secret", capturedRefs[0].RefType)
		assert.Equal(t, "secret:prod/db-creds", capturedRefs[0].ResourceKey)
	})

	t.Run("When fleet has parameterized secret namespace it should skip that ref", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{
						Config: &[]domain.ConfigProviderSpec{
							makeSecretConfigItem(t, "secret-cfg", "{{ .metadata.labels.ns }}", "db-creds"),
						},
					},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)

		require.NoError(t, err)
		assert.Empty(t, capturedRefs)
	})

	t.Run("When fleet has parameterized secret name it should skip that ref", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{
						Config: &[]domain.ConfigProviderSpec{
							makeSecretConfigItem(t, "secret-cfg", "prod", "{{ .metadata.labels.secret }}"),
						},
					},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)

		require.NoError(t, err)
		assert.Empty(t, capturedRefs)
	})

	t.Run("When fleet has parameterized HTTP suffix it should skip that ref", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		paramSuffix := "/{{ .metadata.labels.env }}/config.json"
		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{
						Config: &[]domain.ConfigProviderSpec{
							makeHttpConfigItem(t, "http-cfg", "http-repo", &paramSuffix),
						},
					},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)

		require.NoError(t, err)
		assert.Empty(t, capturedRefs)
	})

	t.Run("When fleet has static HTTP suffix it should create fleet-level ref", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		suffix := "/config.json"
		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{
						Config: &[]domain.ConfigProviderSpec{
							makeHttpConfigItem(t, "http-cfg", "http-repo", &suffix),
						},
					},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)

		require.NoError(t, err)
		require.Len(t, capturedRefs, 1)
		assert.Equal(t, "http", capturedRefs[0].RefType)
		assert.Equal(t, "http:http-repo/config.json", capturedRefs[0].ResourceKey)
	})

	t.Run("When fleet has nil HTTP suffix it should create fleet-level ref with empty suffix", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{
						Config: &[]domain.ConfigProviderSpec{
							makeHttpConfigItem(t, "http-cfg", "http-repo", nil),
						},
					},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)

		require.NoError(t, err)
		require.Len(t, capturedRefs, 1)
		assert.Equal(t, "http", capturedRefs[0].RefType)
		assert.Equal(t, "http:http-repo/", capturedRefs[0].ResourceKey)
	})

	t.Run("When fleet has no config it should replace with empty refs", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: &fleetName},
			Spec: domain.FleetSpec{
				Template: struct {
					Metadata *domain.ObjectMeta "json:\"metadata,omitempty\""
					Spec     domain.DeviceSpec  "json:\"spec\""
				}{
					Spec: domain.DeviceSpec{Config: nil},
				},
			},
		}

		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).Return(fleet, okStatus)
		mockDependencyRefSvc.EXPECT().ReplaceDependencyRefsByFleet(gomock.Any(), orgId, fleetName, gomock.Len(0)).Return(okStatus)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForFleet(context.Background(), fleetName)
		require.NoError(t, err)
	})
}

func TestPopulateDependencyRefs_StandaloneDevice(t *testing.T) {
	okStatus := domain.Status{Code: http.StatusOK}
	orgId := uuid.New()
	deviceName := "standalone-device"

	t.Run("When standalone device has git config it should create device-level refs", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		repo := "my-repo"
		revision := "main"
		device := &domain.Device{
			Metadata: domain.ObjectMeta{
				Name:  &deviceName,
				Owner: nil,
			},
			Spec: &domain.DeviceSpec{
				Config: &[]domain.ConfigProviderSpec{
					makeGitConfigItem(t, "git-cfg", repo, revision),
				},
			},
		}

		mockDeviceSvc.EXPECT().GetDevice(gomock.Any(), orgId, deviceName).Return(device, okStatus)

		var capturedRefs []model.DependencyRef
		mockDependencyRefSvc.EXPECT().ReplaceStandaloneDeviceDependencyRefs(gomock.Any(), orgId, deviceName, gomock.Any()).DoAndReturn(
			func(_ context.Context, _ uuid.UUID, _ string, refs []model.DependencyRef) domain.Status {
				capturedRefs = refs
				return okStatus
			},
		)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForDevice(context.Background(), deviceName)

		require.NoError(t, err)
		require.Len(t, capturedRefs, 1)
		assert.Equal(t, "git", capturedRefs[0].RefType)
		assert.Equal(t, "git:my-repo/main", capturedRefs[0].ResourceKey)
		assert.Equal(t, lo.ToPtr(""), capturedRefs[0].FleetName)
		assert.Equal(t, &deviceName, capturedRefs[0].DeviceName)
	})

	t.Run("When device is fleet-owned it should clean up standalone refs", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		owner := "Fleet/my-fleet"
		device := &domain.Device{
			Metadata: domain.ObjectMeta{
				Name:     &deviceName,
				Owner:    &owner,
				OwnerUid: lo.ToPtr(uuid.NewString()),
			},
			Spec: &domain.DeviceSpec{
				Config: &[]domain.ConfigProviderSpec{
					makeGitConfigItem(t, "git-cfg", "my-repo", "main"),
				},
			},
		}

		mockDeviceSvc.EXPECT().GetDevice(gomock.Any(), orgId, deviceName).Return(device, okStatus)
		mockDependencyRefSvc.EXPECT().ReplaceStandaloneDeviceDependencyRefs(gomock.Any(), orgId, deviceName, gomock.Nil()).Return(okStatus)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForDevice(context.Background(), deviceName)
		require.NoError(t, err)
	})

	t.Run("When standalone device has no config it should replace with empty refs", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		device := &domain.Device{
			Metadata: domain.ObjectMeta{
				Name:  &deviceName,
				Owner: nil,
			},
			Spec: &domain.DeviceSpec{Config: nil},
		}

		mockDeviceSvc.EXPECT().GetDevice(gomock.Any(), orgId, deviceName).Return(device, okStatus)
		mockDependencyRefSvc.EXPECT().ReplaceStandaloneDeviceDependencyRefs(gomock.Any(), orgId, deviceName, gomock.Len(0)).Return(okStatus)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.PopulateForDevice(context.Background(), deviceName)
		require.NoError(t, err)
	})
}

func TestPopulateDependencyRefs_Deletion(t *testing.T) {
	okStatus := domain.Status{Code: http.StatusOK}
	orgId := uuid.New()

	t.Run("When fleet is deleted it should delete all fleet refs", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		fleetName := "deleted-fleet"
		event := domain.Event{
			Reason:         domain.EventReasonResourceDeleted,
			InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: fleetName},
		}

		mockDependencyRefSvc.EXPECT().DeleteDependencyRefsByFleet(gomock.Any(), orgId, fleetName).Return(okStatus)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.HandleDeletion(context.Background(), event)
		require.NoError(t, err)
	})

	t.Run("When device is deleted it should delete all refs for that device", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()
		mockFleetSvc := fleetservice.NewMockService(ctrl)
		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockDependencyRefSvc := dependencyrefservice.NewMockService(ctrl)

		deviceName := "deleted-device"
		event := domain.Event{
			Reason:         domain.EventReasonResourceDeleted,
			InvolvedObject: domain.ObjectReference{Kind: domain.DeviceKind, Name: deviceName},
		}

		mockDependencyRefSvc.EXPECT().DeleteDependencyRefsByDevice(gomock.Any(), orgId, deviceName).Return(okStatus)

		logic := NewPopulateDependencyRefsLogic(logrus.New(), mockFleetSvc, mockDeviceSvc, mockDependencyRefSvc, orgId)
		err := logic.HandleDeletion(context.Background(), event)
		require.NoError(t, err)
	})
}

func TestShouldPopulateDependencyRefs(t *testing.T) {
	log := logrus.New()

	t.Run("When fleet template is updated it should return true", func(t *testing.T) {
		event := domain.Event{
			Reason:         domain.EventReasonResourceUpdated,
			InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: "f"},
			Details:        makeUpdateDetails(t, domain.SpecTemplate),
		}
		assert.True(t, shouldPopulateDependencyRefs(context.Background(), event, log))
	})

	t.Run("When fleet is created it should return true", func(t *testing.T) {
		event := domain.Event{
			Reason:         domain.EventReasonResourceCreated,
			InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: "f"},
		}
		assert.True(t, shouldPopulateDependencyRefs(context.Background(), event, log))
	})

	t.Run("When fleet is deleted it should return true", func(t *testing.T) {
		event := domain.Event{
			Reason:         domain.EventReasonResourceDeleted,
			InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: "f"},
		}
		assert.True(t, shouldPopulateDependencyRefs(context.Background(), event, log))
	})

	t.Run("When device spec is updated it should return true", func(t *testing.T) {
		event := domain.Event{
			Reason:         domain.EventReasonResourceUpdated,
			InvolvedObject: domain.ObjectReference{Kind: domain.DeviceKind, Name: "d"},
			Details:        makeUpdateDetails(t, domain.Spec),
		}
		assert.True(t, shouldPopulateDependencyRefs(context.Background(), event, log))
	})

	t.Run("When device is created it should return true", func(t *testing.T) {
		event := domain.Event{
			Reason:         domain.EventReasonResourceCreated,
			InvolvedObject: domain.ObjectReference{Kind: domain.DeviceKind, Name: "d"},
		}
		assert.True(t, shouldPopulateDependencyRefs(context.Background(), event, log))
	})

	t.Run("When device is deleted it should return true", func(t *testing.T) {
		event := domain.Event{
			Reason:         domain.EventReasonResourceDeleted,
			InvolvedObject: domain.ObjectReference{Kind: domain.DeviceKind, Name: "d"},
		}
		assert.True(t, shouldPopulateDependencyRefs(context.Background(), event, log))
	})

	t.Run("When device labels are updated it should return false", func(t *testing.T) {
		event := domain.Event{
			Reason:         domain.EventReasonResourceUpdated,
			InvolvedObject: domain.ObjectReference{Kind: domain.DeviceKind, Name: "d"},
			Details:        makeUpdateDetails(t, domain.Labels),
		}
		assert.False(t, shouldPopulateDependencyRefs(context.Background(), event, log))
	})

	t.Run("When repository is updated it should return false", func(t *testing.T) {
		event := domain.Event{
			Reason:         domain.EventReasonResourceUpdated,
			InvolvedObject: domain.ObjectReference{Kind: domain.RepositoryKind, Name: "r"},
		}
		assert.False(t, shouldPopulateDependencyRefs(context.Background(), event, log))
	})
}

func TestCollectConfigRefs_DeduplicatesByResourceKey(t *testing.T) {
	const (
		testFleet = "my-fleet"
		repo      = "my-repo"
		revision  = "main"
	)

	t.Run("When two git configs share repo and target it should produce one ref", func(t *testing.T) {
		config := &[]domain.ConfigProviderSpec{
			makeGitConfigItem(t, "app-config", repo, revision),
			makeGitConfigItem(t, "infra-config", repo, revision),
		}

		refs := collectConfigRefs(logrus.New(), config, testFleet, "")

		require.Len(t, refs, 1)
		assert.Equal(t, "git:my-repo/main", refs[0].ResourceKey)
		assert.ElementsMatch(t, model.StringArray{"app-config", "infra-config"}, refs[0].ConfigProviderNames)
	})

	t.Run("When two HTTP configs share repo and suffix it should produce one ref", func(t *testing.T) {
		suffix := "/data.json"
		config := &[]domain.ConfigProviderSpec{
			makeHttpConfigItem(t, "http-alpha", "http-repo", &suffix),
			makeHttpConfigItem(t, "http-beta", "http-repo", &suffix),
		}

		refs := collectConfigRefs(logrus.New(), config, testFleet, "")

		require.Len(t, refs, 1)
		assert.Equal(t, "http:http-repo/data.json", refs[0].ResourceKey)
	})

	t.Run("When two secret configs share namespace and name it should produce one ref", func(t *testing.T) {
		config := &[]domain.ConfigProviderSpec{
			makeSecretConfigItem(t, "secret-a", "prod", "db-creds"),
			makeSecretConfigItem(t, "secret-b", "prod", "db-creds"),
		}

		refs := collectConfigRefs(logrus.New(), config, testFleet, "")

		require.Len(t, refs, 1)
		assert.Equal(t, "secret:prod/db-creds", refs[0].ResourceKey)
	})

	t.Run("When configs have distinct resource keys it should produce all refs", func(t *testing.T) {
		config := &[]domain.ConfigProviderSpec{
			makeGitConfigItem(t, "cfg-a", "repo-a", "main"),
			makeGitConfigItem(t, "cfg-b", "repo-b", "main"),
		}

		refs := collectConfigRefs(logrus.New(), config, testFleet, "")

		require.Len(t, refs, 2)
		keys := make(map[string]bool, len(refs))
		for _, r := range refs {
			keys[r.ResourceKey] = true
		}
		assert.True(t, keys["git:repo-a/main"])
		assert.True(t, keys["git:repo-b/main"])
	})
}

// TestCollectConfigRefs_DuplicateNameWarning verifies that collectConfigRefs
// emits exactly one warning per duplicated config provider name, ensuring
// pre-existing specs with duplicates are surfaced without flooding logs.
func TestCollectConfigRefs_DuplicateNameWarning(t *testing.T) {
	const (
		testFleet  = "my-fleet"
		testBranch = "main"
		dupName    = "dup"
		repoA      = "repo-a"
		repoB      = "repo-b"
		repoC      = "repo-c"
		gitCfg     = "git-cfg"
		httpCfg    = "http-cfg"
	)
	httpSuffix := "/config.yaml"

	newTestLogger := func() (*logrus.Logger, *logHook) {
		logger := logrus.New()
		logger.SetLevel(logrus.WarnLevel)
		hook := &logHook{}
		logger.AddHook(hook)
		return logger, hook
	}

	t.Run("When configs have duplicate names it should log a warning", func(t *testing.T) {
		logger, hook := newTestLogger()

		config := &[]domain.ConfigProviderSpec{
			makeGitConfigItem(t, dupName, repoA, testBranch),
			makeHttpConfigItem(t, dupName, repoB, &httpSuffix),
		}

		refs := collectConfigRefs(logger, config, testFleet, "")

		require.Len(t, refs, 2, "both refs should still be collected")
		require.Len(t, hook.entries, 1, "expected exactly one warning for the duplicate")
		assert.Contains(t, hook.entries[0].Message, "duplicate name")
		assert.Contains(t, hook.entries[0].Message, dupName)
	})

	t.Run("When configs have unique names it should not log any warning", func(t *testing.T) {
		logger, hook := newTestLogger()

		config := &[]domain.ConfigProviderSpec{
			makeGitConfigItem(t, gitCfg, repoA, testBranch),
			makeHttpConfigItem(t, httpCfg, repoB, &httpSuffix),
		}

		refs := collectConfigRefs(logger, config, testFleet, "")

		require.Len(t, refs, 2)
		assert.Empty(t, hook.entries, "no warnings expected for unique names")
	})

	t.Run("When three configs share a name it should log exactly one warning", func(t *testing.T) {
		logger, hook := newTestLogger()

		config := &[]domain.ConfigProviderSpec{
			makeGitConfigItem(t, dupName, repoA, testBranch),
			makeGitConfigItem(t, dupName, repoB, testBranch),
			makeGitConfigItem(t, dupName, repoC, testBranch),
		}

		refs := collectConfigRefs(logger, config, testFleet, "")

		require.Len(t, refs, 3)
		assert.Len(t, hook.entries, 1, "expected one warning per unique duplicate name")
	})
}

// logHook captures logrus entries for test assertions.
type logHook struct {
	entries []logrus.Entry
}

// Levels returns all log levels so the hook captures every entry.
func (h *logHook) Levels() []logrus.Level {
	return logrus.AllLevels
}

// Fire appends the log entry to the hook's slice for later assertion.
func (h *logHook) Fire(entry *logrus.Entry) error {
	h.entries = append(h.entries, *entry)
	return nil
}

// makeUpdateDetails builds an EventDetails with ResourceUpdated type for the given fields.
func makeUpdateDetails(t *testing.T, fields ...domain.ResourceUpdatedDetailsUpdatedFields) *domain.EventDetails {
	t.Helper()
	details := domain.ResourceUpdatedDetails{
		DetailType:    domain.ResourceUpdated,
		UpdatedFields: fields,
	}
	ed := domain.EventDetails{}
	require.NoError(t, ed.FromResourceUpdatedDetails(details))
	return &ed
}

func TestLinkToFleet(t *testing.T) {
	t.Run("When the fleet UID is invalid it should return an error", func(t *testing.T) {
		refs := []model.DependencyRef{{}}
		err := linkToFleet(refs, domain.OwnerRef{Kind: domain.FleetKind, Name: "fleet", UID: "not-a-uuid"})
		require.Error(t, err)
	})

	t.Run("When the fleet UID is empty it should leave the references unlinked", func(t *testing.T) {
		refs := []model.DependencyRef{{}}
		require.NoError(t, linkToFleet(refs, domain.OwnerRef{Kind: domain.FleetKind, Name: "fleet"}))
		require.Nil(t, refs[0].FleetUID)
	})

	t.Run("When the fleet UID is valid it should set it on every reference", func(t *testing.T) {
		uid := uuid.New()
		refs := []model.DependencyRef{{}, {}}
		require.NoError(t, linkToFleet(refs, domain.OwnerRef{Kind: domain.FleetKind, Name: "fleet", UID: uid.String()}))
		for _, ref := range refs {
			require.NotNil(t, ref.FleetUID)
			require.Equal(t, uid, *ref.FleetUID)
		}
	})
}
