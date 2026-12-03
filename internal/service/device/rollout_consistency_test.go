package device

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/rendered"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestRenderedGenerationGuard(t *testing.T) {
	for _, changeDuringWrite := range []bool{false, true} {
		name := "When an unchanged render matches the device generation it should succeed"
		if changeDuringWrite {
			name = "When the device changes after rendering it should retain newer output"
		}
		t.Run(name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			orgID := uuid.New()
			holdTestDevice(t, st, orgID, nil, nil, nil)
			st.device.devices["dev"].Metadata.Generation = lo.ToPtr(int64(7))
			if changeDuringWrite {
				st.device.beforeMutate = func(int) { st.device.devices["dev"].Metadata.Generation = lo.ToPtr(int64(8)) }
			}
			status := svc.UpdateRenderedDevice(context.Background(), orgID, "dev", "new-config", "new-apps", "", "hash", "os:2", nil, false, nil, RenderedDeviceOptions{ExpectedGeneration: lo.ToPtr(int64(7))})
			if changeDuringWrite {
				require.EqualValues(t, http.StatusConflict, status.Code)
				assert.Equal(t, "previous-config", st.device.rendered["dev"].Config)
				assert.Equal(t, "1", (*st.device.devices["dev"].Metadata.Annotations)[domain.DeviceAnnotationRenderedVersion])
			} else {
				require.EqualValues(t, http.StatusOK, status.Code, status.Message)
				assert.Equal(t, "previous-config", st.device.rendered["dev"].Config)
			}
		})
	}
}

type renderVersionTestKV struct{ kvstore.KVStore }

func (renderVersionTestKV) SetIfGreater(context.Context, string, int64) (bool, error) {
	return false, nil
}

func TestRenderedOCIAssociationReplacement(t *testing.T) {
	provider := queues.NewMockProvider(gomock.NewController(t))
	provider.EXPECT().NewPubSubPublisher(gomock.Any(), gomock.Any()).Return(nil, nil)
	provider.EXPECT().NewPubSubSubscriber(gomock.Any(), gomock.Any()).Return(nil, nil)
	require.NoError(t, rendered.Bus.Initialize(t.Context(), renderVersionTestKV{}, provider, time.Second, logrus.New()))
	populated := &model.OCIRepositoryAssociationSet{Associations: []model.OCIRepositoryAssociation{{RepositoryName: "repo", SelectedSupplier: true, ApplicationNames: []string{"app"}}}}
	empty := &model.OCIRepositoryAssociationSet{}
	for _, tc := range []struct {
		name, hash string
		owner      *string
		refs       *model.OCIRepositoryAssociationSet
		generation int64
		held       bool
		conflict   bool
		wantWrite  bool
	}{
		{name: "When publication succeeds it should forward the replacement", hash: "next", refs: populated, generation: 7, wantWrite: true},
		{name: "When publication has no OCI needs it should forward an empty replacement", hash: "next", refs: empty, generation: 7, wantWrite: true},
		{name: "When publication omits a replacement it should leave OCI refs alone", hash: "next", generation: 7},
		{name: "When a render is unchanged it should leave OCI refs alone", hash: "hash", refs: empty, generation: 7},
		{name: "When generation changes it should reject new OCI associations", hash: "next", refs: empty, generation: 6, conflict: true},
		{name: "When fleet ownership changes it should reject new OCI associations", hash: "next", refs: empty, generation: 7, owner: lo.ToPtr("Fleet/new"), conflict: true},
		{name: "When firmware holds publication it should leave OCI refs alone", hash: "next", refs: empty, generation: 7, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			orgID := uuid.New()
			var firmware *domain.FirmwareSpec
			if tc.held {
				firmware = &domain.FirmwareSpec{}
			}
			holdTestDevice(t, st, orgID, tc.owner, firmware, nil)
			st.device.devices["dev"].Metadata.Generation = lo.ToPtr(int64(7))
			status := svc.UpdateRenderedDevice(t.Context(), orgID, "dev", "new-config", "new-apps", "", tc.hash, "os:2", nil, false, nil,
				RenderedDeviceOptions{ExpectedGeneration: &tc.generation, OCIRepositoryAssociations: tc.refs})
			switch {
			case tc.conflict:
				require.EqualValues(t, http.StatusConflict, status.Code)
			case tc.held:
				require.True(t, IsFirmwareHold(status), status.Message)
			default:
				require.EqualValues(t, http.StatusOK, status.Code, status.Message)
			}
			if tc.wantWrite {
				require.Equal(t, tc.refs, st.device.publishedOCIRefs)
			} else {
				require.Nil(t, st.device.publishedOCIRefs)
			}
		})
	}
}

func TestFleetSpecAndReferences(t *testing.T) {
	for _, moved := range []bool{false, true} {
		name := "When reference replacement fails it should keep the previous rollout marker"
		if moved {
			name = "When ownership changes before rollout commits it should retain the new fleet references"
		}
		t.Run(name, func(t *testing.T) {
			st, _, svc := newTestHandler()
			orgID := uuid.New()
			owner := "Fleet/old"
			holdTestDevice(t, st, orgID, &owner, nil, nil)
			st.device.fleetRefs = map[string][]model.DependencyRef{"dev": {{ResourceKey: "previous"}}}
			if moved {
				st.device.beforeMutate = func(int) {
					st.device.devices["dev"].Metadata.Owner = lo.ToPtr("Fleet/new")
					st.device.fleetRefs["dev"] = []model.DependencyRef{{ResourceKey: "new-fleet"}}
				}
			} else {
				st.device.fleetRefsWriteErr = errors.New("injected reference failure")
			}
			refs := []model.DependencyRef{{ResourceKey: "target"}}
			_, status := svc.ReplaceDeviceSpec(context.Background(), orgID, "dev", &owner, domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "os:2"}}, map[string]string{domain.DeviceAnnotationTemplateVersion: "target"}, nil, SpecUpdateOptions{FleetDependencyRefs: &refs})
			require.NotEqualValues(t, http.StatusOK, status.Code)
			assert.Equal(t, "os:1", st.device.devices["dev"].Spec.Os.Image)
			assert.NotContains(t, *st.device.devices["dev"].Metadata.Annotations, domain.DeviceAnnotationTemplateVersion)
			if moved {
				assert.Equal(t, "new-fleet", st.device.fleetRefs["dev"][0].ResourceKey)
			} else {
				assert.Equal(t, "previous", st.device.fleetRefs["dev"][0].ResourceKey)
				st.device.fleetRefsWriteErr = nil
				_, status = svc.ReplaceDeviceSpec(context.Background(), orgID, "dev", &owner, domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "os:2"}}, map[string]string{domain.DeviceAnnotationTemplateVersion: "target"}, nil, SpecUpdateOptions{FleetDependencyRefs: &refs})
				require.EqualValues(t, http.StatusOK, status.Code, status.Message)
				assert.Equal(t, "target", st.device.fleetRefs["dev"][0].ResourceKey)
			}
		})
	}
}

func TestFakeTransactionRestoresRenderedAndLastSeen(t *testing.T) {
	st, _, _ := newTestHandler()
	orgID := uuid.New()
	holdTestDevice(t, st, orgID, nil, nil, nil)
	before := time.Now().UTC()
	st.device.lastSeen["dev"] = &before
	err := st.device.WithTransaction(context.Background(), func(ctx context.Context) error {
		_, _, _, err := st.device.Mutate(ctx, orgID, "dev", nil, func(m *devicestore.DeviceMutation) error {
			m.Rendered = &devicestore.DeviceRendered{Config: "uncommitted"}
			m.Device.Status.LastSeen = lo.ToPtr(before.Add(time.Hour))
			return nil
		})
		require.NoError(t, err)
		return errors.New("rollback")
	})
	require.Error(t, err)
	assert.Equal(t, "previous-config", st.device.rendered["dev"].Config)
	assert.Equal(t, before, *st.device.lastSeen["dev"])
}
