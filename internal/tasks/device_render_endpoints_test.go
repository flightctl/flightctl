package tasks

import (
	"context"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/registryconfig"
	catalogservice "github.com/flightctl/flightctl/internal/service/catalog"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/firmware"
	"github.com/flightctl/flightctl/internal/store/deviceendpoint"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type endpointRecording struct {
	attempt  uuid.UUID
	kind     string
	seeds    []string
	found    []string
	complete bool
	records  int
}

func (r *endpointRecording) Begin(_ context.Context, _ uuid.UUID, _ *domain.Device, kind string, seeds []string) (uuid.UUID, error) {
	r.kind, r.seeds = kind, seeds
	r.attempt = uuid.New()
	return r.attempt, nil
}

func (r *endpointRecording) Record(_ context.Context, _ uuid.UUID, _ *domain.Device, _ string, _ uuid.UUID, endpoints []string, complete bool) error {
	r.found, r.complete = endpoints, complete
	r.records++
	return nil
}

func TestDeviceRenderSeedsEndpointsBeforeCatalogFailure(t *testing.T) {
	orgID := uuid.New()
	const name = "device"
	device := makeDeviceWithCatalogRef(name, "catalog", "missing", "1")
	device.Spec.Applications = registrySpec(t, `{"applications":[{"name":"vm","appType":"vm","inline":[]},{"name":"app","appType":"container","image":"busybox:latest"},{"name":"chart","appType":"helm","image":"oci://charts.example:5000/team/chart:1"}]}`).Applications
	ctrl := gomock.NewController(t)
	devices := deviceservice.NewMockService(ctrl)
	catalog := catalogservice.NewMockService(ctrl)
	recording := &endpointRecording{}
	devices.EXPECT().GetDevice(gomock.Any(), orgID, name).Return(device, statusOK)
	catalog.EXPECT().GetCatalogItem(gomock.Any(), orgID, "catalog", "missing").DoAndReturn(func(context.Context, uuid.UUID, string, string) (*domain.CatalogItem, domain.Status) {
		require.Equal(t, deviceendpoint.OCI, recording.kind)
		require.Equal(t, []string{"charts.example:5000", "docker.io"}, recording.seeds)
		return nil, domain.StatusResourceNotFound(domain.CatalogItemKind, "missing")
	})
	devices.EXPECT().ReplaceDeviceRepositoryRefsIfCurrent(gomock.Any(), orgID, name, gomock.Any(), gomock.Any()).Return(firmware.RepositoryRefsReplaced, statusOK)
	devices.EXPECT().SetDeviceServiceConditions(gomock.Any(), orgID, name, gomock.Any()).Return(statusOK)
	devices.EXPECT().UpdateServerSideDeviceStatus(gomock.Any(), orgID, name).Return(nil)
	logic := NewDeviceRenderLogic(logrus.New(), devices, nil, catalog, nil, newTestKVStore(), &config.Config{}).WithDeviceEndpointRecorder(recording)
	err := logic.RenderDevice(context.Background(), orgID, createTestEvent(domain.DeviceKind, domain.EventReasonResourceCreated, name))
	require.ErrorContains(t, err, "invalid catalog item reference")
	require.Zero(t, recording.records)
}

func TestRegistryDiscoveryRecordsEffectiveEndpointsBeforeSelection(t *testing.T) {
	orgID := uuid.New()
	for _, tc := range []struct {
		name         string
		applications string
		osImage      string
		osHints      *deviceservice.RenderedOSHints
		want         []string
		complete     bool
	}{
		{
			name:         "When effective pulls include separately hosted deltas it should index them without a matching Repository",
			applications: `[{"name":"app","appType":"container","image":"quay.io/team/app:v1","deltaImage":"deltas.example:5000/app:v1"}]`,
			want:         []string{"deltas.example:5000", "quay.io"},
			complete:     true,
		},
		{
			name:         "When the OS has a resolved delta hint it should index both locations",
			applications: `[]`,
			osImage:      "quay.io/team/os:v1",
			osHints:      &deviceservice.RenderedOSHints{DeltaImage: lo.ToPtr("deltas.example:5000/os:v1")},
			want:         []string{"deltas.example:5000", "quay.io"},
			complete:     true,
		},
		{
			name:         "When the OS falls back to the full image it should index the image location",
			applications: `[]`,
			osImage:      "quay.io/team/os:v1",
			want:         []string{"quay.io"},
			complete:     true,
		},
		{
			name:         "When inline discovery is incomplete it should retain known endpoints without pruning",
			applications: `[{"name":"app","appType":"compose","inline":[{"path":"compose.yaml","content":"services: ["}]},{"name":"other","appType":"container","image":"quay.io/team/app:v1"}]`,
			want:         []string{"quay.io"},
		},
		{
			name:         "When no pulls remain it should record a complete empty set",
			applications: `[]`,
			complete:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recording := &endpointRecording{attempt: uuid.New()}
			logic := registryRenderLogic(t, orgID, func([]registryconfig.PullNeed) (*registryconfig.Composition, error) {
				require.Equal(t, 1, recording.records)
				require.ElementsMatch(t, tc.want, recording.found)
				require.False(t, recording.complete, "composition must leave existing endpoints in place")
				return &registryconfig.Composition{}, nil
			}).WithDeviceEndpointRecorder(recording)
			state := logic.newRenderState(orgID, domain.Event{})
			state.device = &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("device")}}
			state.endpointAttempt = recording.attempt
			rendered := RenderedSpec{Applications: []byte(tc.applications), OsImage: tc.osImage}
			require.NoError(t, state.renderRegistryConfigResources(t.Context(), &rendered, tc.osHints))
			writes := 0
			if len(tc.want) != 0 {
				writes++
			}
			require.Equal(t, writes, recording.records)
			require.ElementsMatch(t, tc.want, recording.found)
			require.False(t, recording.complete)
			require.Empty(t, rendered.ConfigResources)

			require.NoError(t, state.pruneRegistryEndpoints(t.Context()))
			if tc.complete {
				writes++
			}
			require.Equal(t, writes, recording.records)
			require.ElementsMatch(t, tc.want, recording.found)
			require.Equal(t, tc.complete, recording.complete)
		})
	}
}

func TestRegistryPreviewDoesNotRecordEndpoints(t *testing.T) {
	orgID := uuid.New()
	recording := &endpointRecording{}
	logic := registryRenderLogic(t, orgID, func([]registryconfig.PullNeed) (*registryconfig.Composition, error) {
		return &registryconfig.Composition{}, nil
	}).WithDeviceEndpointRecorder(recording)
	spec := registrySpec(t, `{"os":{"image":"quay.io/team/os:test"}}`)
	_, err := logic.RenderSpecForDevice(context.Background(), orgID, &domain.Device{Status: lo.ToPtr(api.NewDeviceStatus())}, spec)
	require.NoError(t, err)
	require.Equal(t, uuid.Nil, recording.attempt)
	require.Zero(t, recording.records)
}
