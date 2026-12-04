package v1beta1

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetSpec(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	require.NotNil(t, spec.Paths)
	require.NotZero(t, spec.Paths.Len())
	require.NotNil(t, spec.Components)
	require.NotEmpty(t, spec.Components.Schemas)
}

func TestGetSpecIsCached(t *testing.T) {
	first, err := GetSpec()
	require.NoError(t, err)
	second, err := GetSpec()
	require.NoError(t, err)
	require.Same(t, first, second)
}

func TestRepositoryDevicePullAccessSchema(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	ociSchema := spec.Components.Schemas["OciRepoSpec"].Value
	require.Equal(t, false, ociSchema.Properties["devicePullAccess"].Value.Default)
	require.NotContains(t, ociSchema.Required, "devicePullAccess")
	for _, mode := range []string{"Read", "ReadWrite", ""} {
		for _, tc := range []struct {
			name    string
			value   any
			present bool
			valid   bool
		}{
			{name: "true", value: true, present: true, valid: true},
			{name: "false", value: false, present: true, valid: true},
			{name: "omitted", valid: true},
			{name: "string", value: "true", present: true},
			{name: "number", value: 1, present: true},
			{name: "object", value: map[string]any{}, present: true},
			{name: "null", present: true},
		} {
			t.Run(fmt.Sprintf("When accessMode is %s and delivery is %s it should enforce boolean validation", mode, tc.name), func(t *testing.T) {
				body := map[string]any{"type": "oci", "registry": "quay.io"}
				if mode != "" {
					body["accessMode"] = mode
				}
				if tc.present {
					body["devicePullAccess"] = tc.value
				}
				err := spec.Components.Schemas["OciRepoSpec"].Value.VisitJSON(body)
				if tc.valid {
					require.NoError(t, err)
				} else {
					require.Error(t, err)
				}
			})
		}
	}
	for _, kind := range []string{"GitRepoSpec", "HttpRepoSpec"} {
		t.Run("When delivery is set on "+kind+" it should reject the OCI-only field", func(t *testing.T) {
			body := map[string]any{"type": "http", "url": "https://example.com", "devicePullAccess": true}
			if kind == "GitRepoSpec" {
				body["type"] = "git"
			}
			require.Error(t, spec.Components.Schemas[kind].Value.VisitJSON(body))
			delete(body, "devicePullAccess")
			require.NoError(t, spec.Components.Schemas[kind].Value.VisitJSON(body))
		})
	}
}

// The device logs route is served from the authenticated API group, behind
// middleware that reads a bearer token out of the Authorization header and
// then checks the route's own permission. The document does not restate that
// as an operation-level security requirement, and must not: the server builds
// its request validator without an AuthenticationFunc, so a requirement the
// validator is asked to check fails closed with 401 for every caller, however
// well credentialed. Every other operation in this document is described the
// same way, and the scheme stays in components.securitySchemes for the sake of
// readers and generated clients. The absence of a requirement does not leave
// the route public: it carries an x-rbac permission, which is what the
// authorization middleware resolves and enforces.
func TestDeviceLogsOperationLeavesAuthenticationToMiddleware(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)

	pathItem := spec.Paths.Find("/devices/{name}/logs")
	require.NotNil(t, pathItem, "the device logs path is missing from the document")
	require.NotNil(t, pathItem.Get, "the device logs path declares no GET operation")

	require.Nil(t, pathItem.Get.Security,
		"an operation-level security requirement makes the request validator reject every call to this route with 401")

	rbac, ok := pathItem.Get.Extensions["x-rbac"].(map[string]any)
	require.True(t, ok, "the device logs operation declares no x-rbac permission, which would leave it ungated")
	require.Equal(t, "devices/logs", rbac["resource"],
		"the route keeps its own permission, separate from devices/console")
	require.Equal(t, "get", rbac["action"])

	bearer := spec.Components.SecuritySchemes["bearerAuth"]
	require.NotNil(t, bearer, "the bearer scheme stays in the document even though no operation restates it")
	require.Equal(t, "http", bearer.Value.Type)
	require.Equal(t, "bearer", bearer.Value.Scheme)
}

func TestSpecYAMLMatchesEmbeddedDocument(t *testing.T) {
	require.NotEmpty(t, SpecYAML())
	require.Equal(t, specYAML, SpecYAML())
}

func TestUpdateScheduleJSONRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		json string
	}{
		{
			name: "When a legacy recurring schedule is round-tripped it should preserve the JSON contract",
			json: `{"updateSchedule":{"at":"0 4 * * 1","startGraceDuration":"1h","timeZone":"UTC"}}`,
		},
		{
			name: "When a one-time schedule is round-tripped it should preserve the JSON contract",
			json: `{"downloadSchedule":{"timeZone":"Europe/Jerusalem","oneTimeWindows":[{"date":"2026-11-15","startTime":"22:00","startGraceDuration":"90m"}]}}`,
		},
		{
			name: "When recurring and one-time schedules are combined it should preserve the JSON contract",
			json: `{"updateSchedule":{"at":"0 4 * * 1","startGraceDuration":"1h","timeZone":"UTC","oneTimeWindows":[{"date":"2026-11-16","startTime":"04:00","startGraceDuration":"2h"}]}}`,
		},
		{
			name: "When download and update schedules are independent it should preserve the JSON contract",
			json: `{"downloadSchedule":{"timeZone":"Europe/Jerusalem","oneTimeWindows":[{"date":"2026-11-15","startTime":"22:00","startGraceDuration":"90m"}]},"updateSchedule":{"timeZone":"UTC","oneTimeWindows":[{"date":"2026-11-16","startTime":"04:00","startGraceDuration":"2h"}]}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var policy DeviceUpdatePolicySpec
			require.NoError(t, json.Unmarshal([]byte(tt.json), &policy))

			encoded, err := json.Marshal(policy)
			require.NoError(t, err)
			require.JSONEq(t, tt.json, string(encoded))
		})
	}
}

func TestUpdateScheduleSchemaRequiresCompleteRecurringFields(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	schema := spec.Components.Schemas["UpdateSchedule"].Value

	tests := []struct {
		name    string
		value   map[string]any
		wantErr bool
	}{
		{
			name: "When recurring fields are complete it should satisfy the schema",
			value: map[string]any{
				"at":                 "0 4 * * 1",
				"startGraceDuration": "1h",
			},
		},
		{
			name: "When only one-time windows are provided it should satisfy the schema",
			value: map[string]any{
				"oneTimeWindows": []any{map[string]any{
					"date":               "2026-11-15",
					"startTime":          "22:00",
					"startGraceDuration": "90m",
				}},
			},
		},
		{
			name: "When recurring and one-time fields are provided it should satisfy the schema",
			value: map[string]any{
				"at":                 "0 4 * * 1",
				"startGraceDuration": "1h",
				"oneTimeWindows": []any{map[string]any{
					"date":               "2026-11-15",
					"startTime":          "22:00",
					"startGraceDuration": "90m",
				}},
			},
		},
		{
			name: "When at is provided without a grace duration it should fail schema validation",
			value: map[string]any{
				"at": "0 4 * * 1",
			},
			wantErr: true,
		},
		{
			name: "When a grace duration is provided without at it should fail schema validation",
			value: map[string]any{
				"startGraceDuration": "1h",
			},
			wantErr: true,
		},
		{
			name: "When one-time windows are empty it should fail schema validation",
			value: map[string]any{
				"oneTimeWindows": []any{},
			},
			wantErr: true,
		},
		{
			name: "When a one-time window omits its date it should fail schema validation",
			value: map[string]any{
				"oneTimeWindows": []any{map[string]any{
					"startTime":          "22:00",
					"startGraceDuration": "90m",
				}},
			},
			wantErr: true,
		},
		{
			name: "When a one-time window omits its time it should fail schema validation",
			value: map[string]any{
				"oneTimeWindows": []any{map[string]any{
					"date":               "2026-11-15",
					"startGraceDuration": "90m",
				}},
			},
			wantErr: true,
		},
		{
			name: "When a one-time window uses the removed at field it should fail schema validation",
			value: map[string]any{
				"oneTimeWindows": []any{map[string]any{
					"date":               "2026-11-15",
					"at":                 "22:00",
					"startGraceDuration": "90m",
				}},
			},
			wantErr: true,
		},
		{
			name: "When a one-time window omits its grace duration it should fail schema validation",
			value: map[string]any{
				"oneTimeWindows": []any{map[string]any{
					"date":      "2026-11-15",
					"startTime": "22:00",
				}},
			},
			wantErr: true,
		},
		{
			name: "When a one-time window has an invalid date it should fail schema validation",
			value: map[string]any{
				"oneTimeWindows": []any{map[string]any{
					"date":               "2026-1-15",
					"startTime":          "22:00",
					"startGraceDuration": "90m",
				}},
			},
			wantErr: true,
		},
		{
			name: "When a one-time window has an invalid time it should fail schema validation",
			value: map[string]any{
				"oneTimeWindows": []any{map[string]any{
					"date":               "2026-11-15",
					"startTime":          "24:00",
					"startGraceDuration": "90m",
				}},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := schema.VisitJSON(tt.value)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
