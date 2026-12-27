package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/identity"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/firmware"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestHandler() (*fakeStore, *fakeEvents, Service) {
	st := newFakeStore()
	ev := &fakeEvents{}
	svc := NewDeviceServiceHandler(st.device, st.catalog, st.fleet, ev, nil, "agent.example.com", logrus.New())
	return st, ev, svc
}

func TestNewDeviceServiceHandler(t *testing.T) {
	_, _, svc := newTestHandler()
	require.NotNil(t, svc)
}

func TestCreateDevice(t *testing.T) {
	t.Run("When creating a valid device it should succeed", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{},
		}
		result, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusCreated), status.Code)
		require.Equal(t, "foo", lo.FromPtr(result.Metadata.Name))
	})

	t.Run("When creating an already-decommissioned device it should return bad request", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{Decommissioning: &domain.DeviceDecommission{}},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	})

	t.Run("When managed metadata fields are set by the caller CreateDeviceFromUntrusted should clear them before creation", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{
				Name:       lo.ToPtr("untrusted"),
				Owner:      lo.ToPtr("Fleet/f1"),
				Generation: lo.ToPtr(int64(5)),
			},
			Spec: &domain.DeviceSpec{},
		}

		_, status := CreateDeviceFromUntrusted(ctx, svc, orgId, device)
		require.Equal(t, int32(http.StatusCreated), status.Code)
		require.Nil(t, st.device.devices["untrusted"].Metadata.Owner)
		require.Nil(t, st.device.devices["untrusted"].Metadata.Generation)
	})

	t.Run("When managed metadata fields are set by the caller CreateDevice (trusted) should preserve them", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{
				Name:       lo.ToPtr("trusted"),
				Owner:      lo.ToPtr("Fleet/f1"),
				Generation: lo.ToPtr(int64(5)),
			},
			Spec: &domain.DeviceSpec{},
		}

		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusCreated), status.Code)
		require.Equal(t, "Fleet/f1", lo.FromPtr(st.device.devices["trusted"].Metadata.Owner))
		require.Equal(t, int64(5), lo.FromPtr(st.device.devices["trusted"].Metadata.Generation))
	})
}

func TestGetDevice(t *testing.T) {
	t.Run("When the device does not exist it should return not found", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, status := svc.GetDevice(ctx, orgId, "missing")
		require.Equal(t, int32(http.StatusNotFound), status.Code)
	})

	t.Run("When the device exists it should be returned", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}}, nil)
		require.NoError(t, err)
		result, status := svc.GetDevice(ctx, orgId, "foo")
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, "foo", lo.FromPtr(result.Metadata.Name))
	})
}

func TestHealthcheckDevices(t *testing.T) {
	t.Run("When the store succeeds it should delegate orgId and names to the store", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		names := []string{"d1", "d2"}
		require.NoError(t, svc.HealthcheckDevices(ctx, orgId, names))
		require.Len(t, st.device.healthcheckCalls, 1)
		require.Equal(t, orgId, st.device.healthcheckCalls[0].orgId)
		require.Equal(t, names, st.device.healthcheckCalls[0].names)
	})

	t.Run("When the store fails it should return the error", func(t *testing.T) {
		st, _, svc := newTestHandler()
		st.device.healthcheckErr = errors.New("db down")
		err := svc.HealthcheckDevices(context.Background(), uuid.New(), []string{"d1"})
		require.ErrorContains(t, err, "db down")
	})
}

func TestReplaceDevice(t *testing.T) {
	t.Run("When the path name does not match metadata.name it should return bad request", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{},
		}
		_, status := svc.ReplaceDevice(ctx, orgId, "bar", device, nil, true, true)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	})

	t.Run("When replacing a nonexistent device it should create it", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{},
		}
		result, status := svc.ReplaceDevice(ctx, orgId, "foo", device, nil, true, true)
		require.Equal(t, int32(http.StatusCreated), status.Code)
		require.Equal(t, "foo", lo.FromPtr(result.Metadata.Name))
	})

	t.Run("When managed metadata fields are set by the caller ReplaceDeviceFromUntrusted should clear them before replacing", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{
				Name:       lo.ToPtr("replace-untrusted"),
				Owner:      lo.ToPtr("Fleet/f1"),
				Generation: lo.ToPtr(int64(5)),
			},
			Spec: &domain.DeviceSpec{},
		}

		_, status := ReplaceDeviceFromUntrusted(ctx, svc, orgId, "replace-untrusted", device, nil, true, true)
		require.Equal(t, int32(http.StatusCreated), status.Code)
		require.Nil(t, st.device.devices["replace-untrusted"].Metadata.Owner)
		require.Nil(t, st.device.devices["replace-untrusted"].Metadata.Generation)
	})

	t.Run("When ReplaceDeviceFromUntrusted updates an existing device it should preserve renderedVersion annotations", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		existing := domain.Device{
			Metadata: domain.ObjectMeta{
				Name: lo.ToPtr("rendered-device"),
				Annotations: &map[string]string{
					domain.DeviceAnnotationRenderedVersion: "1",
				},
			},
			Spec: &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
		}
		_, err := st.device.Create(ctx, orgId, &existing, nil)
		require.NoError(t, err)

		updated := domain.Device{
			Metadata: domain.ObjectMeta{
				Name: lo.ToPtr("rendered-device"),
				Annotations: &map[string]string{
					domain.DeviceAnnotationRenderedVersion: "should-be-cleared-by-sanitize",
				},
			},
			Spec: &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img-updated"}},
		}
		result, status := ReplaceDeviceFromUntrusted(ctx, svc, orgId, "rendered-device", updated, nil, true, true)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, "img-updated", result.Spec.Os.Image)
		require.Equal(t, "1", (*st.device.devices["rendered-device"].Metadata.Annotations)[domain.DeviceAnnotationRenderedVersion])
		require.Equal(t, "1", (*result.Metadata.Annotations)[domain.DeviceAnnotationRenderedVersion])
	})

	t.Run("When managed metadata fields are set by the caller ReplaceDevice (trusted) should preserve them", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{
				Name:       lo.ToPtr("replace-trusted"),
				Owner:      lo.ToPtr("Fleet/f1"),
				Generation: lo.ToPtr(int64(5)),
			},
			Spec: &domain.DeviceSpec{},
		}

		_, status := svc.ReplaceDevice(ctx, orgId, "replace-trusted", device, nil, true, true)
		require.Equal(t, int32(http.StatusCreated), status.Code)
		require.Equal(t, "Fleet/f1", lo.FromPtr(st.device.devices["replace-trusted"].Metadata.Owner))
		require.Equal(t, int64(5), lo.FromPtr(st.device.devices["replace-trusted"].Metadata.Generation))
	})
}

// TestReplaceDeviceOwnership mirrors fleet.TestReplaceFleetOwnership: an external caller
// (enforceOwnership=true) must be denied a spec change on an owned device, while an
// internal/ResourceSync caller (enforceOwnership=false) must still be allowed through.
func TestReplaceDeviceOwnership(t *testing.T) {
	owner := "Fleet/f1"
	ownerUID := uuid.NewString()

	t.Run("When replacing an owned device with a changed spec it should return conflict", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		existing := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("owned-device"), Owner: lo.ToPtr(owner), OwnerUid: &ownerUID},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
		}
		_, err := st.device.Create(ctx, orgId, &existing, nil)
		require.NoError(t, err)

		updated := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("owned-device")},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img-updated"}},
		}
		_, status := svc.ReplaceDevice(ctx, orgId, "owned-device", updated, nil, true, true)
		require.Equal(t, int32(http.StatusConflict), status.Code)
		require.Equal(t, flterrors.ErrUpdatingResourceWithOwnerNotAllowed.Error(), status.Message)
		require.Equal(t, "img", st.device.devices["owned-device"].Spec.Os.Image)
	})

	t.Run("When enforceOwnership is false it should allow updating an owned device", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		existing := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("owned-device"), Owner: lo.ToPtr(owner), OwnerUid: &ownerUID},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
		}
		_, err := st.device.Create(ctx, orgId, &existing, nil)
		require.NoError(t, err)

		updated := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("owned-device")},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img-updated"}},
		}
		result, status := svc.ReplaceDevice(ctx, orgId, "owned-device", updated, nil, false, false)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, result)
		require.Equal(t, "img-updated", st.device.devices["owned-device"].Spec.Os.Image)
		require.Equal(t, owner, lo.FromPtr(st.device.devices["owned-device"].Metadata.Owner))
	})

	t.Run("When replacing an unowned device with a changed spec it should allow the update", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		existing := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("unowned-device")},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
		}
		_, err := st.device.Create(ctx, orgId, &existing, nil)
		require.NoError(t, err)

		updated := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("unowned-device")},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img-updated"}},
		}
		result, status := svc.ReplaceDevice(ctx, orgId, "unowned-device", updated, nil, true, true)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, result)
		require.Equal(t, "img-updated", st.device.devices["unowned-device"].Spec.Os.Image)
	})
}

func TestSetDeviceOwner(t *testing.T) {
	const name = "dev"
	old := &domain.OwnerRef{Kind: domain.FleetKind, Name: "f1", UID: "uid-1"}
	recreated := &domain.OwnerRef{Kind: domain.FleetKind, Name: "f1", UID: "uid-2"}

	tests := []struct {
		name     string
		current  *domain.OwnerRef
		expected *domain.OwnerRef
		owner    *domain.OwnerRef
		wantCode int32
		want     *domain.OwnerRef
	}{
		{"When the fleet was created again it should write the new UID", old, old, recreated, http.StatusOK, recreated},
		{"When a device has no owner it should write name and UID", nil, nil, old, http.StatusOK, old},
		{"When the owner is removed it should clear name and UID", old, old, nil, http.StatusOK, nil},
		{"When another object with the expected name owns the device it should return a conflict", recreated, old, nil, http.StatusConflict, recreated},
		{"When the expected owner was deleted it should return a conflict", &domain.OwnerRef{Kind: domain.FleetKind, Name: "f1"}, old, nil, http.StatusConflict, &domain.OwnerRef{Kind: domain.FleetKind, Name: "f1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx, orgId := context.Background(), uuid.New()
			device := domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)}, Spec: &domain.DeviceSpec{}}
			domain.SetOwner(&device.Metadata, tt.current)
			_, err := st.device.Create(ctx, orgId, &device, nil)
			require.NoError(t, err)

			_, status := svc.SetDeviceOwner(ctx, orgId, name, tt.expected, tt.owner)

			require.Equal(t, tt.wantCode, status.Code, status.Message)
			got, err := domain.OwnerOf(&st.device.devices[name].Metadata)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestReplaceDeviceKeepsOwnerNameAndUIDTogether(t *testing.T) {
	first := &domain.OwnerRef{Kind: domain.FleetKind, Name: "f1", UID: "uid-1"}
	second := &domain.OwnerRef{Kind: domain.FleetKind, Name: "f2", UID: "uid-2"}

	tests := []struct {
		name  string
		owner *domain.OwnerRef
		unset []string
		want  *domain.OwnerRef
	}{
		{"When the request has no owner it should keep both", nil, nil, first},
		{"When the request has another owner it should replace both", second, nil, second},
		{"When the owner is unset it should clear both", nil, []string{"owner"}, nil},
	}
	for _, tt := range tests {
		for operation, write := range map[string]func(svc Service, ctx context.Context, orgId uuid.UUID, device domain.Device) error{
			"replace": func(svc Service, ctx context.Context, orgId uuid.UUID, device domain.Device) error {
				_, status := svc.ReplaceDevice(ctx, orgId, "dev", device, tt.unset, false, false)
				return common.ApiStatusToErr(status)
			},
			"update": func(svc Service, ctx context.Context, orgId uuid.UUID, device domain.Device) error {
				_, err := svc.UpdateDevice(ctx, orgId, "dev", device, tt.unset)
				return err
			},
		} {
			t.Run(tt.name+" ("+operation+")", func(t *testing.T) {
				st, _, svc := newTestHandler()
				ctx, orgId := context.Background(), uuid.New()
				device := domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev")}, Spec: &domain.DeviceSpec{}}
				domain.SetOwner(&device.Metadata, first)
				_, err := st.device.Create(ctx, orgId, &device, nil)
				require.NoError(t, err)

				request := domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev")}, Spec: &domain.DeviceSpec{}}
				domain.SetOwner(&request.Metadata, tt.owner)
				require.NoError(t, write(svc, ctx, orgId, request))

				got, err := domain.OwnerOf(&st.device.devices["dev"].Metadata)
				require.NoError(t, err)
				require.Equal(t, tt.want, got)
			})
		}
	}
}

func TestReplaceDeviceSpec_PreservesOnlineWhenRecentlySeen(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	lastSeen := time.Now().UTC().Add(-time.Minute)
	status := domain.NewDeviceStatus()
	status.Summary.Status = domain.DeviceSummaryStatusOnline
	status.Summary.Info = lo.ToPtr("Device's system resources are healthy.")
	status.ApplicationsSummary.Status = domain.ApplicationsSummaryStatusHealthy
	status.Applications = []domain.DeviceApplicationStatus{{
		Name:   "app1",
		Status: domain.ApplicationStatusRunning,
	}}
	status.LastSeen = lo.ToPtr(lastSeen)
	_, err := st.device.Create(ctx, orgId, &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("live")},
		Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "old"}},
		Status:   &status,
	}, nil)
	require.NoError(t, err)

	result, apiStatus := svc.ReplaceDeviceSpec(ctx, orgId, "live", nil, domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "new"}}, nil, nil)
	require.Equal(t, int32(http.StatusOK), apiStatus.Code)
	require.Equal(t, domain.DeviceSummaryStatusOnline, result.Status.Summary.Status)
	require.Equal(t, domain.ApplicationsSummaryStatusHealthy, result.Status.ApplicationsSummary.Status)
	require.NotNil(t, result.Status.LastSeen)
	require.Equal(t, "new", result.Spec.Os.Image)
}

func TestDeleteDevice(t *testing.T) {
	t.Run("When the device does not exist it should return not found", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		status := svc.DeleteDevice(ctx, orgId, "missing")
		require.Equal(t, int32(http.StatusNotFound), status.Code)
	})

	t.Run("When the device exists it should be deleted", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}}, nil)
		require.NoError(t, err)
		status := svc.DeleteDevice(ctx, orgId, "foo")
		require.Equal(t, int32(http.StatusOK), status.Code)
		_, status = svc.GetDevice(ctx, orgId, "foo")
		require.Equal(t, int32(http.StatusNotFound), status.Code)
	})
}

func TestPatchDevice(t *testing.T) {
	setup := func(t *testing.T) (*fakeStore, Service, uuid.UUID) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{
				Name:   lo.ToPtr("foo"),
				Labels: &map[string]string{"labelKey": "labelValue"},
			},
			Spec: &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
		}
		_, err := st.device.Create(ctx, orgId, &device, nil)
		require.NoError(t, err)
		return st, svc, orgId
	}

	t.Run("When patching a mutable field it should succeed", func(t *testing.T) {
		_, svc, orgId := setup(t)
		var value interface{} = "newimg"
		patch := domain.PatchRequest{
			{Op: "replace", Path: "/spec/os/image", Value: &value},
		}
		result, status := svc.PatchDevice(context.Background(), orgId, "foo", patch, true, true)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, "newimg", result.Spec.Os.Image)
	})

	t.Run("When patching an immutable field it should return bad request", func(t *testing.T) {
		_, svc, orgId := setup(t)
		var value interface{} = "bar"
		patch := domain.PatchRequest{
			{Op: "replace", Path: "/metadata/name", Value: &value},
		}
		_, status := svc.PatchDevice(context.Background(), orgId, "foo", patch, true, true)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	})

	t.Run("When the device does not exist it should return not found", func(t *testing.T) {
		_, svc, orgId := setup(t)
		var value interface{} = "labelValue1"
		patch := domain.PatchRequest{
			{Op: "replace", Path: "/metadata/labels/labelKey", Value: &value},
		}
		_, status := svc.PatchDevice(context.Background(), orgId, "bar", patch, true, true)
		require.Equal(t, int32(http.StatusNotFound), status.Code)
		require.Equal(t, domain.StatusResourceNotFound("Device", "bar"), status)
	})
}

// TestPatchDeviceOwnership mirrors fleet.TestPatchFleetOwnership: an external caller
// (enforceOwnership=true) must be denied a spec-changing patch on an owned device, while an
// internal/ResourceSync caller (enforceOwnership=false) must still be allowed through.
func TestPatchDeviceOwnership(t *testing.T) {
	owner := "Fleet/f1"
	ownerUID := uuid.NewString()

	setup := func(t *testing.T) (*fakeStore, Service, uuid.UUID) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("owned-device"), Owner: lo.ToPtr(owner), OwnerUid: &ownerUID},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
		}
		_, err := st.device.Create(ctx, orgId, &device, nil)
		require.NoError(t, err)
		return st, svc, orgId
	}

	t.Run("When patching an owned device spec it should return conflict", func(t *testing.T) {
		st, svc, orgId := setup(t)
		var value interface{} = "img-updated"
		patch := domain.PatchRequest{{Op: "replace", Path: "/spec/os/image", Value: &value}}

		_, status := svc.PatchDevice(context.Background(), orgId, "owned-device", patch, true, true)
		require.Equal(t, int32(http.StatusConflict), status.Code)
		require.Equal(t, flterrors.ErrUpdatingResourceWithOwnerNotAllowed.Error(), status.Message)
		require.Equal(t, "img", st.device.devices["owned-device"].Spec.Os.Image)
	})

	t.Run("When enforceOwnership is false it should allow patching an owned device", func(t *testing.T) {
		st, svc, orgId := setup(t)
		var value interface{} = "img-updated"
		patch := domain.PatchRequest{{Op: "replace", Path: "/spec/os/image", Value: &value}}

		result, status := svc.PatchDevice(context.Background(), orgId, "owned-device", patch, false, false)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, result)
		require.Equal(t, "img-updated", st.device.devices["owned-device"].Spec.Os.Image)
		require.Equal(t, owner, lo.FromPtr(st.device.devices["owned-device"].Metadata.Owner))
	})
}

func TestPatchDeviceStatus(t *testing.T) {
	setup := func(t *testing.T) (Service, uuid.UUID) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		status := domain.NewDeviceStatus()
		status.SystemInfo = domain.DeviceSystemInfo{AgentVersion: "1", Architecture: "2", BootID: "3", OperatingSystem: "4"}
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo"), Labels: &map[string]string{"labelKey": "labelValue"}},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
			Status:   &status,
		}
		_, err := st.device.Create(ctx, orgId, &device, nil)
		require.NoError(t, err)
		return svc, orgId
	}

	t.Run("When patching status.systemInfo it should succeed", func(t *testing.T) {
		svc, orgId := setup(t)
		infoMap, err := util.StructToMap(domain.DeviceSystemInfo{AgentVersion: "a", Architecture: "b", BootID: "c", OperatingSystem: "d"})
		require.NoError(t, err)
		var value interface{} = infoMap
		patch := domain.PatchRequest{
			{Op: "replace", Path: "/status/systemInfo", Value: &value},
		}
		result, status := svc.PatchDeviceStatus(context.Background(), orgId, "foo", patch, false)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, "a", result.Status.SystemInfo.AgentVersion)
	})

	infoMap, err := util.StructToMap(domain.DeviceSystemInfo{AgentVersion: "a"})
	require.NoError(t, err)
	tests := []struct {
		name              string
		initialConditions []domain.Condition
		patch             domain.PatchRequest
		wantCode          int32
		wantMessage       string
		wantAgentVersion  string
	}{
		{
			name: "When a status patch repeats a condition type it should return bad request",
			patch: domain.PatchRequest{{Op: "replace", Path: "/status/conditions", Value: []domain.Condition{
				{Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusTrue},
				{Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusFalse},
			}}},
			wantCode:    http.StatusBadRequest,
			wantMessage: `duplicate condition type "SpecValid"`,
		},
		{
			name: "When a status patch leaves stored duplicate condition types unchanged it should succeed",
			initialConditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: "Preparing"},
				{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: "ApplyingUpdate"},
			},
			patch:            domain.PatchRequest{{Op: "replace", Path: "/status/systemInfo", Value: infoMap}},
			wantCode:         http.StatusOK,
			wantAgentVersion: "a",
		},
		{
			name: "When a status patch adds another occurrence of a stored duplicate type it should reject the write",
			initialConditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: "Preparing"},
				{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: "ApplyingUpdate"},
			},
			patch: domain.PatchRequest{{Op: "replace", Path: "/status/conditions", Value: []domain.Condition{
				{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: "Preparing"},
				{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: "ApplyingUpdate"},
				{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: "Rebooting"},
			}}},
			wantCode:    http.StatusBadRequest,
			wantMessage: `duplicate condition type "Updating"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			initialStatus := domain.NewDeviceStatus()
			if tt.initialConditions != nil {
				initialStatus.Conditions = tt.initialConditions
			}
			_, err := st.device.Create(ctx, orgId, &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
				Spec:     &domain.DeviceSpec{},
				Status:   &initialStatus,
			}, nil)
			require.NoError(t, err)

			result, status := svc.PatchDeviceStatus(ctx, orgId, "foo", tt.patch, false)

			require.Equal(t, tt.wantCode, status.Code)
			if tt.wantMessage != "" {
				require.Contains(t, status.Message, tt.wantMessage)
				require.Equal(t, initialStatus.Conditions, st.device.devices["foo"].Status.Conditions)
				return
			}
			require.NotNil(t, result)
			require.Equal(t, tt.wantAgentVersion, result.Status.SystemInfo.AgentVersion)
			require.Equal(t, initialStatus.Conditions, result.Status.Conditions)
		})
	}

	t.Run("When a status patch commits it should request label reconciliation", func(t *testing.T) {
		st, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		initialStatus := domain.NewDeviceStatus()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{},
			Status:   &initialStatus,
		}
		_, err := st.device.Create(ctx, orgId, &device, nil)
		require.NoError(t, err)

		infoMap, err := util.StructToMap(domain.DeviceSystemInfo{Architecture: "aarch64"})
		require.NoError(t, err)
		var value interface{} = infoMap
		patch := domain.PatchRequest{{Op: "replace", Path: "/status/systemInfo", Value: &value}}
		result, status := svc.PatchDeviceStatus(ctx, orgId, "foo", patch, false)

		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, "aarch64", result.Status.SystemInfo.Architecture)
		require.Len(t, ev.created, 1)
		event := ev.created[0]
		require.Equal(t, domain.EventReasonDeviceLabelReconciliationRequested, event.Reason)
		require.Equal(t, domain.DeviceKind, event.InvolvedObject.Kind)
		require.Equal(t, "foo", event.InvolvedObject.Name)
		require.Nil(t, event.Details)
	})

	t.Run("When patching an immutable field it should return bad request", func(t *testing.T) {
		svc, orgId := setup(t)
		var value interface{} = "newname"
		patch := domain.PatchRequest{
			{Op: "replace", Path: "/metadata/name", Value: &value},
		}
		_, status := svc.PatchDeviceStatus(context.Background(), orgId, "foo", patch, false)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	})

	t.Run("When patching enrollmentCredential it should return bad request", func(t *testing.T) {
		svc, orgId := setup(t)
		var value interface{} = map[string]interface{}{"revoked": true}
		patch := domain.PatchRequest{
			{Op: "add", Path: "/status/enrollmentCredential", Value: &value},
		}
		_, status := svc.PatchDeviceStatus(context.Background(), orgId, "foo", patch, false)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	})

	t.Run("When the device does not exist it should return not found", func(t *testing.T) {
		svc, orgId := setup(t)
		var value interface{} = "a"
		patch := domain.PatchRequest{
			{Op: "replace", Path: "/status/systemInfo/agentVersion", Value: &value},
		}
		_, status := svc.PatchDeviceStatus(context.Background(), orgId, "bar", patch, false)
		require.Equal(t, int32(http.StatusNotFound), status.Code)
	})
}

// stubFirmwareDescriptors is a test stub of the approved descriptor
// provider that serves one release.
type stubFirmwareDescriptors struct {
	descriptor *firmware.ApprovedDescriptor
	err        error
}

func (s stubFirmwareDescriptors) LookupRelease(context.Context, string, string) (*firmware.ApprovedDescriptor, error) {
	return s.descriptor, s.err
}

func (s stubFirmwareDescriptors) LookupSchemaByDigest(context.Context, string, string) (*firmware.RetainedSchemaEvidence, error) {
	return nil, firmware.ErrApprovedDescriptorsUnavailable
}

const testRefsFirmwareJSON = `{
  "profile": "orin-example-profile",
  "updater": {"name": "nvidia-orin", "version": "0.1.0", "config": {
    "releases": [{"artifact": {"source": {"repository": "firmware-artifacts"}}}],
    "overlays": [{"artifact": {"authentication": {"signature": {"source": {"repository": "firmware-signatures"}}}}}]
  }},
  "components": [{"name": "system", "version": {"latest": true}}],
  "overlays": []
}`

func testRefsSpec(t *testing.T, withFirmware bool) *domain.DeviceSpec {
	t.Helper()
	var config []domain.ConfigProviderSpec
	require.NoError(t, json.Unmarshal([]byte(`[{"name": "git", "gitRef": {"repository": "firmware-artifacts", "targetRevision": "main", "path": "/etc"}},
		{"name": "http", "httpRef": {"repository": "config-http", "filePath": "/etc/http.conf"}}]`), &config))
	spec := &domain.DeviceSpec{Config: &config}
	if withFirmware {
		var firmware domain.FirmwareSpec
		require.NoError(t, json.Unmarshal([]byte(testRefsFirmwareJSON), &firmware))
		spec.Firmware = &firmware
	}
	return spec
}

func testRefsDescriptor() *firmware.ApprovedDescriptor {
	return &firmware.ApprovedDescriptor{
		Name: "nvidia-orin", Version: "0.1.0", Approved: true,
		ConfigSchema: json.RawMessage(`{"type": "object"}`),
		ReferencePaths: []firmware.FirmwareReferencePath{
			{Path: "releases[].artifact.source.repository", Kind: firmware.FirmwareReferenceArtifact},
			{Path: "overlays[].artifact.authentication.signature.source.repository", Kind: firmware.FirmwareReferenceSignature},
		},
	}
}

func TestReplaceDeviceRepositoryRefsIfCurrent(t *testing.T) {
	ctx := context.Background()
	newDevice := func(t *testing.T, st *fakeStore, orgId uuid.UUID, owner *string) int64 {
		device, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo"), Owner: owner}}, nil)
		require.NoError(t, err)
		return lo.FromPtr(device.Metadata.Generation)
	}
	refNames := func(t *testing.T, svc Service, orgId uuid.UUID) []string {
		refs, status := svc.GetDeviceRepositoryRefs(ctx, orgId, "foo")
		require.Equal(t, int32(http.StatusOK), status.Code)
		return lo.Map(refs.Items, func(r domain.Repository, _ int) string { return lo.FromPtr(r.Metadata.Name) })
	}

	t.Run("When the device has no firmware it should store the configuration references", func(t *testing.T) {
		st, _, svc := newTestHandler()
		orgId := uuid.New()
		generation := newDevice(t, st, orgId, nil)

		outcome, status := svc.ReplaceDeviceRepositoryRefsIfCurrent(ctx, orgId, "foo", generation, testRefsSpec(t, false))
		require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
		assert.Equal(t, firmware.RepositoryRefsReplaced, outcome)
		assert.Equal(t, []string{"config-http", "firmware-artifacts"}, refNames(t, svc, orgId))
	})

	t.Run("When the device has firmware and its release is known it should store configuration and firmware references", func(t *testing.T) {
		st, ev, _ := newTestHandler()
		svc := NewDeviceServiceHandler(st.device, st.catalog, st.fleet, ev, nil, "agent.example.com", logrus.New(),
			WithApprovedDescriptorProvider(stubFirmwareDescriptors{descriptor: testRefsDescriptor()}))
		orgId := uuid.New()
		generation := newDevice(t, st, orgId, nil)

		outcome, status := svc.ReplaceDeviceRepositoryRefsIfCurrent(ctx, orgId, "foo", generation, testRefsSpec(t, true))
		require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
		assert.Equal(t, firmware.RepositoryRefsReplaced, outcome)
		assert.Equal(t, []string{"config-http", "firmware-artifacts", "firmware-signatures"}, refNames(t, svc, orgId))
	})

	t.Run("When firmware references cannot be known it should leave the stored references unchanged", func(t *testing.T) {
		st, _, svc := newTestHandler()
		orgId := uuid.New()
		generation := newDevice(t, st, orgId, nil)
		_, status := svc.ReplaceDeviceRepositoryRefsIfCurrent(ctx, orgId, "foo", generation, testRefsSpec(t, false))
		require.Equal(t, int32(http.StatusOK), status.Code)

		outcome, status := svc.ReplaceDeviceRepositoryRefsIfCurrent(ctx, orgId, "foo", generation, testRefsSpec(t, true))
		require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
		assert.Equal(t, firmware.RepositoryRefsIncomplete, outcome)
		assert.Equal(t, []string{"config-http", "firmware-artifacts"}, refNames(t, svc, orgId))
	})

	t.Run("When the snapshot generation is stale it should leave the stored references unchanged", func(t *testing.T) {
		st, _, svc := newTestHandler()
		orgId := uuid.New()
		generation := newDevice(t, st, orgId, nil)

		outcome, status := svc.ReplaceDeviceRepositoryRefsIfCurrent(ctx, orgId, "foo", generation+1, testRefsSpec(t, false))
		require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
		assert.Equal(t, firmware.RepositoryRefsStale, outcome)
		assert.Empty(t, refNames(t, svc, orgId))
	})

	t.Run("When the device is owned by a fleet it should not store references", func(t *testing.T) {
		st, _, svc := newTestHandler()
		orgId := uuid.New()
		generation := newDevice(t, st, orgId, lo.ToPtr("Fleet/f"))

		outcome, status := svc.ReplaceDeviceRepositoryRefsIfCurrent(ctx, orgId, "foo", generation, testRefsSpec(t, false))
		require.Equal(t, int32(http.StatusOK), status.Code, status.Message)
		assert.Equal(t, firmware.RepositoryRefsStale, outcome)
		assert.Empty(t, refNames(t, svc, orgId))
	})

	t.Run("When the release lookup fails it should report an internal error and leave the references unchanged", func(t *testing.T) {
		st, ev, _ := newTestHandler()
		svc := NewDeviceServiceHandler(st.device, st.catalog, st.fleet, ev, nil, "agent.example.com", logrus.New(),
			WithApprovedDescriptorProvider(stubFirmwareDescriptors{err: errors.New("descriptor backend timeout")}))
		orgId := uuid.New()
		generation := newDevice(t, st, orgId, nil)

		_, status := svc.ReplaceDeviceRepositoryRefsIfCurrent(ctx, orgId, "foo", generation, testRefsSpec(t, true))
		assert.Equal(t, int32(http.StatusInternalServerError), status.Code)
		assert.Empty(t, refNames(t, svc, orgId))
	})

	t.Run("When the device does not exist it should return not found", func(t *testing.T) {
		_, _, svc := newTestHandler()
		_, status := svc.ReplaceDeviceRepositoryRefsIfCurrent(ctx, uuid.New(), "missing", 1, testRefsSpec(t, false))
		require.Equal(t, int32(http.StatusNotFound), status.Code)
	})

	t.Run("When reading refs for a nonexistent device it should return not found", func(t *testing.T) {
		_, _, svc := newTestHandler()
		_, status := svc.GetDeviceRepositoryRefs(ctx, uuid.New(), "missing")
		require.Equal(t, int32(http.StatusNotFound), status.Code)
	})
}

func TestResumeDevices(t *testing.T) {
	t.Run("When no devices are conflict-paused it should not emit events", func(t *testing.T) {
		_, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		resp, status := svc.ResumeDevices(ctx, orgId, domain.DeviceResumeRequest{})
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, 0, resp.ResumedDevices)
		require.Empty(t, ev.created)
	})

	t.Run("When devices are conflict-paused it should resume them and emit one event per device", func(t *testing.T) {
		st, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		annotations := map[string]string{domain.DeviceAnnotationConflictPaused: "true"}
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo"), Annotations: &annotations},
		}, nil)
		require.NoError(t, err)

		resp, status := svc.ResumeDevices(ctx, orgId, domain.DeviceResumeRequest{})
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, 1, resp.ResumedDevices)
		require.Len(t, ev.created, 1)
	})

	t.Run("When events is nil it should not panic", func(t *testing.T) {
		st := newFakeStore()
		svc := NewDeviceServiceHandler(st.device, st.catalog, st.fleet, nil, nil, "agent.example.com", logrus.New())
		ctx := context.Background()
		orgId := uuid.New()
		annotations := map[string]string{domain.DeviceAnnotationConflictPaused: "true"}
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo"), Annotations: &annotations},
		}, nil)
		require.NoError(t, err)

		require.NotPanics(t, func() {
			resp, status := svc.ResumeDevices(ctx, orgId, domain.DeviceResumeRequest{})
			require.Equal(t, int32(http.StatusOK), status.Code)
			require.Equal(t, 1, resp.ResumedDevices)
		})
	})
}

// TestUpdateServerSideDeviceStatus_ManagedDevice verifies status computation for a managed
// (fleet-owned) device, which requires looking up the owning fleet via fleet.Service.
func TestUpdateServerSideDeviceStatus_ManagedDevice(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()

	st.fleet.fleets["myfleet"] = &domain.Fleet{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("myfleet")},
		Spec:     domain.FleetSpec{},
	}

	device := &domain.Device{
		Metadata: domain.ObjectMeta{
			Name:  lo.ToPtr("foo"),
			Owner: lo.ToPtr("Fleet/myfleet"),
		},
		Spec:   &domain.DeviceSpec{},
		Status: lo.ToPtr(domain.NewDeviceStatus()),
	}
	_, err := st.device.Create(ctx, orgId, device, nil)
	require.NoError(t, err)

	err = svc.UpdateServerSideDeviceStatus(ctx, orgId, "foo")
	require.NoError(t, err)
	require.Equal(t, 2, st.fleet.getCalls, "service-side status is recomputed against the freshly stored device")
}

func TestUpdateServerSideDeviceStatus_UnmanagedDevice(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()

	device := &domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
		Spec:     &domain.DeviceSpec{},
		Status:   lo.ToPtr(domain.NewDeviceStatus()),
	}
	_, err := st.device.Create(ctx, orgId, device, nil)
	require.NoError(t, err)

	err = svc.UpdateServerSideDeviceStatus(ctx, orgId, "foo")
	require.NoError(t, err)
	require.Equal(t, 0, st.fleet.getCalls, "an unmanaged device should never trigger a Fleet() lookup")
}

func TestServiceSideDeviceStatusWrite_PreservesAgentStatusVersion(t *testing.T) {
	version := int64(42)
	tests := []struct {
		name string
		run  func(ctx context.Context, svc Service, orgId uuid.UUID, name string) error
	}{
		{
			name: "When a server-side status write runs it should preserve the agent status version",
			run: func(ctx context.Context, svc Service, orgId uuid.UUID, name string) error {
				return svc.UpdateServerSideDeviceStatus(ctx, orgId, name)
			},
		},
		{
			name: "When a forced server-side status write runs it should preserve the agent status version",
			run: func(ctx context.Context, svc Service, orgId uuid.UUID, name string) error {
				return svc.ForceUpdateServerSideDeviceStatus(ctx, orgId, name)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			device := &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
				Spec:     &domain.DeviceSpec{},
				Status:   &domain.DeviceStatus{AgentStatusVersion: &version},
			}
			_, err := st.device.Create(ctx, orgId, device, nil)
			require.NoError(t, err)

			require.NoError(t, tt.run(ctx, svc, orgId, "foo"))

			got, err := st.device.Get(ctx, orgId, "foo")
			require.NoError(t, err)
			require.Equal(t, &version, got.Status.AgentStatusVersion)
		})
	}
}

func TestListDevicesByServiceCondition(t *testing.T) {
	_, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	result, status := svc.ListDevicesByServiceCondition(ctx, orgId, "SomeCondition", "True", store.ListParams{})
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.NotNil(t, result)
}

func TestListDevices(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	_, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}}, nil)
	require.NoError(t, err)
	result, status := svc.ListDevices(ctx, orgId, domain.ListDevicesParams{}, nil)
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.Len(t, result.Items, 1)
}

func TestListDevicesUpdateStageSelector(t *testing.T) {
	tests := []struct {
		name       string
		selector   string
		wantCode   int32
		wantStages []string
	}{
		{name: "When Downloading is selected it should accept the stage", selector: "status.updateStage=Downloading", wantCode: http.StatusOK, wantStages: []string{"Downloading"}},
		{name: "When Staged is selected it should accept the stage", selector: "status.updateStage==Staged", wantCode: http.StatusOK, wantStages: []string{"Staged"}},
		{name: "When Applying is selected it should accept the stage", selector: "status.updateStage=Applying", wantCode: http.StatusOK, wantStages: []string{"Applying"}},
		{name: "When Rebooting is selected it should accept the stage", selector: "status.updateStage=Rebooting", wantCode: http.StatusOK, wantStages: []string{"Rebooting"}},
		{name: "When Rolling back is selected it should accept the stage", selector: "status.updateStage=RollingBack", wantCode: http.StatusOK, wantStages: []string{"RollingBack"}},
		{name: "When unavailable is selected it should accept the stage", selector: "status.updateStage=Unavailable", wantCode: http.StatusOK, wantStages: []string{"Unavailable"}},
		{name: "When stages are combined it should accept their union", selector: "status.updateStage in (Applying,Staged,Unavailable)", wantCode: http.StatusOK, wantStages: []string{"Applying", "Staged", "Unavailable"}},
		{name: "When another field is combined it should retain it", selector: "metadata.owner=Fleet/f1,status.updateStage=Applying", wantCode: http.StatusOK, wantStages: []string{"Applying"}},
		{name: "When a stage has a trailing comma it should reject the selector", selector: "status.updateStage=Staged,", wantCode: http.StatusBadRequest},
		{name: "When two ordinary fields are combined it should retain both", selector: "metadata.name=edge-01,metadata.owner=Fleet/f1", wantCode: http.StatusOK},
		{name: "When stage is unknown it should reject the selector", selector: "status.updateStage=Unknown", wantCode: http.StatusBadRequest},
		{name: "When stage has an unsupported operator it should reject the selector", selector: "status.updateStage!=Applying", wantCode: http.StatusBadRequest},
		{name: "When a stage set repeats a value it should deduplicate it", selector: "status.updateStage in (Staged,Staged)", wantCode: http.StatusOK, wantStages: []string{"Staged"}},
		{name: "When stage is repeated it should reject the selector", selector: "status.updateStage=Applying,status.updateStage=Staged", wantCode: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			_, status := svc.ListDevices(context.Background(), uuid.New(), domain.ListDevicesParams{FieldSelector: &tt.selector}, nil)
			require.Equal(t, tt.wantCode, status.Code)
			if tt.wantCode != http.StatusOK {
				return
			}
			require.Equal(t, tt.wantStages, st.device.lastListParams.UpdateStages)
			if len(tt.wantStages) > 0 && tt.selector == "metadata.owner=Fleet/f1,status.updateStage=Applying" {
				require.NotNil(t, st.device.lastListParams.FieldSelector)
			}
			if tt.selector == "metadata.name=edge-01,metadata.owner=Fleet/f1" {
				resolver, err := selector.NewCompositeSelectorResolver(&model.Device{})
				require.NoError(t, err)
				_, args, err := st.device.lastListParams.FieldSelector.Parse(context.Background(), resolver)
				require.NoError(t, err)
				require.Contains(t, args, "edge-01")
				require.Contains(t, args, "Fleet/f1")
			}
		})
	}

	t.Run("When summaryOnly is requested with a stage it should reject the filter", func(t *testing.T) {
		_, _, svc := newTestHandler()
		selector := "status.updateStage=Applying"
		_, status := svc.ListDevices(context.Background(), uuid.New(), domain.ListDevicesParams{
			FieldSelector: &selector,
			SummaryOnly:   lo.ToPtr(true),
		}, nil)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	})
}

func TestListDevicesUpdateStagePreservesEscapedSelector(t *testing.T) {
	st, _, svc := newTestHandler()
	fieldSelector := `status.updateStage=Staged,metadata.name notin (edge-01\,edge-02)`
	_, status := svc.ListDevices(context.Background(), uuid.New(), domain.ListDevicesParams{FieldSelector: &fieldSelector}, nil)
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.Equal(t, []string{"Staged"}, st.device.lastListParams.UpdateStages)
	resolver, err := selector.NewCompositeSelectorResolver(&model.Device{})
	require.NoError(t, err)
	_, args, err := st.device.lastListParams.FieldSelector.Parse(context.Background(), resolver)
	require.NoError(t, err)
	require.Contains(t, fmt.Sprint(args), "edge-01,edge-02")
}

func TestUpdateStageSelectorRejectedOutsideDeviceList(t *testing.T) {
	st, _, svc := newTestHandler()
	_, st.device.selectorErr = (&model.Device{}).ResolveSelector(selector.NewSelectorName("status.updateStage"))
	require.Error(t, st.device.selectorErr)
	ctx, orgID := context.Background(), uuid.New()
	field := "status.updateStage=Applying"
	params := domain.ListDevicesParams{FieldSelector: &field}
	_, countStatus := svc.CountDevices(ctx, orgID, params, nil)
	markStatus := svc.MarkDevicesRolloutSelection(ctx, orgID, params, nil, nil)
	_, labelsStatus := svc.CountDevicesByLabels(ctx, orgID, params, nil, []string{"region"})
	_, summaryStatus := svc.GetDevicesSummary(ctx, orgID, params, nil)
	_, resumeStatus := svc.ResumeDevices(ctx, orgID, domain.DeviceResumeRequest{FieldSelector: &field})
	_, listLabelsStatus := svc.ListLabels(ctx, orgID, domain.ListLabelsParams{Kind: "Device", FieldSelector: &field})
	_, connectivityStatus := svc.ListConnectivityChangedDevices(ctx, orgID, params, time.Now())
	for _, status := range []domain.Status{countStatus, markStatus, labelsStatus, summaryStatus, resumeStatus, listLabelsStatus, connectivityStatus} {
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	}
	for _, status := range []domain.Status{countStatus, markStatus, labelsStatus, summaryStatus, resumeStatus, listLabelsStatus} {
		require.Contains(t, status.Message, "status.updateStage")
	}
}

func TestListConnectivityChangedDevices(t *testing.T) {
	_, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	result, status := svc.ListConnectivityChangedDevices(ctx, orgId, domain.ListDevicesParams{}, time.Now())
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.NotNil(t, result)
}

func TestCountDevices(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	_, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}}, nil)
	require.NoError(t, err)
	count, status := svc.CountDevices(ctx, orgId, domain.ListDevicesParams{}, nil)
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.Equal(t, int64(1), count)
}

func TestUnmarkDevicesRolloutSelection(t *testing.T) {
	_, _, svc := newTestHandler()
	status := svc.UnmarkDevicesRolloutSelection(context.Background(), uuid.New(), uuid.New())
	require.Equal(t, int32(http.StatusOK), status.Code)
}

func TestMarkDevicesRolloutSelection(t *testing.T) {
	_, _, svc := newTestHandler()
	status := svc.MarkDevicesRolloutSelection(context.Background(), uuid.New(), domain.ListDevicesParams{}, nil, nil)
	require.Equal(t, int32(http.StatusOK), status.Code)
}

func TestGetDeviceCompletionCounts(t *testing.T) {
	_, _, svc := newTestHandler()
	result, status := svc.GetDeviceCompletionCounts(context.Background(), uuid.New(), uuid.New(), "tv1", nil)
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.NotNil(t, result)
}

func TestCountDevicesByLabels(t *testing.T) {
	_, _, svc := newTestHandler()
	result, status := svc.CountDevicesByLabels(context.Background(), uuid.New(), domain.ListDevicesParams{}, nil, []string{"foo"})
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.NotNil(t, result)
}

func TestListLabels(t *testing.T) {
	t.Run("When kind is Device it should succeed", func(t *testing.T) {
		_, _, svc := newTestHandler()
		result, status := svc.ListLabels(context.Background(), uuid.New(), domain.ListLabelsParams{Kind: "Device"})
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, result)
	})

	t.Run("When kind is unsupported it should return a bad-request status", func(t *testing.T) {
		_, _, svc := newTestHandler()
		_, status := svc.ListLabels(context.Background(), uuid.New(), domain.ListLabelsParams{Kind: "Fleet"})
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	})
}

func TestGetDevicesSummary(t *testing.T) {
	_, _, svc := newTestHandler()
	result, status := svc.GetDevicesSummary(context.Background(), uuid.New(), domain.ListDevicesParams{}, nil)
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.NotNil(t, result)
}

func TestGetDeviceStatus(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	_, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}}, nil)
	require.NoError(t, err)
	result, status := svc.GetDeviceStatus(ctx, orgId, "foo")
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.Equal(t, "foo", lo.FromPtr(result.Metadata.Name))
}

func TestGetDeviceLastSeen(t *testing.T) {
	t.Run("When the device does not exist it should return not found", func(t *testing.T) {
		_, _, svc := newTestHandler()
		_, status := svc.GetDeviceLastSeen(context.Background(), uuid.New(), "missing")
		require.Equal(t, int32(http.StatusNotFound), status.Code)
	})

	t.Run("When the device exists but has never reported it should return no content", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}}, nil)
		require.NoError(t, err)
		_, status := svc.GetDeviceLastSeen(ctx, orgId, "foo")
		require.Equal(t, int32(http.StatusNoContent), status.Code)
	})
}

func TestSetOutOfDate(t *testing.T) {
	_, _, svc := newTestHandler()
	err := svc.SetOutOfDate(context.Background(), uuid.New(), uuid.New())
	require.NoError(t, err)
}

func TestUpdateDeviceAnnotations(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	_, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}}, nil)
	require.NoError(t, err)
	status := svc.UpdateDeviceAnnotations(ctx, orgId, "foo", map[string]string{"k": "v"}, nil)
	require.Equal(t, int32(http.StatusOK), status.Code)
}

func TestUpdateDeviceAnnotationsWithMerge(t *testing.T) {
	newDeviceWithAnnotations := func(t *testing.T, annotations map[string]string) (*fakeStore, Service, uuid.UUID) {
		t.Helper()
		st, _, svc := newTestHandler()
		orgId := uuid.New()
		_, err := st.device.Create(context.Background(), orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo"), Annotations: &annotations},
		}, nil)
		require.NoError(t, err)
		return st, svc, orgId
	}
	storedAnnotations := func(st *fakeStore) map[string]string {
		return lo.FromPtr(st.device.devices["foo"].Metadata.Annotations)
	}

	t.Run("When a merge is given it should resolve against the stored device", func(t *testing.T) {
		st, svc, orgId := newDeviceWithAnnotations(t, map[string]string{"sessions": "a", "unrelated": "keep"})
		// A concurrent writer commits between the caller's decision and the
		// attempt that writes, which is the ordering this option exists for.
		st.device.beforeMutate = func(int) {
			(*st.device.devices["foo"].Metadata.Annotations)["sessions"] = "a,b"
		}

		var sawStored string
		status := svc.UpdateDeviceAnnotations(context.Background(), orgId, "foo",
			map[string]string{"sessions": "a,caller"}, nil, AnnotationUpdateOptions{
				Merge: func(current *domain.Device) (map[string]string, []string, error) {
					sawStored = lo.FromPtr(current.Metadata.Annotations)["sessions"]
					return map[string]string{"sessions": sawStored + ",c"}, nil, nil
				},
			})

		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, "a,b", sawStored, "the merge must see what the write is applied to")
		require.Equal(t, "a,b,c", storedAnnotations(st)["sessions"],
			"the entry the concurrent writer added must survive")
		require.Equal(t, "keep", storedAnnotations(st)["unrelated"],
			"an annotation nobody named must be left alone")
	})

	t.Run("When a merge fails it should write nothing", func(t *testing.T) {
		st, svc, orgId := newDeviceWithAnnotations(t, map[string]string{"sessions": "a"})

		status := svc.UpdateDeviceAnnotations(context.Background(), orgId, "foo", nil, nil,
			AnnotationUpdateOptions{
				Merge: func(*domain.Device) (map[string]string, []string, error) {
					return nil, nil, errors.New("the stored list could not be read")
				},
			})

		require.NotEqual(t, int32(http.StatusOK), status.Code)
		require.Equal(t, "a", storedAnnotations(st)["sessions"])
	})

	t.Run("When no merge is given it should apply the given annotations", func(t *testing.T) {
		st, svc, orgId := newDeviceWithAnnotations(t, map[string]string{"sessions": "a", "unrelated": "keep"})

		status := svc.UpdateDeviceAnnotations(context.Background(), orgId, "foo",
			map[string]string{"sessions": "b"}, nil, AnnotationUpdateOptions{})

		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, "b", storedAnnotations(st)["sessions"])
		require.Equal(t, "keep", storedAnnotations(st)["unrelated"])
	})
}

func TestUpdateDevice(t *testing.T) {
	t.Run("When updating a decommissioned device spec it should return an error", func(t *testing.T) {
		_, _, svc := newTestHandler()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{Decommissioning: &domain.DeviceDecommission{}},
		}
		_, err := svc.UpdateDevice(context.Background(), uuid.New(), "foo", device, nil)
		require.Error(t, err)
	})

	t.Run("When the path name does not match metadata.name it should return an error", func(t *testing.T) {
		_, _, svc := newTestHandler()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{},
		}
		_, err := svc.UpdateDevice(context.Background(), uuid.New(), "bar", device, nil)
		require.Error(t, err)
	})

	t.Run("When updating an existing device it should succeed", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}, Spec: &domain.DeviceSpec{}}, nil)
		require.NoError(t, err)
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
		}
		result, err := svc.UpdateDevice(ctx, orgId, "foo", device, nil)
		require.NoError(t, err)
		require.Equal(t, "img", result.Spec.Os.Image)
	})

	t.Run("When updating an owned device it should not deny the change", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		st.device.devices["owned-device"] = &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("owned-device"), Owner: lo.ToPtr("Fleet/f1")},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
		}

		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("owned-device")},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img-updated"}},
		}
		result, err := svc.UpdateDevice(ctx, orgId, "owned-device", device, nil)
		require.NoError(t, err)
		require.Equal(t, "img-updated", result.Spec.Os.Image)
		require.Equal(t, "Fleet/f1", lo.FromPtr(st.device.devices["owned-device"].Metadata.Owner))
	})

	t.Run("When fieldsToUnset includes owner it should clear the owner", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		st.device.devices["owned-device"] = &domain.Device{
			Metadata: domain.ObjectMeta{
				Name:        lo.ToPtr("owned-device"),
				Owner:       lo.ToPtr("Fleet/f1"),
				Annotations: &map[string]string{"k": "v"},
			},
			Spec: &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img"}},
		}

		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("owned-device")},
			Spec:     &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "img-updated"}},
		}
		result, err := svc.UpdateDevice(ctx, orgId, "owned-device", device, []string{"owner"})
		require.NoError(t, err)
		require.Nil(t, result.Metadata.Owner)
		require.Nil(t, st.device.devices["owned-device"].Metadata.Owner)
		require.Equal(t, "v", (*st.device.devices["owned-device"].Metadata.Annotations)["k"])
	})
}

func TestDecommissionDevice(t *testing.T) {
	t.Run("When decommissioning a device it should set decom spec, lifecycle, clear owner and labels, and emit success event", func(t *testing.T) {
		st, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		labels := map[string]string{"fleet": "f1"}
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{
				Name:       lo.ToPtr("foo"),
				Owner:      lo.ToPtr("Fleet/f1"),
				Labels:     &labels,
				Generation: lo.ToPtr(int64(3)),
			},
			Spec:   &domain.DeviceSpec{},
			Status: lo.ToPtr(domain.NewDeviceStatus()),
		}, nil)
		require.NoError(t, err)

		decom := domain.DeviceDecommission{}
		result, status := svc.DecommissionDevice(ctx, orgId, "foo", decom)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, result.Spec.Decommissioning)
		require.Equal(t, domain.DeviceLifecycleStatusDecommissioning, result.Status.Lifecycle.Status)
		require.Nil(t, result.Metadata.Owner)
		require.Nil(t, result.Metadata.Labels)
		require.Equal(t, int64(3), lo.FromPtr(result.Metadata.Generation))

		stored := st.device.devices["foo"]
		require.NotNil(t, stored.Spec.Decommissioning)
		require.Equal(t, domain.DeviceLifecycleStatusDecommissioning, stored.Status.Lifecycle.Status)
		require.Nil(t, stored.Metadata.Owner)
		require.Nil(t, stored.Metadata.Labels)
		require.Equal(t, int64(3), lo.FromPtr(stored.Metadata.Generation))

		require.Len(t, ev.created, 1)
		require.Equal(t, domain.EventReasonDeviceDecommissioned, ev.created[0].Reason)
	})

	t.Run("When the device is already decommissioning it should return conflict without success event", func(t *testing.T) {
		st, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		st.device.devices["foo"] = &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{Decommissioning: &domain.DeviceDecommission{}},
		}

		_, status := svc.DecommissionDevice(ctx, orgId, "foo", domain.DeviceDecommission{})
		require.Equal(t, int32(http.StatusConflict), status.Code)
		require.Equal(t, flterrors.ErrResourceVersionConflict.Error(), status.Message)
		require.Empty(t, ev.created)
	})

	t.Run("When the device does not exist it should return not found", func(t *testing.T) {
		_, ev, svc := newTestHandler()
		_, status := svc.DecommissionDevice(context.Background(), uuid.New(), "missing", domain.DeviceDecommission{})
		require.Equal(t, int32(http.StatusNotFound), status.Code)
		require.Empty(t, ev.created)
	})
}

// TestUpdateRenderedDevice covers the "no change in rendered version" path only. The
// changed-version path additionally calls rendered.Bus.Instance().StoreAndNotify, a
// process-global singleton that requires integration-level initialization (see
// test/integration/service/device_test.go); exercising it here would not be hermetic.
func TestUpdateRenderedDevice(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	_, err := st.device.Create(ctx, orgId, &domain.Device{
		Metadata: domain.ObjectMeta{
			Name: lo.ToPtr("foo"),
			Annotations: &map[string]string{
				domain.DeviceAnnotationRenderedSpecHash: "hash",
				domain.DeviceAnnotationRenderedVersion:  "1",
			},
		},
		Spec:   &domain.DeviceSpec{},
		Status: lo.ToPtr(domain.NewDeviceStatus()),
	}, nil)
	require.NoError(t, err)
	status := svc.UpdateRenderedDevice(ctx, orgId, "foo", "config", "apps", "[]", "hash", "", nil, false, nil)
	require.Equal(t, int32(http.StatusOK), status.Code)
	stored, err := st.device.Get(ctx, orgId, "foo")
	require.NoError(t, err)
	require.Equal(t, "1", stored.Version())
	require.Nil(t, st.device.rendered["foo"])
}

func TestServiceConditionsFromDevice(t *testing.T) {
	t.Run("When status is nil it should return nil", func(t *testing.T) {
		require.Nil(t, serviceConditionsFromDevice(&domain.Device{}))
	})

	t.Run("When status mixes agent and service conditions it should return only service types", func(t *testing.T) {
		device := &domain.Device{
			Status: &domain.DeviceStatus{
				Conditions: []domain.Condition{
					{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue},
					{Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusFalse},
					{Type: domain.ConditionTypeDeviceMultipleOwners, Status: domain.ConditionStatusTrue},
					{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusFalse, Reason: domain.EnrollmentHooksReasonNotifyPending},
				},
			},
		}
		got := serviceConditionsFromDevice(device)
		require.Len(t, got, 3)
		require.Equal(t, domain.ConditionTypeDeviceSpecValid, got[0].Type)
		require.Equal(t, domain.ConditionTypeDeviceMultipleOwners, got[1].Type)
		require.Equal(t, domain.ConditionTypeDeviceEnrollmentHooks, got[2].Type)
	})
}

func TestSetDeviceServiceConditions(t *testing.T) {
	t.Run("When a service condition changes it should persist and emit events", func(t *testing.T) {
		st, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Status:   lo.ToPtr(domain.NewDeviceStatus()),
		}, nil)
		require.NoError(t, err)

		status := svc.SetDeviceServiceConditions(ctx, orgId, "foo", []domain.Condition{
			{Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusFalse, Message: "bad spec"},
		})
		require.Equal(t, int32(http.StatusOK), status.Code)
		stored := st.device.devices["foo"]
		require.NotNil(t, domain.FindStatusCondition(stored.Status.Conditions, domain.ConditionTypeDeviceSpecValid))
		require.Len(t, ev.created, 1)
	})

	t.Run("When EnrollmentHooks changes from False to True it should emit an ownership reconciliation event", func(t *testing.T) {
		st, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Status: &domain.DeviceStatus{Conditions: []domain.Condition{{
				Type:   domain.ConditionTypeDeviceEnrollmentHooks,
				Status: domain.ConditionStatusFalse,
				Reason: domain.EnrollmentHooksReasonPending,
			}}},
		}, nil)
		require.NoError(t, err)

		status := svc.SetDeviceServiceConditions(ctx, orgId, "foo", []domain.Condition{{
			Type:   domain.ConditionTypeDeviceEnrollmentHooks,
			Status: domain.ConditionStatusTrue,
			Reason: domain.EnrollmentHooksReasonSucceeded,
		}})
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Len(t, ev.created, 2)
		event := ev.created[0]
		require.Equal(t, domain.EventReasonResourceUpdated, event.Reason)
		require.Equal(t, domain.DeviceKind, event.InvolvedObject.Kind)
		require.Equal(t, "foo", event.InvolvedObject.Name)
		require.NotNil(t, event.Details)
		details, err := event.Details.AsResourceUpdatedDetails()
		require.NoError(t, err)
		require.Equal(t, []domain.ResourceUpdatedDetailsUpdatedFields{
			domain.UpdatedFieldEnrollmentHooksCondition,
		}, details.UpdatedFields)
		require.Equal(t, domain.EventReasonEnrollmentHookSucceeded, ev.created[1].Reason)
	})

	t.Run("When EnrollmentHooks remains False it should not emit an ownership reconciliation event", func(t *testing.T) {
		st, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Status: &domain.DeviceStatus{Conditions: []domain.Condition{{
				Type:    domain.ConditionTypeDeviceEnrollmentHooks,
				Status:  domain.ConditionStatusFalse,
				Reason:  domain.EnrollmentHooksReasonPending,
				Message: "hooks are pending",
			}}},
		}, nil)
		require.NoError(t, err)

		status := svc.SetDeviceServiceConditions(ctx, orgId, "foo", []domain.Condition{{
			Type:    domain.ConditionTypeDeviceEnrollmentHooks,
			Status:  domain.ConditionStatusFalse,
			Reason:  domain.EnrollmentHooksReasonFailed,
			Message: "hooks failed",
		}})
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Len(t, ev.created, 1)
		require.Equal(t, domain.EventReasonEnrollmentHookFailed, ev.created[0].Reason)
	})

	t.Run("When a service condition is updated it should preserve agent-owned conditions", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		agentCond := domain.Condition{
			Type:    domain.ConditionTypeDeviceUpdating,
			Status:  domain.ConditionStatusTrue,
			Reason:  "Applying",
			Message: "applying spec",
		}
		serviceCond := domain.Condition{
			Type:    domain.ConditionTypeDeviceSpecValid,
			Status:  domain.ConditionStatusTrue,
			Reason:  "ok",
			Message: "ok",
		}
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Status: &domain.DeviceStatus{
				Conditions: []domain.Condition{agentCond, serviceCond},
			},
		}, nil)
		require.NoError(t, err)

		status := svc.SetDeviceServiceConditions(ctx, orgId, "foo", []domain.Condition{
			{Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusFalse, Message: "bad spec"},
		})
		require.Equal(t, int32(http.StatusOK), status.Code)

		stored := st.device.devices["foo"]
		gotAgent := domain.FindStatusCondition(stored.Status.Conditions, domain.ConditionTypeDeviceUpdating)
		require.Equal(t, &agentCond, gotAgent)
		gotService := domain.FindStatusCondition(stored.Status.Conditions, domain.ConditionTypeDeviceSpecValid)
		require.NotNil(t, gotService)
		require.Equal(t, domain.ConditionStatusFalse, gotService.Status)
		require.Equal(t, "bad spec", gotService.Message)
	})

	t.Run("When merge changes nothing it should skip write and not emit events", func(t *testing.T) {
		st, ev, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		cond := domain.Condition{
			Type:    domain.ConditionTypeDeviceSpecValid,
			Status:  domain.ConditionStatusTrue,
			Reason:  "ok",
			Message: "ok",
		}
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Status: &domain.DeviceStatus{
				Conditions: []domain.Condition{cond},
			},
		}, nil)
		require.NoError(t, err)
		beforeRV := lo.FromPtr(st.device.devices["foo"].Metadata.ResourceVersion)

		status := svc.SetDeviceServiceConditions(ctx, orgId, "foo", []domain.Condition{cond})
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, beforeRV, lo.FromPtr(st.device.devices["foo"].Metadata.ResourceVersion))
		require.Empty(t, ev.created)
	})

	t.Run("When the device does not exist it should return a not-found status", func(t *testing.T) {
		_, _, svc := newTestHandler()
		status := svc.SetDeviceServiceConditions(context.Background(), uuid.New(), "missing", []domain.Condition{
			{Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusTrue},
		})
		require.Equal(t, int32(http.StatusNotFound), status.Code)
	})
}

func TestOverrideDeviceEnrollmentCredentialRejectsInvalidRequests(t *testing.T) {
	const deviceName = "reviewed-device"
	const validReason = "Reviewed device enrollment"
	reviewer := &identity.MappedIdentity{Username: "reviewer"}
	cases := []struct {
		name     string
		target   string
		reason   string
		actor    *identity.MappedIdentity
		revoked  bool
		wantCode int32
	}{
		{
			name:     "When the reason is blank it should reject the override",
			target:   deviceName,
			reason:   " \t",
			actor:    reviewer,
			revoked:  true,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "When the reason exceeds the character limit it should reject the override",
			target:   deviceName,
			reason:   strings.Repeat("é", 1025),
			actor:    reviewer,
			revoked:  true,
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "When the actor is missing it should reject the override",
			target:   deviceName,
			reason:   validReason,
			revoked:  true,
			wantCode: http.StatusForbidden,
		},
		{
			name:     "When the username is blank it should reject the override",
			target:   deviceName,
			reason:   validReason,
			actor:    &identity.MappedIdentity{Username: " "},
			revoked:  true,
			wantCode: http.StatusForbidden,
		},
		{
			name:     "When the target Device is missing it should return not found",
			target:   "missing-device",
			reason:   validReason,
			actor:    reviewer,
			revoked:  true,
			wantCode: http.StatusNotFound,
		},
		{
			name:     "When the Device credential is unrevoked it should return conflict",
			target:   deviceName,
			reason:   validReason,
			actor:    reviewer,
			wantCode: http.StatusConflict,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			if tc.actor != nil {
				ctx = context.WithValue(ctx, consts.MappedIdentityCtxKey, tc.actor)
			}
			orgID := uuid.New()
			status := domain.NewDeviceStatus()
			status.EnrollmentCredential = &domain.DeviceEnrollmentCredentialStatus{Revoked: tc.revoked}
			_, err := st.device.Create(ctx, orgID, &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr(deviceName)},
				Status:   &status,
			}, nil)
			require.NoError(t, err)

			result, response := svc.OverrideDeviceEnrollmentCredential(ctx, orgID, tc.target, domain.DeviceEnrollmentCredentialOverrideRequest{Reason: tc.reason})
			require.Equal(t, tc.wantCode, response.Code, response.Message)
			require.Nil(t, result)
			stored, response := svc.GetDevice(ctx, orgID, deviceName)
			require.Equal(t, domain.StatusOK(), response)
			require.Equal(t, tc.revoked, stored.Status.EnrollmentCredential.Revoked)
			require.Nil(t, stored.Status.EnrollmentCredential.Override)
		})
	}
}

func TestFlagDevicesForRevokedEnrollmentCredential(t *testing.T) {
	ctx := context.Background()
	orgId := uuid.New()
	credential, otherCredential := uuid.New(), uuid.New()
	priorTransition := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		setup  func(*testing.T, *fakeDeviceStore)
		assert func(*testing.T, *fakeDeviceStore, int64, domain.Status)
	}{
		{
			name: "When a credential is revoked it should flag every matching device in one update",
			setup: func(t *testing.T, deviceStore *fakeDeviceStore) {
				createDevice := func(name string, credentialUID uuid.UUID, revoked bool, conditions []domain.Condition) {
					_, err := deviceStore.Create(ctx, orgId, &domain.Device{
						Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
						Status: &domain.DeviceStatus{
							Conditions: conditions,
							EnrollmentCredential: &domain.DeviceEnrollmentCredentialStatus{
								Revoked: revoked,
							},
						},
					}, nil)
					require.NoError(t, err)
					deviceStore.setEnrollmentCredential(name, credentialUID)
				}
				createDevice("device-1", credential, false, nil)
				createDevice("device-2", credential, false, nil)
				createDevice("partially-revoked", credential, true, nil)
				createDevice("already-revoked", credential, true, []domain.Condition{{
					Type:               domain.ConditionTypeDeviceEnrollmentCredentialRevoked,
					Status:             domain.ConditionStatusTrue,
					Reason:             domain.EnrollmentCredentialRevokedReason,
					Message:            "prior",
					LastTransitionTime: priorTransition,
				}})
				createDevice("other-device", otherCredential, false, nil)
			},
			assert: func(t *testing.T, deviceStore *fakeDeviceStore, count int64, status domain.Status) {
				require.Equal(t, int32(http.StatusOK), status.Code)
				require.Equal(t, int64(3), count)

				for _, name := range []string{"device-1", "device-2", "partially-revoked"} {
					stored := deviceStore.devices[name]
					require.True(t, stored.Status.EnrollmentCredential.Revoked)
					condition := domain.FindStatusCondition(stored.Status.Conditions, domain.ConditionTypeDeviceEnrollmentCredentialRevoked)
					require.NotNil(t, condition)
					require.Equal(t, domain.ConditionStatusTrue, condition.Status)
					require.Equal(t, domain.EnrollmentCredentialRevokedReason, condition.Reason)
				}

				alreadyRevoked := deviceStore.devices["already-revoked"]
				condition := domain.FindStatusCondition(alreadyRevoked.Status.Conditions, domain.ConditionTypeDeviceEnrollmentCredentialRevoked)
				require.NotNil(t, condition)
				require.Equal(t, priorTransition, condition.LastTransitionTime)
				require.Equal(t, "prior", condition.Message)

				other := deviceStore.devices["other-device"]
				require.False(t, other.Status.EnrollmentCredential.Revoked)
				require.Nil(t, domain.FindStatusCondition(other.Status.Conditions, domain.ConditionTypeDeviceEnrollmentCredentialRevoked))
			},
		},
		{
			name: "When no device references the credential it should return zero",
			setup: func(t *testing.T, deviceStore *fakeDeviceStore) {
				_, err := deviceStore.Create(ctx, orgId, &domain.Device{
					Metadata: domain.ObjectMeta{Name: lo.ToPtr("device-1")},
					Status: &domain.DeviceStatus{EnrollmentCredential: &domain.DeviceEnrollmentCredentialStatus{
						Revoked: false,
					}},
				}, nil)
				require.NoError(t, err)
				deviceStore.setEnrollmentCredential("device-1", otherCredential)
			},
			assert: func(t *testing.T, _ *fakeDeviceStore, count int64, status domain.Status) {
				require.Equal(t, int32(http.StatusOK), status.Code)
				require.Zero(t, count)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			tt.setup(t, st.device)

			results, status := svc.FlagDevicesForRevokedEnrollmentCredential(ctx, orgId, credential, domain.EnrollmentCredentialRevocationBatchSize)

			tt.assert(t, st.device, results, status)
		})
	}
}

func TestReplaceDeviceStatusPreservesEnrollmentCredentialStatus(t *testing.T) {
	t.Run("When an agent replaces status it should preserve enrollment credential provenance", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		projection := domain.DeviceEnrollmentCredentialStatus{
			Revoked: true,
		}
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("reported-device")},
			Status:   &domain.DeviceStatus{Conditions: []domain.Condition{}, EnrollmentCredential: &projection},
		}, nil)
		require.NoError(t, err)

		incomingStatus := domain.NewDeviceStatus()
		result, status := svc.ReplaceDeviceStatus(ctx, orgId, "reported-device", domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("reported-device")},
			Status:   &incomingStatus,
		}, true)

		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, result.Status.EnrollmentCredential)
		require.Equal(t, projection, *result.Status.EnrollmentCredential)
		stored := st.device.devices["reported-device"]
		require.NotNil(t, stored.Status.EnrollmentCredential)
		require.Equal(t, projection, *stored.Status.EnrollmentCredential)
	})
}

func TestPatchDeviceStatusPreservesEnrollmentCredentialCondition(t *testing.T) {
	revoked := domain.Condition{
		Type:               domain.ConditionTypeDeviceEnrollmentCredentialRevoked,
		Status:             domain.ConditionStatusTrue,
		Reason:             domain.EnrollmentCredentialRevokedReason,
		LastTransitionTime: time.Now().UTC(),
	}
	reported := domain.Condition{
		Type:               domain.ConditionTypeDeviceUpdating,
		Status:             domain.ConditionStatusTrue,
		Reason:             string(domain.UpdateStatePreparing),
		LastTransitionTime: time.Now().UTC(),
	}
	forged := revoked
	forged.Status = domain.ConditionStatusFalse

	for _, tc := range []struct {
		name         string
		patch        domain.PatchRequest
		agent        bool
		expectedCode int32
	}{
		{
			name:         "When an agent replaces its conditions it should preserve the revocation condition",
			patch:        domain.PatchRequest{{Op: "replace", Path: "/status/conditions", Value: []domain.Condition{reported}}},
			agent:        true,
			expectedCode: http.StatusOK,
		},
		{
			name:         "When an agent supplies a changed revocation condition it should reject the patch",
			patch:        domain.PatchRequest{{Op: "replace", Path: "/status/conditions", Value: []domain.Condition{reported, forged}}},
			agent:        true,
			expectedCode: http.StatusBadRequest,
		},
		{
			name:         "When an agent directly removes the revocation condition it should reject the patch",
			patch:        domain.PatchRequest{{Op: "remove", Path: "/status/conditions/0"}},
			agent:        true,
			expectedCode: http.StatusBadRequest,
		},
		{
			name:         "When an admin omits the revocation condition it should reject the patch",
			patch:        domain.PatchRequest{{Op: "replace", Path: "/status/conditions", Value: []domain.Condition{reported}}},
			expectedCode: http.StatusBadRequest,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgID := uuid.New()
			initialStatus := domain.NewDeviceStatus()
			initialStatus.EnrollmentCredential = &domain.DeviceEnrollmentCredentialStatus{Revoked: true}
			initialStatus.Conditions = []domain.Condition{revoked}
			_, err := st.device.Create(ctx, orgID, &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("flagged-device")},
				Status:   &initialStatus,
			}, nil)
			require.NoError(t, err)

			result, status := svc.PatchDeviceStatus(ctx, orgID, "flagged-device", tc.patch, tc.agent)
			require.Equal(t, tc.expectedCode, status.Code, status.Message)
			stored := st.device.devices["flagged-device"].Status
			require.Equal(t, &revoked, domain.FindStatusCondition(stored.Conditions, revoked.Type))
			require.Equal(t, initialStatus.EnrollmentCredential, stored.EnrollmentCredential)
			if tc.expectedCode == http.StatusOK {
				require.Equal(t, &reported, domain.FindStatusCondition(result.Status.Conditions, reported.Type))
				require.Equal(t, &reported, domain.FindStatusCondition(stored.Conditions, reported.Type))
			}
		})
	}
}

func TestReplaceServiceOwnedStatusPreservesEnrollmentCredentialStatus(t *testing.T) {
	t.Run("When an administrator replaces service-owned status it should preserve enrollment credential provenance", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		projection := domain.DeviceEnrollmentCredentialStatus{
			Revoked: true,
		}
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("admin-status-device")},
			Status:   &domain.DeviceStatus{Conditions: []domain.Condition{}, EnrollmentCredential: &projection},
		}, nil)
		require.NoError(t, err)

		forgedStatus := domain.NewDeviceStatus()
		forgedStatus.EnrollmentCredential = &domain.DeviceEnrollmentCredentialStatus{
			Revoked: false,
		}
		result, status := svc.ReplaceServiceOwnedStatus(ctx, orgId, "admin-status-device", domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("admin-status-device")},
			Status:   &forgedStatus,
		})

		require.Equal(t, int32(http.StatusOK), status.Code)
		require.Equal(t, projection, *result.Status.EnrollmentCredential)
		stored := st.device.devices["admin-status-device"]
		require.Equal(t, projection, *stored.Status.EnrollmentCredential)
	})
}

func TestUpdateServiceSideDeviceStatus(t *testing.T) {
	_, _, svc := newTestHandler()
	device := domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
		Status:   lo.ToPtr(domain.NewDeviceStatus()),
	}
	// A freshly-constructed status always changes at least once as it's computed for the
	// first time (e.g. Summary.Status moves from its zero value to a concrete state).
	changed := svc.UpdateServiceSideDeviceStatus(context.Background(), uuid.New(), device)
	require.True(t, changed)
}

func TestReplaceDeviceStatus(t *testing.T) {
	t.Run("When device status is missing it should return bad request", func(t *testing.T) {
		_, _, svc := newTestHandler()
		device := domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}}
		_, status := svc.ReplaceDeviceStatus(context.Background(), uuid.New(), "foo", device, true)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	})

	t.Run("When replacing status for an existing device it should succeed", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{},
			Status:   lo.ToPtr(domain.NewDeviceStatus()),
		}, nil)
		require.NoError(t, err)

		incoming := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Status:   lo.ToPtr(domain.NewDeviceStatus()),
		}
		result, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", incoming, false)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, result)
	})

	t.Run("When the request echoes read-only UID fields it should ignore them", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{},
			Status:   lo.ToPtr(domain.NewDeviceStatus()),
		}, nil)
		require.NoError(t, err)

		incoming := domain.Device{
			Metadata: domain.ObjectMeta{
				Name:     lo.ToPtr("foo"),
				Uid:      lo.ToPtr("11111111-1111-1111-1111-111111111111"),
				OwnerUid: lo.ToPtr("not-a-uid"),
			},
			Status: lo.ToPtr(domain.NewDeviceStatus()),
		}
		_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", incoming, false)
		require.Equal(t, int32(http.StatusOK), status.Code)
	})

	tests := []struct {
		name       string
		conditions []domain.Condition
		want       string
	}{
		{
			name: "When the agent repeats the Updating condition it should reject the write",
			conditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: "Preparing"},
				{Type: domain.ConditionTypeDeviceUpdating, Status: domain.ConditionStatusTrue, Reason: "ApplyingUpdate"},
			},
			want: `duplicate condition type "Updating"`,
		},
		{
			name: "When a service condition type repeats it should reject the write",
			conditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusTrue},
				{Type: domain.ConditionTypeDeviceSpecValid, Status: domain.ConditionStatusFalse},
			},
			want: `duplicate condition type "SpecValid"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			_, err := st.device.Create(ctx, orgId, &domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
				Spec:     &domain.DeviceSpec{},
				Status:   lo.ToPtr(domain.NewDeviceStatus()),
			}, nil)
			require.NoError(t, err)
			originalConditions := st.device.devices["foo"].Status.Conditions

			incomingStatus := domain.NewDeviceStatus()
			incomingStatus.Conditions = tt.conditions
			incoming := domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
				Status:   &incomingStatus,
			}
			_, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", incoming, false)

			require.Equal(t, int32(http.StatusBadRequest), status.Code)
			require.Contains(t, status.Message, tt.want)
			require.Equal(t, originalConditions, st.device.devices["foo"].Status.Conditions)
		})
	}

	t.Run("When refreshLastSeen is true it should stamp LastSeen with the server's current time", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{},
			Status:   lo.ToPtr(domain.NewDeviceStatus()),
		}, nil)
		require.NoError(t, err)

		callerProvidedLastSeen := time.Now().Add(-1 * time.Hour)
		incomingStatus := domain.NewDeviceStatus()
		incomingStatus.LastSeen = lo.ToPtr(callerProvidedLastSeen)
		incoming := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Status:   &incomingStatus,
		}
		before := time.Now()
		result, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", incoming, true)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, result.Status.LastSeen)
		require.False(t, result.Status.LastSeen.Before(before))
		require.WithinDuration(t, time.Now(), *result.Status.LastSeen, 5*time.Second)
		require.Len(t, st.device.healthcheckCalls, 1)
		require.Equal(t, orgId, st.device.healthcheckCalls[0].orgId)
		require.Equal(t, []string{"foo"}, st.device.healthcheckCalls[0].names)
	})

	t.Run("When refreshLastSeen is false it should preserve the caller-provided LastSeen", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		_, err := st.device.Create(ctx, orgId, &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Spec:     &domain.DeviceSpec{},
			Status:   lo.ToPtr(domain.NewDeviceStatus()),
		}, nil)
		require.NoError(t, err)

		callerProvidedLastSeen := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
		incomingStatus := domain.NewDeviceStatus()
		incomingStatus.LastSeen = lo.ToPtr(callerProvidedLastSeen)
		incoming := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")},
			Status:   &incomingStatus,
		}
		result, status := svc.ReplaceDeviceStatus(ctx, orgId, "foo", incoming, false)
		require.Equal(t, int32(http.StatusOK), status.Code)
		require.NotNil(t, result.Status.LastSeen)
		require.True(t, result.Status.LastSeen.Equal(callerProvidedLastSeen))
		require.Empty(t, st.device.healthcheckCalls)
	})
}

func TestGetRenderedDevice(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	_, err := st.device.Create(ctx, orgId, &domain.Device{Metadata: domain.ObjectMeta{Name: lo.ToPtr("foo")}}, nil)
	require.NoError(t, err)
	// Non-agent caller with no KnownRenderedVersion: skips the healthchecker/rendered.Bus
	// global singletons entirely, exercising only the store round-trip.
	result, status := svc.GetRenderedDevice(ctx, orgId, "foo", domain.GetRenderedDeviceParams{})
	require.Equal(t, int32(http.StatusOK), status.Code)
	require.Equal(t, "foo", lo.FromPtr(result.Metadata.Name))
	require.Equal(t, 1, st.device.getRenderedCalls)
	require.Zero(t, st.device.getCalls, "rendered-device lookup should not issue a separate Get")
}

func TestGetRenderedDeviceWithFirmwarePolicyCheck(t *testing.T) {
	tests := []struct {
		name     string
		device   domain.Device
		required bool
	}{
		{
			name: "When device has firmware intent it should report policy required",
			device: domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("with-firmware")},
				Spec:     &domain.DeviceSpec{Firmware: &domain.FirmwareSpec{Updater: domain.FirmwareUpdaterSpec{Name: "vendor-updater", Version: "1.0.0", Config: map[string]any{}}}},
			},
			required: true,
		},
		{
			name: "When device has no firmware intent it should not report policy required",
			device: domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("without-firmware")},
			},
			required: false,
		},
		{
			name: "When device is decommissioning it should not report policy required",
			device: domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("decommissioning")},
				Spec: &domain.DeviceSpec{
					Firmware:        &domain.FirmwareSpec{Updater: domain.FirmwareUpdaterSpec{Name: "vendor-updater", Version: "1.0.0", Config: map[string]any{}}},
					Decommissioning: &domain.DeviceDecommission{},
				},
			},
			required: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			_, err := st.device.Create(ctx, orgId, &tt.device, nil)
			require.NoError(t, err)

			result, required, status := svc.GetRenderedDeviceWithFirmwarePolicyCheck(ctx, orgId, lo.FromPtr(tt.device.Metadata.Name), domain.GetRenderedDeviceParams{})
			require.Equal(t, int32(http.StatusOK), status.Code)
			require.NotNil(t, result)
			require.Equal(t, tt.required, required)
			require.Equal(t, 1, st.device.getRenderedCalls)
			require.Zero(t, st.device.getCalls, "policy check must reuse GetRendered without a separate Get")
		})
	}
}

func TestGetRenderedDeviceWithFirmwarePolicyCheck_NoRenderedVersion(t *testing.T) {
	tests := []struct {
		name     string
		device   domain.Device
		required bool
	}{
		{
			name: "When firmware intent exists before the first render it should signal policy required",
			device: domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("held-firmware")},
				Spec:     &domain.DeviceSpec{Firmware: &domain.FirmwareSpec{Updater: domain.FirmwareUpdaterSpec{Name: "vendor-updater", Version: "1.0.0", Config: map[string]any{}}}},
			},
			required: true,
		},
		{
			name: "When no firmware intent exists without a rendered version it should not signal",
			device: domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("unrendered")},
			},
			required: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			_, err := st.device.Create(ctx, orgId, &tt.device, nil)
			require.NoError(t, err)
			st.device.getRenderedErr = flterrors.ErrNoRenderedVersion

			result, required, status := svc.GetRenderedDeviceWithFirmwarePolicyCheck(ctx, orgId, lo.FromPtr(tt.device.Metadata.Name), domain.GetRenderedDeviceParams{})
			require.Equal(t, int32(http.StatusNoContent), status.Code)
			require.Nil(t, result, "must not expose staged fields when no rendered version exists")
			require.Equal(t, tt.required, required)
			require.Equal(t, 1, st.device.getRenderedCalls)
			require.Equal(t, 1, st.device.getCalls, "desired-intent probe runs only after ErrNoRenderedVersion")
		})
	}
}

func TestGetRenderedDevice_EnrollmentHooksGateWhenRenderedSpecIsUnavailable(t *testing.T) {
	st, _, svc := newTestHandler()
	ctx := context.Background()
	orgId := uuid.New()
	device := domain.Device{
		Metadata: domain.ObjectMeta{Name: lo.ToPtr("gate-test")},
		Status: &domain.DeviceStatus{Conditions: []domain.Condition{{
			Type:   domain.ConditionTypeDeviceEnrollmentHooks,
			Status: domain.ConditionStatusFalse,
			Reason: domain.EnrollmentHooksReasonPending,
		}}},
	}
	_, err := st.device.Create(ctx, orgId, &device, nil)
	require.NoError(t, err)
	st.device.getRenderedErr = flterrors.ErrNoRenderedVersion

	// Gate runs only on a successful GetRendered result so we do not add a
	// fallback Get on this hot path. No rendered version keeps the existing
	// store-error status.
	result, status := svc.GetRenderedDevice(ctx, orgId, "gate-test", domain.GetRenderedDeviceParams{})
	require.Nil(t, result)
	require.Equal(t, int32(http.StatusConflict), status.Code)
	require.Equal(t, flterrors.ErrNoRenderedVersion.Error(), status.Message)
	require.Equal(t, 1, st.device.getRenderedCalls)
	require.Zero(t, st.device.getCalls, "rendered-device lookup should not issue a separate Get")
}

func TestGetRenderedDevice_EnrollmentHooksGate(t *testing.T) {
	tests := []struct {
		name        string
		conditions  []domain.Condition
		wantCode    int32
		wantMessage string
	}{
		{
			name: "When device has EnrollmentHooks False/Pending it should return 409 Conflict",
			conditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusFalse, Reason: domain.EnrollmentHooksReasonPending},
			},
			wantCode:    http.StatusConflict,
			wantMessage: "device is gated by enrollment hooks (reason: Pending)",
		},
		{
			name: "When device has EnrollmentHooks False/Failed it should return 409 Conflict",
			conditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusFalse, Reason: domain.EnrollmentHooksReasonFailed},
			},
			wantCode:    http.StatusConflict,
			wantMessage: "device is gated by enrollment hooks (reason: Failed)",
		},
		{
			name: "When device has EnrollmentHooks False/NotifyPending it should return 409 Conflict",
			conditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusFalse, Reason: domain.EnrollmentHooksReasonNotifyPending},
			},
			wantCode:    http.StatusConflict,
			wantMessage: "device is gated by enrollment hooks (reason: NotifyPending)",
		},
		{
			name: "When device has EnrollmentHooks True/Succeeded it should return 200 OK",
			conditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusTrue, Reason: domain.EnrollmentHooksReasonSucceeded},
			},
			wantCode: http.StatusOK,
		},
		{
			name: "When device has EnrollmentHooks True/Continued it should return 200 OK",
			conditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusTrue, Reason: domain.EnrollmentHooksReasonContinued},
			},
			wantCode: http.StatusOK,
		},
		{
			name: "When device has EnrollmentHooks True/ManualOverride it should return 200 OK",
			conditions: []domain.Condition{
				{Type: domain.ConditionTypeDeviceEnrollmentHooks, Status: domain.ConditionStatusTrue, Reason: domain.EnrollmentHooksReasonManualOverride},
			},
			wantCode: http.StatusOK,
		},
		{
			name:        "When device has no EnrollmentHooks condition it should return 200 OK",
			conditions:  []domain.Condition{},
			wantCode:    http.StatusOK,
			wantMessage: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()
			device := domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("gate-test")},
				Status: &domain.DeviceStatus{
					Conditions: tt.conditions,
				},
			}
			_, err := st.device.Create(ctx, orgId, &device, nil)
			require.NoError(t, err)

			// Non-agent caller: skips healthchecker/rendered.Bus singletons
			result, status := svc.GetRenderedDevice(ctx, orgId, "gate-test", domain.GetRenderedDeviceParams{})
			require.Equal(t, tt.wantCode, status.Code)
			require.Equal(t, 1, st.device.getRenderedCalls)
			require.Zero(t, st.device.getCalls, "gate should reuse GetRendered without a separate Get")
			if tt.wantCode == http.StatusConflict {
				require.Nil(t, result)
				require.Contains(t, status.Message, tt.wantMessage)
			} else {
				require.NotNil(t, result)
				require.Equal(t, "gate-test", lo.FromPtr(result.Metadata.Name))
			}
		})
	}
}

func TestReplaceDevicePackageModeOsReject(t *testing.T) {
	tests := []struct {
		name                string
		capabilities        *domain.DeviceCapabilities
		existingOs          *domain.DeviceOsSpec
		incomingOs          *domain.DeviceOsSpec
		owner               *string
		enforceOwnership    bool
		enforceCapabilities bool
		wantCode            int32
		wantMessage         string
	}{
		{
			name:                "When package-mode device gets os.image with enforceCapabilities it should return 400",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			incomingOs:          &domain.DeviceOsSpec{Image: "quay.io/img:latest"},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusBadRequest,
			wantMessage:         flterrors.ErrOsTargetNotSupportedOnPackageMode.Error(),
		},
		{
			name:                "When package-mode device gets os.image with enforceCapabilities=false it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			incomingOs:          &domain.DeviceOsSpec{Image: "quay.io/img:latest"},
			enforceOwnership:    true,
			enforceCapabilities: false,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device gets os.image with enforceOwnership=false and enforceCapabilities=true it should return 400",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			incomingOs:          &domain.DeviceOsSpec{Image: "quay.io/img:latest"},
			enforceOwnership:    false,
			enforceCapabilities: true,
			wantCode:            http.StatusBadRequest,
			wantMessage:         flterrors.ErrOsTargetNotSupportedOnPackageMode.Error(),
		},
		{
			name:                "When owned package-mode device gets os.image with enforceOwnership=true and enforceCapabilities=false it should return ownership conflict",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{Image: "quay.io/fleet-img:latest"},
			incomingOs:          &domain.DeviceOsSpec{Image: "quay.io/other-img:latest"},
			owner:               lo.ToPtr("Fleet/test"),
			enforceOwnership:    true,
			enforceCapabilities: false,
			wantCode:            http.StatusConflict,
			wantMessage:         flterrors.ErrUpdatingResourceWithOwnerNotAllowed.Error(),
		},
		{
			name:                "When image-mode device gets os.image it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModeImage)},
			incomingOs:          &domain.DeviceOsSpec{Image: "quay.io/img:latest"},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When device has nil capabilities and gets os.image it should allow",
			capabilities:        nil,
			incomingOs:          &domain.DeviceOsSpec{Image: "quay.io/img:latest"},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device gets no os spec it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			incomingOs:          nil,
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When capabilities has nil osMode and gets os.image it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: nil},
			incomingOs:          &domain.DeviceOsSpec{Image: "quay.io/img:latest"},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device retains the same os.image it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{Image: "quay.io/fleet-img:latest"},
			incomingOs:          &domain.DeviceOsSpec{Image: "quay.io/fleet-img:latest"},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device changes os.image it should return 400",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{Image: "quay.io/fleet-img:latest"},
			incomingOs:          &domain.DeviceOsSpec{Image: "quay.io/other-img:latest"},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusBadRequest,
			wantMessage:         flterrors.ErrOsTargetNotSupportedOnPackageMode.Error(),
		},
		{
			name:                "When package-mode device gets catalogItemRef it should return 400",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			incomingOs:          &domain.DeviceOsSpec{CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"}},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusBadRequest,
			wantMessage:         flterrors.ErrOsTargetNotSupportedOnPackageMode.Error(),
		},
		{
			name:                "When image-mode device gets catalogItemRef it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModeImage)},
			incomingOs:          &domain.DeviceOsSpec{CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"}},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When device has nil capabilities and gets catalogItemRef it should allow",
			capabilities:        nil,
			incomingOs:          &domain.DeviceOsSpec{CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"}},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device retains the same catalogItemRef it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"}},
			incomingOs:          &domain.DeviceOsSpec{CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"}},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device changes catalogItemRef version it should return 400",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"}},
			incomingOs:          &domain.DeviceOsSpec{CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v2"}},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusBadRequest,
			wantMessage:         flterrors.ErrOsTargetNotSupportedOnPackageMode.Error(),
		},
		{
			name:                "When package-mode device clears existing os.image it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{Image: "quay.io/fleet-img:latest"},
			incomingOs:          nil,
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device clears existing catalogItemRef it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"}},
			incomingOs:          nil,
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()

			seedCatalogItemsForOs(st, tt.existingOs)
			seedCatalogItemsForOs(st, tt.incomingOs)

			metadata := domain.ObjectMeta{Name: lo.ToPtr("pkg-dev"), Owner: tt.owner}
			if tt.owner != nil {
				metadata.OwnerUid = lo.ToPtr(uuid.NewString())
			}
			existing := domain.Device{
				Metadata: metadata,
				Spec:     &domain.DeviceSpec{Os: tt.existingOs},
				Status:   &domain.DeviceStatus{Capabilities: tt.capabilities},
			}
			_, err := st.device.Create(ctx, orgId, &existing, nil)
			require.NoError(t, err)

			incoming := domain.Device{
				Metadata: domain.ObjectMeta{Name: lo.ToPtr("pkg-dev")},
				Spec:     &domain.DeviceSpec{Os: tt.incomingOs},
			}
			_, status := svc.ReplaceDevice(ctx, orgId, "pkg-dev", incoming, nil, tt.enforceOwnership, tt.enforceCapabilities)
			require.Equal(t, tt.wantCode, status.Code)
			if tt.wantMessage != "" {
				require.Equal(t, tt.wantMessage, status.Message)
			}
		})
	}
}

func TestPatchDevicePackageModeOsReject(t *testing.T) {
	tests := []struct {
		name         string
		capabilities *domain.DeviceCapabilities
		existingOs   *domain.DeviceOsSpec
		// patchOs seeds catalog items required for patch validation when the
		// patch introduces a catalogItemRef (typed; not reverse-parsed from the patch).
		patchOs             *domain.DeviceOsSpec
		owner               *string
		patch               domain.PatchRequest
		enforceOwnership    bool
		enforceCapabilities bool
		wantCode            int32
		wantMessage         string
	}{
		{
			name:                "When package-mode device gets patch adding os.image with enforceCapabilities it should return 400",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			patch:               patchAddOsImage("quay.io/img:latest"),
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusBadRequest,
			wantMessage:         flterrors.ErrOsTargetNotSupportedOnPackageMode.Error(),
		},
		{
			name:                "When package-mode device gets non-OS patch it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			patch:               patchAddLabel("env", "prod"),
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device already has os.image and gets non-OS patch it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{Image: "quay.io/fleet-img:latest"},
			patch:               patchAddLabel("env", "prod"),
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device gets patch adding os.image with enforceCapabilities=false it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			patch:               patchAddOsImage("quay.io/img:latest"),
			enforceOwnership:    true,
			enforceCapabilities: false,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device gets patch adding os.image with enforceOwnership=false and enforceCapabilities=true it should return 400",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			patch:               patchAddOsImage("quay.io/img:latest"),
			enforceOwnership:    false,
			enforceCapabilities: true,
			wantCode:            http.StatusBadRequest,
			wantMessage:         flterrors.ErrOsTargetNotSupportedOnPackageMode.Error(),
		},
		{
			name:         "When owned package-mode device gets OS patch with enforceOwnership=true and enforceCapabilities=false it should return ownership conflict",
			capabilities: &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:   &domain.DeviceOsSpec{Image: "quay.io/fleet-img:latest"},
			owner:        lo.ToPtr("Fleet/test"),
			patch: func() domain.PatchRequest {
				var value interface{} = "quay.io/other-img:latest"
				return domain.PatchRequest{{Op: "replace", Path: "/spec/os/image", Value: &value}}
			}(),
			enforceOwnership:    true,
			enforceCapabilities: false,
			wantCode:            http.StatusConflict,
			wantMessage:         flterrors.ErrUpdatingResourceWithOwnerNotAllowed.Error(),
		},
		{
			name:         "When package-mode device gets patch adding catalogItemRef it should return 400",
			capabilities: &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			patchOs: &domain.DeviceOsSpec{
				CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"},
			},
			patch:               patchAddCatalogItemRef("cat", "os", "v1"),
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusBadRequest,
			wantMessage:         flterrors.ErrOsTargetNotSupportedOnPackageMode.Error(),
		},
		{
			name:                "When package-mode device already has catalogItemRef and gets non-OS patch it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{CatalogItemRef: &domain.CatalogItemRefSpec{Catalog: "cat", Item: "os", Version: "v1"}},
			patch:               patchAddLabel("env", "prod"),
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
		{
			name:                "When package-mode device gets patch removing existing os it should allow",
			capabilities:        &domain.DeviceCapabilities{OsMode: lo.ToPtr(domain.OsModePackage)},
			existingOs:          &domain.DeviceOsSpec{Image: "quay.io/fleet-img:latest"},
			patch:               domain.PatchRequest{{Op: "remove", Path: "/spec/os"}},
			enforceOwnership:    true,
			enforceCapabilities: true,
			wantCode:            http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			ctx := context.Background()
			orgId := uuid.New()

			seedCatalogItemsForOs(st, tt.existingOs)
			seedCatalogItemsForOs(st, tt.patchOs)

			status := domain.NewDeviceStatus()
			status.Capabilities = tt.capabilities
			metadata := domain.ObjectMeta{
				Name:   lo.ToPtr("pkg-dev"),
				Owner:  tt.owner,
				Labels: &map[string]string{"env": "staging"},
			}
			if tt.owner != nil {
				metadata.OwnerUid = lo.ToPtr(uuid.NewString())
			}
			existing := domain.Device{
				Metadata: metadata,
				Spec:     &domain.DeviceSpec{Os: tt.existingOs},
				Status:   &status,
			}
			_, err := st.device.Create(ctx, orgId, &existing, nil)
			require.NoError(t, err)

			_, st2 := svc.PatchDevice(ctx, orgId, "pkg-dev", tt.patch, tt.enforceOwnership, tt.enforceCapabilities)
			require.Equal(t, tt.wantCode, st2.Code)
			if tt.wantMessage != "" {
				require.Equal(t, tt.wantMessage, st2.Message)
			}
		})
	}
}

func patchAddOsImage(image string) domain.PatchRequest {
	var value interface{} = map[string]interface{}{"image": image}
	return domain.PatchRequest{{Op: "add", Path: "/spec/os", Value: &value}}
}

func patchAddCatalogItemRef(catalog, item, version string) domain.PatchRequest {
	var value interface{} = map[string]interface{}{
		"catalogItemRef": map[string]interface{}{
			"catalog": catalog,
			"item":    item,
			"version": version,
		},
	}
	return domain.PatchRequest{{Op: "add", Path: "/spec/os", Value: &value}}
}

func patchAddLabel(key, value string) domain.PatchRequest {
	var v interface{} = value
	return domain.PatchRequest{{Op: "replace", Path: "/metadata/labels/" + key, Value: &v}}
}

func seedCatalogItemsForOs(st *fakeStore, os *domain.DeviceOsSpec) {
	if os == nil || os.CatalogItemRef == nil {
		return
	}
	ref := os.CatalogItemRef
	key := ref.Catalog + "/" + ref.Item
	existing, ok := st.catalog.items[key]
	if !ok {
		st.catalog.items[key] = makeCatalogItem(domain.CatalogItemTypeOS, ref.Version)
		return
	}
	for _, v := range existing.Spec.Versions {
		if v.Version == ref.Version {
			return
		}
	}
	existing.Spec.Versions = append(existing.Spec.Versions, domain.CatalogItemVersion{Version: ref.Version})
}

func makeCatalogItem(itemType domain.CatalogItemType, versions ...string) *domain.CatalogItem {
	var versionList []domain.CatalogItemVersion
	for _, v := range versions {
		versionList = append(versionList, domain.CatalogItemVersion{Version: v})
	}
	return &domain.CatalogItem{
		Spec: domain.CatalogItemSpec{
			Type:     itemType,
			Versions: versionList,
		},
	}
}

func makeAppSpec(t *testing.T, catalog, item, version string) domain.ApplicationProviderSpec {
	t.Helper()
	container := domain.ContainerApplication{
		AppType: domain.AppTypeContainer,
		Name:    lo.ToPtr("myapp"),
	}
	err := container.FromCatalogItemRefApplicationProviderSpec(domain.CatalogItemRefApplicationProviderSpec{
		CatalogItemRef: domain.CatalogItemRefSpec{
			Catalog: catalog,
			Item:    item,
			Version: version,
		},
	})
	require.NoError(t, err)
	var spec domain.ApplicationProviderSpec
	err = spec.FromContainerApplication(container)
	require.NoError(t, err)
	return spec
}

func TestCreateDevice_CatalogItemRefValidation(t *testing.T) {
	t.Run("When OS refs a valid catalog item version it should succeed", func(t *testing.T) {
		st, _, svc := newTestHandler()
		st.catalog.items["mycat/myitem"] = makeCatalogItem(domain.CatalogItemTypeOS, "1.0.0", "2.0.0")
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec: &domain.DeviceSpec{
				Os: &domain.DeviceOsSpec{
					CatalogItemRef: &domain.CatalogItemRefSpec{
						Catalog: "mycat",
						Item:    "myitem",
						Version: "1.0.0",
					},
				},
			},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusCreated), status.Code)
	})

	t.Run("When OS refs a nonexistent catalog item it should return bad request", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec: &domain.DeviceSpec{
				Os: &domain.DeviceOsSpec{
					CatalogItemRef: &domain.CatalogItemRefSpec{
						Catalog: "mycat",
						Item:    "missing",
						Version: "1.0.0",
					},
				},
			},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
		require.Contains(t, status.Message, "mycat/missing")
	})

	t.Run("When OS refs a nonexistent version it should return bad request", func(t *testing.T) {
		st, _, svc := newTestHandler()
		st.catalog.items["mycat/myitem"] = makeCatalogItem(domain.CatalogItemTypeOS, "1.0.0")
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec: &domain.DeviceSpec{
				Os: &domain.DeviceOsSpec{
					CatalogItemRef: &domain.CatalogItemRefSpec{
						Catalog: "mycat",
						Item:    "myitem",
						Version: "9.9.9",
					},
				},
			},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
		require.Contains(t, status.Message, "9.9.9")
	})

	t.Run("When app refs a valid catalog item version it should succeed", func(t *testing.T) {
		st, _, svc := newTestHandler()
		st.catalog.items["mycat/myapp"] = makeCatalogItem(domain.CatalogItemTypeContainer, "1.0.0")
		ctx := context.Background()
		orgId := uuid.New()
		app := makeAppSpec(t, "mycat", "myapp", "1.0.0")
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec: &domain.DeviceSpec{
				Applications: &[]domain.ApplicationProviderSpec{app},
			},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusCreated), status.Code)
	})

	t.Run("When app refs a nonexistent catalog item it should return bad request", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		app := makeAppSpec(t, "mycat", "badapp", "1.0.0")
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec: &domain.DeviceSpec{
				Applications: &[]domain.ApplicationProviderSpec{app},
			},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
		require.Contains(t, status.Message, "mycat/badapp")
	})

	t.Run("When device has no catalog refs it should succeed without catalog lookup", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec:     &domain.DeviceSpec{},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusCreated), status.Code)
	})

	t.Run("When catalog store is nil it should skip validation", func(t *testing.T) {
		st := newFakeStore()
		ev := &fakeEvents{}
		svc := NewDeviceServiceHandler(st.device, nil, st.fleet, ev, nil, "agent.example.com", logrus.New())
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec: &domain.DeviceSpec{
				Os: &domain.DeviceOsSpec{
					CatalogItemRef: &domain.CatalogItemRefSpec{
						Catalog: "missing",
						Item:    "missing",
						Version: "1.0.0",
					},
				},
			},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusCreated), status.Code)
	})
}

func makeCatalogItemWithSchema(itemType domain.CatalogItemType, version string, configSchema *map[string]interface{}) *domain.CatalogItem {
	return &domain.CatalogItem{
		Spec: domain.CatalogItemSpec{
			Type: itemType,
			Versions: []domain.CatalogItemVersion{
				{
					Version:      version,
					ConfigSchema: configSchema,
					Channels:     []string{"stable"},
					References:   map[domain.CatalogItemArtifactType]string{},
				},
			},
		},
	}
}

func makeAppSpecWithEnvVars(t *testing.T, catalog, item, version string, envVars *map[string]string) domain.ApplicationProviderSpec {
	t.Helper()
	container := domain.ContainerApplication{
		AppType: domain.AppTypeContainer,
		Name:    lo.ToPtr("myapp"),
		EnvVars: envVars,
	}
	err := container.FromCatalogItemRefApplicationProviderSpec(domain.CatalogItemRefApplicationProviderSpec{
		CatalogItemRef: domain.CatalogItemRefSpec{
			Catalog: catalog,
			Item:    item,
			Version: version,
		},
	})
	require.NoError(t, err)
	var spec domain.ApplicationProviderSpec
	err = spec.FromContainerApplication(container)
	require.NoError(t, err)
	return spec
}

func TestCreateDevice_ConfigSchemaValidation(t *testing.T) {
	requireEnvVarsSchema := &map[string]interface{}{
		"type":     "object",
		"required": []interface{}{"envVars"},
		"properties": map[string]interface{}{
			"envVars": map[string]interface{}{"type": "object"},
		},
	}

	t.Run("When app conforms to configSchema it should succeed", func(t *testing.T) {
		st, _, svc := newTestHandler()
		st.catalog.items["mycat/myitem"] = makeCatalogItemWithSchema(domain.CatalogItemTypeContainer, "1.0.0", requireEnvVarsSchema)
		ctx := context.Background()
		orgId := uuid.New()
		app := makeAppSpecWithEnvVars(t, "mycat", "myitem", "1.0.0", &map[string]string{"KEY": "val"})
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec:     &domain.DeviceSpec{Applications: &[]domain.ApplicationProviderSpec{app}},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusCreated), status.Code)
	})

	t.Run("When app violates configSchema it should return bad request", func(t *testing.T) {
		st, _, svc := newTestHandler()
		st.catalog.items["mycat/myitem"] = makeCatalogItemWithSchema(domain.CatalogItemTypeContainer, "1.0.0", requireEnvVarsSchema)
		ctx := context.Background()
		orgId := uuid.New()
		app := makeAppSpecWithEnvVars(t, "mycat", "myitem", "1.0.0", nil)
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec:     &domain.DeviceSpec{Applications: &[]domain.ApplicationProviderSpec{app}},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
		require.Contains(t, status.Message, "configSchema")
	})

	t.Run("When catalog item has no configSchema it should succeed", func(t *testing.T) {
		st, _, svc := newTestHandler()
		st.catalog.items["mycat/myitem"] = makeCatalogItem(domain.CatalogItemTypeContainer, "1.0.0")
		ctx := context.Background()
		orgId := uuid.New()
		app := makeAppSpecWithEnvVars(t, "mycat", "myitem", "1.0.0", nil)
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec:     &domain.DeviceSpec{Applications: &[]domain.ApplicationProviderSpec{app}},
		}
		_, status := svc.CreateDevice(ctx, orgId, device)
		require.Equal(t, int32(http.StatusCreated), status.Code)
	})
}

func TestReplaceDevice_CatalogItemRefValidation(t *testing.T) {
	t.Run("When replacing with a valid catalog ref it should succeed", func(t *testing.T) {
		st, _, svc := newTestHandler()
		st.catalog.items["mycat/myitem"] = makeCatalogItem(domain.CatalogItemTypeOS, "1.0.0")
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec: &domain.DeviceSpec{
				Os: &domain.DeviceOsSpec{
					CatalogItemRef: &domain.CatalogItemRefSpec{
						Catalog: "mycat",
						Item:    "myitem",
						Version: "1.0.0",
					},
				},
			},
		}
		_, status := svc.ReplaceDevice(ctx, orgId, "dev1", device, nil, false, false)
		require.True(t, status.Code == http.StatusOK || status.Code == http.StatusCreated)
	})

	t.Run("When replacing with a nonexistent catalog item it should return bad request", func(t *testing.T) {
		_, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()
		device := domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec: &domain.DeviceSpec{
				Os: &domain.DeviceOsSpec{
					CatalogItemRef: &domain.CatalogItemRefSpec{
						Catalog: "mycat",
						Item:    "missing",
						Version: "1.0.0",
					},
				},
			},
		}
		_, status := svc.ReplaceDevice(ctx, orgId, "dev1", device, nil, false, false)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
	})
}

func TestPatchDevice_CatalogItemRefValidation(t *testing.T) {
	t.Run("When patching to add an invalid catalog ref it should return bad request", func(t *testing.T) {
		st, _, svc := newTestHandler()
		ctx := context.Background()
		orgId := uuid.New()

		existing := &domain.Device{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr("dev1")},
			Spec:     &domain.DeviceSpec{},
			Status:   lo.ToPtr(domain.NewDeviceStatus()),
		}
		_, err := st.device.Create(ctx, orgId, existing, nil)
		require.NoError(t, err)

		var value interface{} = map[string]any{
			"catalogItemRef": map[string]any{
				"catalog": "mycat",
				"item":    "noexist",
				"version": "1.0.0",
			},
		}
		patch := domain.PatchRequest{
			{Op: "add", Path: "/spec/os", Value: &value},
		}
		_, status := svc.PatchDevice(ctx, orgId, "dev1", patch, false, false)
		require.Equal(t, int32(http.StatusBadRequest), status.Code)
		require.Contains(t, status.Message, "mycat/noexist")
	})
}
