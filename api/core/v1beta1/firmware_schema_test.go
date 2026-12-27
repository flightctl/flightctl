package v1beta1

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublishedCoreAPIDoesNotExposeFirmware(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)

	raw, err := json.Marshal(spec)
	require.NoError(t, err)
	require.NotContains(t, strings.ToLower(string(raw)), "firmware")
}

func TestFirmwareWritesAreRejected(t *testing.T) {
	const message = "spec.firmware is not supported in v1beta1"

	t.Run("When a device contains firmware it should reject it", func(t *testing.T) {
		name := "device"
		device := Device{
			Metadata: ObjectMeta{Name: &name},
			Spec:     &DeviceSpec{Firmware: &FirmwareSpec{}},
		}
		require.ErrorContains(t, errors.Join(device.Validate()...), message)
	})

	t.Run("When a fleet template contains firmware it should reject it", func(t *testing.T) {
		name := "fleet"
		fleet := Fleet{Metadata: ObjectMeta{Name: &name}}
		fleet.Spec.Template.Spec.Firmware = &FirmwareSpec{}
		require.ErrorContains(t, errors.Join(fleet.Validate()...), message)
	})
}
