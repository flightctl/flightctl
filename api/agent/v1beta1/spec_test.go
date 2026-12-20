package v1beta1

import (
	"fmt"
	"strings"
	"testing"

	core "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/require"
)

func TestAgentRenderedConfigResources(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	device := spec.Paths.Find("/devices/{name}/rendered").Get.Responses.Status(200).Value.Content["application/json"].Schema.Value
	require.NotNil(t, device.Properties["spec"].Value.Properties["configResources"])
}

func TestAgentStatusDeltaOutcomes(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	statusSchema := spec.Paths.Find("/devices/{name}/status").Put.RequestBody.Value.
		Content["application/json"].Schema.Value.Properties["status"].Value

	statusTypes := []struct {
		name    string
		schema  *openapi3.Schema
		payload map[string]any
	}{
		{
			name:   "application",
			schema: statusSchema.Properties["applications"].Value.Items.Value,
			payload: map[string]any{
				"name": "app", "ready": "1/1", "restarts": 0,
				"status": "Running", "embedded": false, "appType": "container",
			},
		},
		{
			name:    "OS",
			schema:  statusSchema.Properties["os"].Value,
			payload: map[string]any{"image": "quay.io/example/os:latest", "imageDigest": "sha256:abc"},
		},
	}
	outcomes := []struct {
		outcome core.DeviceDeltaApplyOutcomeType
		valid   bool
	}{
		{core.DeviceDeltaApplyOutcomeNotUsed, true},
		{core.DeviceDeltaApplyOutcomeNotRequired, true},
		{core.DeviceDeltaApplyOutcomeApplied, true},
		{core.DeviceDeltaApplyOutcomeFallback, true},
		{core.DeviceDeltaApplyOutcomePartial, true},
		{"Unknown", false},
	}
	for _, statusType := range statusTypes {
		for _, outcome := range outcomes {
			expectation := "accept it"
			if !outcome.valid {
				expectation = "reject it"
			}
			t.Run(fmt.Sprintf("When %s reports %s it should %s", statusType.name, outcome.outcome, expectation), func(t *testing.T) {
				statusType.payload["lastDelta"] = map[string]any{"outcome": string(outcome.outcome)}
				err := statusType.schema.VisitJSON(statusType.payload)
				if outcome.valid {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	}
}

func TestPrivateFirmwarePolicyContract(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	route := spec.Paths.Find("/devices/{name}/firmwarepolicy")
	require.NotNil(t, route)
	require.NotNil(t, route.Get)
	require.NotNil(t, route.Put)
	policy := spec.Components.Schemas["FirmwarePolicy"].Value
	require.Error(t, policy.VisitJSON(map[string]any{"revision": float64(1), "digest": "bad", "document": "e30="}))
	require.Error(t, policy.VisitJSON(map[string]any{"revision": float64(0), "digest": "sha256:" + strings.Repeat("a", 64), "document": "e30="}))
	receipt := spec.Components.Schemas["FirmwarePolicyReceipt"].Value
	require.Error(t, receipt.VisitJSON(map[string]any{"revision": float64(1), "digest": "sha256:" + strings.Repeat("a", 64), "approved": true}))
}

func TestAgentDeviceStatusConflictDescriptions(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	route := spec.Paths.Find("/devices/{name}/status")
	require.NotNil(t, route, "missing device status path")
	operations := []struct {
		name string
		op   *openapi3.Operation
	}{
		{name: "PUT", op: route.Put},
		{name: "PATCH", op: route.Patch},
	}
	for _, operation := range operations {
		t.Run(fmt.Sprintf("When the %s conflicts it should name both status conflict reasons", operation.name), func(t *testing.T) {
			require.NotNil(t, operation.op)
			conflict := operation.op.Responses.Status(409)
			require.NotNil(t, conflict, "%s must define a 409 response", operation.name)
			require.NotNil(t, conflict.Value.Description, "%s must describe the 409 response", operation.name)
			require.Contains(t, *conflict.Value.Description, "StaleStatusVersion")
			require.Contains(t, *conflict.Value.Description, "EnrollmentHookTransitionConflict")
		})
	}
}

func TestAgentDeviceStatusReadContract(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	route := spec.Paths.Find("/devices/{name}/status")
	require.NotNil(t, route, "missing device status path")
	require.NotNil(t, route.Get, "missing device status read operation")
	require.Equal(t, "getDeviceStatus", route.Get.OperationID)
	for _, code := range []int{200, 400, 401, 403, 404, 500} {
		require.NotNil(t, route.Get.Responses.Status(code), "the status read must define a %d response", code)
	}
}
