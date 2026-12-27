package tasks

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func newTestFleetSelectorLogic(t *testing.T, deviceSvc deviceservice.Service, fleetSvc fleetservice.Service, event domain.Event) FleetSelectorMatchingLogic {
	t.Helper()
	log := logrus.New()
	log.SetLevel(logrus.DebugLevel)
	return FleetSelectorMatchingLogic{
		log:          log,
		deviceSvc:    deviceSvc,
		fleetSvc:     fleetSvc,
		orgId:        uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		event:        event,
		itemsPerPage: 100,
	}
}

func makeDeviceWithEnrollmentHooks(name string, labels map[string]string, owner string, condStatus domain.ConditionStatus, condReason string) domain.Device {
	device := domain.Device{
		Metadata: domain.ObjectMeta{
			Name:   lo.ToPtr(name),
			Labels: &labels,
		},
		Status: &domain.DeviceStatus{
			Conditions: []domain.Condition{
				{
					Type:   domain.ConditionTypeDeviceEnrollmentHooks,
					Status: condStatus,
					Reason: condReason,
				},
			},
		},
	}
	if owner != "" {
		device.Metadata.Owner = util.SetResourceOwner(domain.FleetKind, owner)
	}
	return device
}

func makeDeviceWithoutEnrollmentHooks(name string, labels map[string]string, owner string) domain.Device {
	device := domain.Device{
		Metadata: domain.ObjectMeta{
			Name:   lo.ToPtr(name),
			Labels: &labels,
		},
		Status: &domain.DeviceStatus{
			Conditions: []domain.Condition{},
		},
	}
	if owner != "" {
		device.Metadata.Owner = util.SetResourceOwner(domain.FleetKind, owner)
	}
	return device
}

func TestDeviceLabelsUpdated_EnrollmentHooksGate(t *testing.T) {
	orgId := uuid.MustParse("00000000-0000-0000-0000-000000000001")

	t.Run("When device has EnrollmentHooks False it should skip fleet matching", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockFleetSvc := fleetservice.NewMockService(ctrl)

		deviceName := "gated-device"
		gatedDevice := makeDeviceWithEnrollmentHooks(deviceName, map[string]string{"env": "prod"}, "my-fleet",
			domain.ConditionStatusFalse, v1beta1.EnrollmentHooksReasonPending)

		event := domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: domain.DeviceKind,
				Name: deviceName,
			},
		}

		// GetDevice is called, returns a gated device
		mockDeviceSvc.EXPECT().GetDevice(gomock.Any(), orgId, deviceName).
			Return(&gatedDevice, domain.StatusOK())

		// No further calls expected — the gate short-circuits
		logic := newTestFleetSelectorLogic(t, mockDeviceSvc, mockFleetSvc, event)
		err := logic.DeviceLabelsUpdated(context.Background())
		require.NoError(t, err)
	})

	t.Run("When device has EnrollmentHooks True it should proceed with fleet matching", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockFleetSvc := fleetservice.NewMockService(ctrl)

		deviceName := "ungated-device"
		labels := map[string]string{"env": "prod"}
		ungatedDevice := makeDeviceWithEnrollmentHooks(deviceName, labels, "my-fleet",
			domain.ConditionStatusTrue, v1beta1.EnrollmentHooksReasonSucceeded)

		event := domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: domain.DeviceKind,
				Name: deviceName,
			},
		}

		// GetDevice returns an ungated device with a fleet owner
		mockDeviceSvc.EXPECT().GetDevice(gomock.Any(), orgId, deviceName).
			Return(&ungatedDevice, domain.StatusOK())

		// Device is not gated, so fleet matching proceeds.
		// ListFleets is called to find matching fleets.
		mockFleetSvc.EXPECT().ListFleets(gomock.Any(), orgId, gomock.Any()).
			Return(&domain.FleetList{
				Items: []domain.Fleet{
					{
						Metadata: domain.ObjectMeta{Name: lo.ToPtr("my-fleet")},
						Spec:     domain.FleetSpec{Selector: &domain.LabelSelector{MatchLabels: &labels}},
					},
				},
			}, domain.StatusOK())

		// Single fleet matches current owner — no owner update needed.
		// MultipleOwners condition message unchanged (both empty) — no condition update call.

		logic := newTestFleetSelectorLogic(t, mockDeviceSvc, mockFleetSvc, event)
		err := logic.DeviceLabelsUpdated(context.Background())
		require.NoError(t, err)
	})

	t.Run("When device has no EnrollmentHooks condition it should proceed with fleet matching", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockFleetSvc := fleetservice.NewMockService(ctrl)

		deviceName := "no-hooks-device"
		labels := map[string]string{"env": "prod"}
		device := makeDeviceWithoutEnrollmentHooks(deviceName, labels, "my-fleet")

		event := domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: domain.DeviceKind,
				Name: deviceName,
			},
		}

		mockDeviceSvc.EXPECT().GetDevice(gomock.Any(), orgId, deviceName).
			Return(&device, domain.StatusOK())

		// No EnrollmentHooks condition, so proceeds to fleet matching
		mockFleetSvc.EXPECT().ListFleets(gomock.Any(), orgId, gomock.Any()).
			Return(&domain.FleetList{
				Items: []domain.Fleet{
					{
						Metadata: domain.ObjectMeta{Name: lo.ToPtr("my-fleet")},
						Spec:     domain.FleetSpec{Selector: &domain.LabelSelector{MatchLabels: &labels}},
					},
				},
			}, domain.StatusOK())

		// Single fleet matches current owner — no owner update or condition update needed.

		logic := newTestFleetSelectorLogic(t, mockDeviceSvc, mockFleetSvc, event)
		err := logic.DeviceLabelsUpdated(context.Background())
		require.NoError(t, err)
	})
}

func TestFleetSelectorUpdated_EnrollmentHooksGate(t *testing.T) {
	orgId := uuid.MustParse("00000000-0000-0000-0000-000000000001")

	t.Run("When fleet selector matches gated and ungated devices it should skip gated devices", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockFleetSvc := fleetservice.NewMockService(ctrl)

		fleetName := "test-fleet"
		labels := map[string]string{"env": "prod"}

		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(fleetName)},
			Spec:     domain.FleetSpec{Selector: &domain.LabelSelector{MatchLabels: &labels}},
		}

		// Gated device — should be skipped by the primary gate
		gatedDevice := makeDeviceWithEnrollmentHooks("gated-dev", labels, "",
			domain.ConditionStatusFalse, v1beta1.EnrollmentHooksReasonPending)

		// Ungated device — should be processed normally
		ungatedDevice := makeDeviceWithEnrollmentHooks("ungated-dev", labels, "",
			domain.ConditionStatusTrue, v1beta1.EnrollmentHooksReasonSucceeded)

		event := domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: domain.FleetKind,
				Name: fleetName,
			},
		}

		// GetFleet returns the fleet
		mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).
			Return(fleet, domain.StatusOK())

		// recomputeDevices: list devices of a deleted fleet with this name
		mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
			Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK()).
			Times(1)

		// handleOrphanedDevices: list devices owned by this fleet that don't match
		mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
			Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK()).
			Times(1)

		// handleDevicesMatchingFleet: list devices matching the fleet's labels —
		// returns both gated and ungated
		mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
			Return(&domain.DeviceList{
				Items: []domain.Device{gatedDevice, ungatedDevice},
			}, domain.StatusOK()).
			Times(1)

		// ListFleets is called (lazy fetcher) for recomputing ownership of ungated device
		mockFleetSvc.EXPECT().ListFleets(gomock.Any(), orgId, gomock.Any()).
			Return(&domain.FleetList{Items: []domain.Fleet{*fleet}}, domain.StatusOK())

		// Ungated device: recomputeDeviceOwnership sets owner (no existing owner → new owner)
		mockDeviceSvc.EXPECT().SetDeviceOwner(gomock.Any(), orgId, "ungated-dev", gomock.Any(), gomock.Any()).
			Return(&ungatedDevice, domain.StatusOK())
		mockDeviceSvc.EXPECT().UpdateServerSideDeviceStatus(gomock.Any(), orgId, "ungated-dev").
			Return(nil)
		// MultipleOwners condition message unchanged (both empty) — no condition update call.

		// handleDevicesWithMultipleOwnersCondition: no devices with condition
		mockDeviceSvc.EXPECT().ListDevicesByServiceCondition(gomock.Any(), orgId,
			string(domain.ConditionTypeDeviceMultipleOwners), string(domain.ConditionStatusTrue), gomock.Any()).
			Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK())

		logic := newTestFleetSelectorLogic(t, mockDeviceSvc, mockFleetSvc, event)
		err := logic.FleetSelectorUpdated(context.Background())
		require.NoError(t, err)

		// The gated device should not have any SetDeviceOwner or
		// SetDeviceServiceConditions calls — verified by gomock
		// (any unexpected call would fail the test).
	})

	t.Run("When an orphaned device has EnrollmentHooks False it should skip ownership recomputation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockFleetSvc := fleetservice.NewMockService(ctrl)

		fleetName := "test-fleet"
		labels := map[string]string{"env": "prod"}
		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(fleetName)},
			Spec:     domain.FleetSpec{Selector: &domain.LabelSelector{MatchLabels: &labels}},
		}
		gatedDevice := makeDeviceWithEnrollmentHooks("gated-orphaned-dev", map[string]string{"env": "dev"}, fleetName,
			domain.ConditionStatusFalse, v1beta1.EnrollmentHooksReasonPending)

		event := domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: domain.FleetKind,
				Name: fleetName,
			},
		}

		gomock.InOrder(
			mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
				Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK()),
			mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).
				Return(fleet, domain.StatusOK()),
			mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
				Return(&domain.DeviceList{Items: []domain.Device{gatedDevice}}, domain.StatusOK()),
			mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
				Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK()),
			mockDeviceSvc.EXPECT().ListDevicesByServiceCondition(gomock.Any(), orgId,
				string(domain.ConditionTypeDeviceMultipleOwners), string(domain.ConditionStatusTrue), gomock.Any()).
				Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK()),
		)

		logic := newTestFleetSelectorLogic(t, mockDeviceSvc, mockFleetSvc, event)
		err := logic.FleetSelectorUpdated(context.Background())
		require.NoError(t, err)
	})

	t.Run("When a multiple-owner device has EnrollmentHooks False it should skip ownership recomputation", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockFleetSvc := fleetservice.NewMockService(ctrl)

		fleetName := "test-fleet"
		labels := map[string]string{"env": "prod"}
		fleet := &domain.Fleet{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(fleetName)},
			Spec:     domain.FleetSpec{Selector: &domain.LabelSelector{MatchLabels: &labels}},
		}
		gatedDevice := makeDeviceWithEnrollmentHooks("gated-multiple-owner-dev", labels, fleetName,
			domain.ConditionStatusFalse, v1beta1.EnrollmentHooksReasonPending)
		gatedDevice.Status.Conditions = append(gatedDevice.Status.Conditions, domain.Condition{
			Type:   domain.ConditionTypeDeviceMultipleOwners,
			Status: domain.ConditionStatusTrue,
		})

		event := domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: domain.FleetKind,
				Name: fleetName,
			},
		}

		gomock.InOrder(
			mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
				Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK()),
			mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).
				Return(fleet, domain.StatusOK()),
			mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
				Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK()),
			mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
				Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK()),
			mockDeviceSvc.EXPECT().ListDevicesByServiceCondition(gomock.Any(), orgId,
				string(domain.ConditionTypeDeviceMultipleOwners), string(domain.ConditionStatusTrue), gomock.Any()).
				Return(&domain.DeviceList{Items: []domain.Device{gatedDevice}}, domain.StatusOK()),
		)

		logic := newTestFleetSelectorLogic(t, mockDeviceSvc, mockFleetSvc, event)
		err := logic.FleetSelectorUpdated(context.Background())
		require.NoError(t, err)
	})

	t.Run("When a gated device is owned by a deleted or empty-selector fleet it should defer ownership recomputation", func(t *testing.T) {
		fleetName := "test-fleet"
		gatedDevice := makeDeviceWithEnrollmentHooks("gated-owned-dev", map[string]string{"env": "prod"}, fleetName,
			domain.ConditionStatusFalse, v1beta1.EnrollmentHooksReasonPending)

		tests := []struct {
			name        string
			fleet       *domain.Fleet
			fleetStatus domain.Status
			lists       int
		}{
			{
				name:        "deleted fleet",
				fleetStatus: domain.Status{Code: http.StatusNotFound},
				lists:       1,
			},
			{
				name:  "empty selector",
				lists: 2,
				fleet: &domain.Fleet{
					Metadata: domain.ObjectMeta{Name: lo.ToPtr(fleetName)},
				},
				fleetStatus: domain.StatusOK(),
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				ctrl := gomock.NewController(t)
				defer ctrl.Finish()

				mockDeviceSvc := deviceservice.NewMockService(ctrl)
				mockFleetSvc := fleetservice.NewMockService(ctrl)
				event := domain.Event{
					InvolvedObject: domain.ObjectReference{Kind: domain.FleetKind, Name: fleetName},
				}

				mockFleetSvc.EXPECT().GetFleet(gomock.Any(), orgId, fleetName, gomock.Any()).
					Return(tt.fleet, tt.fleetStatus)
				mockDeviceSvc.EXPECT().ListDevices(gomock.Any(), orgId, gomock.Any(), gomock.Any()).
					Return(&domain.DeviceList{Items: []domain.Device{gatedDevice}}, domain.StatusOK()).
					Times(tt.lists)
				mockDeviceSvc.EXPECT().ListDevicesByServiceCondition(gomock.Any(), orgId,
					string(domain.ConditionTypeDeviceMultipleOwners), string(domain.ConditionStatusTrue), gomock.Any()).
					Return(&domain.DeviceList{Items: []domain.Device{}}, domain.StatusOK())

				logic := newTestFleetSelectorLogic(t, mockDeviceSvc, mockFleetSvc, event)
				err := logic.FleetSelectorUpdated(context.Background())
				require.NoError(t, err)
			})
		}
	})

	t.Run("When device not found it should return nil (no error)", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockDeviceSvc := deviceservice.NewMockService(ctrl)
		mockFleetSvc := fleetservice.NewMockService(ctrl)

		event := domain.Event{
			InvolvedObject: domain.ObjectReference{
				Kind: domain.DeviceKind,
				Name: "deleted-device",
			},
		}

		mockDeviceSvc.EXPECT().GetDevice(gomock.Any(), orgId, "deleted-device").
			Return(nil, domain.Status{Code: http.StatusNotFound})

		logic := newTestFleetSelectorLogic(t, mockDeviceSvc, mockFleetSvc, event)
		err := logic.DeviceLabelsUpdated(context.Background())
		require.NoError(t, err)
	})
}

// fakeOwnership is a device and a fleet service on data in memory.
type fakeOwnership struct {
	fleets  map[string]domain.Fleet
	devices map[string]domain.Device
	owners  []string // the writes, as "device=name/uid"
	refuse  func()   // runs once instead of the first write, which gets a conflict
}

func fleetWithUID(name, uid string, selector map[string]string) domain.Fleet {
	return domain.Fleet{
		Metadata: domain.ObjectMeta{Name: &name, Uid: &uid},
		Spec:     domain.FleetSpec{Selector: &domain.LabelSelector{MatchLabels: &selector}},
	}
}

func ownedDevice(name string, labels map[string]string, owner *domain.OwnerRef) domain.Device {
	device := makeDeviceWithoutEnrollmentHooks(name, labels, "")
	domain.SetOwner(&device.Metadata, owner)
	return device
}

func (f *fakeOwnership) logic(t *testing.T, kind, name string) FleetSelectorMatchingLogic {
	ctrl := gomock.NewController(t)
	devices, fleets := deviceservice.NewMockService(ctrl), fleetservice.NewMockService(ctrl)

	fleets.EXPECT().GetFleet(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		DoAndReturn(func(_ context.Context, _ uuid.UUID, name string, _ domain.GetFleetParams) (*domain.Fleet, domain.Status) {
			fleet, ok := f.fleets[name]
			if !ok {
				return nil, domain.StatusResourceNotFound(domain.FleetKind, name)
			}
			return &fleet, domain.StatusOK()
		})
	fleets.EXPECT().ListFleets(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		DoAndReturn(func(context.Context, uuid.UUID, domain.ListFleetsParams) (*domain.FleetList, domain.Status) {
			return &domain.FleetList{Items: lo.Values(f.fleets)}, domain.StatusOK()
		})
	devices.EXPECT().GetDevice(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		DoAndReturn(func(_ context.Context, _ uuid.UUID, name string) (*domain.Device, domain.Status) {
			device, ok := f.devices[name]
			if !ok {
				return nil, domain.StatusResourceNotFound(domain.DeviceKind, name)
			}
			return &device, domain.StatusOK()
		})
	devices.EXPECT().ListDevices(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		DoAndReturn(func(_ context.Context, _ uuid.UUID, params domain.ListDevicesParams, _ *selector.AnnotationSelector) (*domain.DeviceList, domain.Status) {
			names := lo.Keys(f.devices)
			slices.Sort(names)
			list := &domain.DeviceList{}
			for _, name := range names {
				if device := f.devices[name]; matchesList(device, params) {
					list.Items = append(list.Items, device)
				}
			}
			return list, domain.StatusOK()
		})
	devices.EXPECT().ListDevicesByServiceCondition(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		Return(&domain.DeviceList{}, domain.StatusOK())
	devices.EXPECT().SetDeviceServiceConditions(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return(domain.StatusOK())
	devices.EXPECT().UpdateServerSideDeviceStatus(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().Return(nil)
	devices.EXPECT().SetDeviceOwner(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes().
		DoAndReturn(func(_ context.Context, _ uuid.UUID, name string, expected, owner *domain.OwnerRef) (*domain.Device, domain.Status) {
			if f.refuse != nil {
				f.refuse()
				f.refuse = nil
				return nil, domain.StatusResourceVersionConflict("the owner does not exist")
			}
			device := f.devices[name]
			current, err := domain.OwnerOf(&device.Metadata)
			require.NoError(t, err)
			require.Equal(t, current, expected)
			domain.SetOwner(&device.Metadata, owner)
			f.devices[name] = device
			f.owners = append(f.owners, name+"="+lo.FromPtr(owner).Name+"/"+lo.FromPtr(owner).UID)
			return &device, domain.StatusOK()
		})
	return newTestFleetSelectorLogic(t, devices, fleets, domain.Event{InvolvedObject: domain.ObjectReference{Kind: kind, Name: name}})
}

// matchesList evaluates the three selectors that the task uses.
func matchesList(device domain.Device, params domain.ListDevicesParams) bool {
	for _, term := range strings.Split(lo.FromPtr(params.FieldSelector), ",") {
		switch key, value, _ := strings.Cut(term, "="); key {
		case "":
		case "metadata.owner":
			if lo.FromPtr(device.Metadata.Owner) != value {
				return false
			}
		case "metadata.ownerUid":
			if lo.FromPtr(device.Metadata.OwnerUid) != value {
				return false
			}
		case "!metadata.ownerUid":
			if device.Metadata.OwnerUid != nil {
				return false
			}
		default:
			panic("unexpected field selector " + term)
		}
	}
	labels := lo.FromPtr(device.Metadata.Labels)
	keys, values, differs := strings.Cut(lo.FromPtr(params.LabelSelector), ") != (")
	if keys == "" {
		return true
	}
	if differs {
		return labels[strings.TrimPrefix(keys, "(")] != strings.TrimSuffix(values, ")")
	}
	key, value, _ := strings.Cut(keys, "=")
	return labels[key] == value
}

func TestFleetSelectorUpdated_DevicesOfDeletedFleet(t *testing.T) {
	site := map[string]string{"site": "a"}
	deleted := &domain.OwnerRef{Kind: domain.FleetKind, Name: "f"}

	tests := []struct {
		name   string
		fleets map[string]domain.Fleet
		device domain.Device
		want   []string
	}{
		{
			name:   "When no fleet matches it should remove the owner",
			device: ownedDevice("dev", site, deleted),
			want:   []string{"dev=/"},
		},
		{
			name:   "When one other fleet matches it should assign the device to it",
			fleets: map[string]domain.Fleet{"other": fleetWithUID("other", "2", site)},
			device: ownedDevice("dev", site, deleted),
			want:   []string{"dev=other/2"},
		},
		{
			name: "When several other fleets match it should keep the name of the deleted fleet",
			fleets: map[string]domain.Fleet{
				"other": fleetWithUID("other", "2", site), "third": fleetWithUID("third", "3", site),
			},
			device: ownedDevice("dev", site, deleted),
		},
		{
			name:   "When the fleet was created again and matches it should write the new UID",
			fleets: map[string]domain.Fleet{"f": fleetWithUID("f", "2", site)},
			device: ownedDevice("dev", site, deleted),
			want:   []string{"dev=f/2"},
		},
		{
			name: "When the fleet was created again and matches like another fleet it should write the new UID",
			fleets: map[string]domain.Fleet{
				"f": fleetWithUID("f", "2", site), "other": fleetWithUID("other", "3", site),
			},
			device: ownedDevice("dev", site, deleted),
			want:   []string{"dev=f/2"},
		},
		{
			name:   "When the fleet was created again with another selector it should remove the owner",
			fleets: map[string]domain.Fleet{"f": fleetWithUID("f", "2", map[string]string{"site": "b"})},
			device: ownedDevice("dev", site, deleted),
			want:   []string{"dev=/"},
		},
		{
			name:   "When the fleet was created again without a selector it should remove the owner",
			fleets: map[string]domain.Fleet{"f": fleetWithUID("f", "2", nil)},
			device: ownedDevice("dev", site, deleted),
			want:   []string{"dev=/"},
		},
		{
			name:   "When the device has no labels it should remove the owner",
			fleets: map[string]domain.Fleet{"f": fleetWithUID("f", "2", site)},
			device: ownedDevice("dev", nil, deleted),
			want:   []string{"dev=/"},
		},
		{
			name:   "When the device waits for its enrollment hooks it should keep the name of the deleted fleet",
			fleets: map[string]domain.Fleet{"f": fleetWithUID("f", "2", site)},
			device: makeDeviceWithEnrollmentHooks("dev", site, "f", domain.ConditionStatusFalse, v1beta1.EnrollmentHooksReasonPending),
		},
		{
			name:   "When the device already has the new UID it should not write it again",
			fleets: map[string]domain.Fleet{"f": fleetWithUID("f", "2", site)},
			device: ownedDevice("dev", site, &domain.OwnerRef{Kind: domain.FleetKind, Name: "f", UID: "2"}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ownership := &fakeOwnership{fleets: tt.fleets, devices: map[string]domain.Device{"dev": tt.device}}
			require.NoError(t, ownership.logic(t, domain.FleetKind, "f").FleetSelectorUpdated(context.Background()))
			require.Equal(t, tt.want, ownership.owners)
		})
	}
}

func TestFleetSelector_OwnerChangesDuringTask(t *testing.T) {
	site := map[string]string{"site": "a"}

	tests := []struct {
		name   string
		change func(f *fakeOwnership)
		want   []string
	}{
		{
			name:   "When the fleet is deleted while the device is assigned it should leave the device without owner",
			change: func(f *fakeOwnership) { delete(f.fleets, "f") },
		},
		{
			name:   "When the fleet is created again while the device is assigned it should write the new UID",
			change: func(f *fakeOwnership) { f.fleets["f"] = fleetWithUID("f", "2", site) },
			want:   []string{"dev=f/2"},
		},
		{
			name:   "When the device is deleted while it is assigned it should finish without error",
			change: func(f *fakeOwnership) { delete(f.devices, "dev") },
		},
	}
	for _, tt := range tests {
		for kind, run := range map[string]func(FleetSelectorMatchingLogic) error{
			domain.FleetKind:  func(l FleetSelectorMatchingLogic) error { return l.FleetSelectorUpdated(context.Background()) },
			domain.DeviceKind: func(l FleetSelectorMatchingLogic) error { return l.DeviceLabelsUpdated(context.Background()) },
		} {
			t.Run(tt.name+" ("+kind+")", func(t *testing.T) {
				ownership := &fakeOwnership{
					fleets:  map[string]domain.Fleet{"f": fleetWithUID("f", "1", site)},
					devices: map[string]domain.Device{"dev": ownedDevice("dev", site, nil)},
				}
				ownership.refuse = func() { tt.change(ownership) }
				name := map[string]string{domain.FleetKind: "f", domain.DeviceKind: "dev"}[kind]
				require.NoError(t, run(ownership.logic(t, kind, name)))
				require.Equal(t, tt.want, ownership.owners)
			})
		}
	}
}
