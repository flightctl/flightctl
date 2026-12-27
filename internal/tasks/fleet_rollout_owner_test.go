package tasks

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	dependencyrefservice "github.com/flightctl/flightctl/internal/service/dependencyref"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestRolloutUsesFleetUID(t *testing.T) {
	const (
		fleetName  = "test-fleet"
		deviceName = "test-device"
	)
	orgID := uuid.New()
	fleet := createTestFleetForRollout(fleetName, nil)
	fleet.Metadata.Uid = lo.ToPtr(uuid.NewString())
	owner := fleetRef(fleet)
	deviceOf := func(ownerUID string) *domain.Device {
		device := createTestDevice(deviceName, "")
		domain.SetOwner(&device.Metadata, &domain.OwnerRef{Kind: domain.FleetKind, Name: fleetName, UID: ownerUID})
		return device
	}
	setup := func(t *testing.T, kind domain.ResourceKind, name string) (*deviceservice.MockService, FleetRolloutsLogic) {
		ctrl := gomock.NewController(t)
		devices, fleets, templateVersions := deviceservice.NewMockService(ctrl), fleetservice.NewMockService(ctrl), templateversionservice.NewMockService(ctrl)
		fleets.EXPECT().GetFleet(gomock.Any(), orgID, fleetName, gomock.Any()).Return(fleet, domain.StatusOK())
		templateVersions.EXPECT().GetLatestTemplateVersion(gomock.Any(), orgID, fleetName).Return(createTestTemplateVersion("tv-1"), domain.StatusOK())
		return devices, NewFleetRolloutsLogic(logrus.New(), fleets, templateVersions, devices, dependencyrefservice.NewMockService(ctrl), orgID,
			createTestEvent(kind, domain.EventReasonResourceUpdated, name))
	}

	t.Run("When a fleet is rolled out it should list and update its devices by its UID", func(t *testing.T) {
		devices, logic := setup(t, domain.FleetKind, fleetName)
		device := deviceOf(owner.UID)
		devices.EXPECT().ListDevices(gomock.Any(), orgID, gomock.Cond(func(params any) bool {
			return lo.FromPtr(params.(domain.ListDevicesParams).FieldSelector) == "metadata.ownerUid="+owner.UID
		}), gomock.Any()).Return(&domain.DeviceList{Items: []domain.Device{*device}}, domain.StatusOK())
		devices.EXPECT().ReplaceDeviceSpec(gomock.Any(), orgID, deviceName, &owner, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(device, domain.StatusOK())

		require.NoError(t, logic.RolloutFleet(context.Background()))
	})

	for name, ownerUID := range map[string]string{
		"When the fleet of the device was deleted it should not roll out the new fleet with its name":   "",
		"When the device belongs to another fleet with the same name it should not roll out this fleet": uuid.NewString(),
	} {
		t.Run(name, func(t *testing.T) {
			devices, logic := setup(t, domain.DeviceKind, deviceName)
			devices.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).Return(deviceOf(ownerUID), domain.StatusOK())

			require.NoError(t, logic.RolloutDevice(context.Background()))
		})
	}

	t.Run("When a device moves to a new fleet with the same name during the rollout it should stop", func(t *testing.T) {
		devices, logic := setup(t, domain.DeviceKind, deviceName)
		gomock.InOrder(
			devices.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).Return(deviceOf(owner.UID), domain.StatusOK()),
			devices.EXPECT().ReplaceDeviceSpec(gomock.Any(), orgID, deviceName, &owner, gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nil, domain.StatusResourceVersionConflict("the owner changed")),
			devices.EXPECT().GetDevice(gomock.Any(), orgID, deviceName).Return(deviceOf(uuid.NewString()), domain.StatusOK()),
		)

		require.ErrorContains(t, logic.RolloutDevice(context.Background()), "device owner changed")
	})
}
