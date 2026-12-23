package v1beta1

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPublicGoSurfaceRejectsFirmwareSymbols(t *testing.T) {
	tests := []struct {
		name    string
		imports string
		decl    string
		symbol  string
	}{
		{name: "firmware spec", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ core.FirmwareSpec`, symbol: "FirmwareSpec"},
		{name: "firmware status", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ core.FirmwareStatus`, symbol: "FirmwareStatus"},
		{name: "device spec firmware", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ = core.DeviceSpec{Firmware: nil}`, symbol: "Firmware"},
		{name: "device status firmware", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ = core.DeviceStatus{Firmware: nil}`, symbol: "Firmware"},
		{name: "status details firmware", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ = core.StatusDetails{Firmware: nil}`, symbol: "Firmware"},
		{name: "HTTP consumer", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ core.HttpConfigResourceConsumer`, symbol: "HttpConfigResourceConsumer"},
		{name: "HTTP firmware consumer type", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ = core.HttpConfigResourceConsumerTypeFirmware`, symbol: "HttpConfigResourceConsumerTypeFirmware"},
		{name: "firmware phase", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ = core.FirmwareAttemptPhaseStaging`, symbol: "FirmwareAttemptPhaseStaging"},
		{name: "updated status field", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ = core.StatusFirmware`, symbol: "StatusFirmware"},
		{name: "missing attempt reason", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ = core.StatusReasonFirmwareAttemptMissing`, symbol: "StatusReasonFirmwareAttemptMissing"},
		{name: "fleet rendering reason", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ = core.FleetValidReasonFirmwareRenderingUnsupported`, symbol: "FleetValidReasonFirmwareRenderingUnsupported"},
		{name: "device rendering reason", imports: `core "github.com/flightctl/flightctl/api/core/v1beta1"`, decl: `var _ = core.DeviceSpecValidReasonFirmwareUnsupported`, symbol: "DeviceSpecValidReasonFirmwareUnsupported"},
		{name: "policy", imports: `agent "github.com/flightctl/flightctl/api/agent/v1beta1"`, decl: `var _ agent.FirmwarePolicy`, symbol: "FirmwarePolicy"},
		{name: "policy receipt", imports: `agent "github.com/flightctl/flightctl/api/agent/v1beta1"`, decl: `var _ agent.FirmwarePolicyReceipt`, symbol: "FirmwarePolicyReceipt"},
		{name: "policy params", imports: `agent "github.com/flightctl/flightctl/api/agent/v1beta1"`, decl: `var _ agent.GetFirmwarePolicyParams`, symbol: "GetFirmwarePolicyParams"},
		{name: "policy acknowledgement body", imports: `agent "github.com/flightctl/flightctl/api/agent/v1beta1"`, decl: `var _ agent.AcknowledgeFirmwarePolicyJSONRequestBody`, symbol: "AcknowledgeFirmwarePolicyJSONRequestBody"},
		{name: "policy check header", imports: `agent "github.com/flightctl/flightctl/api/agent/v1beta1"`, decl: `var _ = agent.CheckFirmwarePolicyHeader`, symbol: "CheckFirmwarePolicyHeader"},
		{name: "policy required header", imports: `agent "github.com/flightctl/flightctl/api/agent/v1beta1"`, decl: `var _ = agent.FirmwarePolicyRequiredHeader`, symbol: "FirmwarePolicyRequiredHeader"},
		{name: "get policy client", imports: `agentclient "github.com/flightctl/flightctl/internal/api/client/agent"`, decl: `var _ = (*agentclient.ClientWithResponses).GetFirmwarePolicy`, symbol: "GetFirmwarePolicy"},
		{name: "acknowledge policy client", imports: `agentclient "github.com/flightctl/flightctl/internal/api/client/agent"`, decl: `var _ = (*agentclient.ClientWithResponses).AcknowledgeFirmwarePolicy`, symbol: "AcknowledgeFirmwarePolicy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output, err := compilePublicSurface(t, "package surface\n\nimport "+tt.imports+"\n\n"+tt.decl+"\n")
			require.Error(t, err, string(output))
			require.Contains(t, string(output), tt.symbol)
		})
	}
}

func TestPublicGoSurfaceSupportsNonFirmwareClients(t *testing.T) {
	output, err := compilePublicSurface(t, `package surface

import (
	agent "github.com/flightctl/flightctl/api/agent/v1beta1"
	core "github.com/flightctl/flightctl/api/core/v1beta1"
	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
)

var _ = core.DeviceSpec{Os: &core.DeviceOsSpec{Image: "quay.io/example/device:latest"}}
var _ = core.DeviceStatus{}
var _ = core.FleetSpec{}
var _ = core.StatusDetails{}
var _ = agent.GetRenderedDeviceParams{}
var _ = agent.CreateEnrollmentRequestJSONRequestBody{}
var _ agentclient.ClientWithResponses
`)
	require.NoError(t, err, string(output))
}

func compilePublicSurface(t *testing.T, source string) ([]byte, error) {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	require.True(t, ok)
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(filename), "..", "..", ".."))
	dir, err := os.MkdirTemp(repoRoot, "public-surface-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	require.NoError(t, os.WriteFile(filepath.Join(dir, "surface_test.go"), []byte(source), 0o600))
	cmd := exec.Command("go", "test", "./...")
	cmd.Dir = dir
	return cmd.CombinedOutput()
}
