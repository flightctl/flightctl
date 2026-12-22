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

func TestTimeZoneDefaultIsScopedToSchedules(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)

	timeZoneSchema := spec.Components.Schemas["TimeZone"].Value
	require.Nil(t, timeZoneSchema.Default)

	updateScheduleSchema := spec.Components.Schemas["UpdateSchedule"].Value
	scheduleTimeZone := updateScheduleSchema.AllOf[0].Value.Properties["timeZone"].Value
	require.Equal(t, "Local", scheduleTimeZone.Default)

	oneTimeWindowSchema := spec.Components.Schemas["OneTimeWindow"].Value
	require.Nil(t, oneTimeWindowSchema.Properties["timeZone"].Value.Default)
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

func TestRepositoryEventDetailsSchema(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	schema := spec.Components.Schemas["EventDetails"].Value

	for _, tc := range []struct {
		name  string
		json  string
		valid bool
	}{
		{"When an update is generic it should keep its JSON contract", `{"detailType":"ResourceUpdated","updatedFields":["labels"],"previousOwner":null,"newOwner":null}`, true},
		{"When a generic update has no updatedFields it should be rejected", `{"detailType":"ResourceUpdated"}`, false},
		{"When a Repository moves it should include scopes and update fields", `{"detailType":"RepositoryChange","updatedFields":["spec"],"previousOCIScope":"quay.io:5000/team","newOCIScope":"quay.io:5001/other/app"}`, true},
		{"When a Repository is created it should accept an incoming scope alone", `{"detailType":"RepositoryChange","newOCIScope":"quay.io/team"}`, true},
		{"When a Repository is deleted it should accept a former scope alone", `{"detailType":"RepositoryChange","previousOCIScope":"quay.io/team"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.json), &body))
			err := schema.VisitJSON(body)
			if !tc.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			var details EventDetails
			require.NoError(t, json.Unmarshal([]byte(tc.json), &details))
			_, err = details.ValueByDiscriminator()
			require.NoError(t, err)
		})
	}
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
			json: `{"downloadSchedule":{"timeZone":"Europe/Jerusalem","oneTimeWindows":[{"date":"2026-11-15","startTime":"22:00","startGraceDuration":"90m","timeZone":"America/New_York"}]}}`,
		},
		{
			name: "When recurring and one-time schedules are combined it should preserve the JSON contract",
			json: `{"updateSchedule":{"at":"0 4 * * 1","startGraceDuration":"1h","timeZone":"UTC","oneTimeWindows":[{"date":"2026-11-16","startTime":"04:00","startGraceDuration":"2h","timeZone":"Europe/Paris"}]}}`,
		},
		{
			name: "When download and update schedules are independent it should preserve the JSON contract",
			json: `{"downloadSchedule":{"timeZone":"Europe/Jerusalem","oneTimeWindows":[{"date":"2026-11-15","startTime":"22:00","startGraceDuration":"90m","timeZone":"America/Los_Angeles"},{"date":"2026-11-16","startTime":"22:00","startGraceDuration":"90m"}]},"updateSchedule":{"timeZone":"UTC","oneTimeWindows":[{"date":"2026-11-16","startTime":"04:00","startGraceDuration":"2h","timeZone":"Asia/Tokyo"}]}}`,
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
		{
			name: "one-time window with time zone",
			value: map[string]any{
				"oneTimeWindows": []any{map[string]any{
					"date":               "2026-11-15",
					"startTime":          "22:00",
					"startGraceDuration": "90m",
					"timeZone":           "America/New_York",
				}},
			},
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

func TestDeviceStatusAgentStatusVersionSchema(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	deviceStatus, ok := spec.Components.Schemas["DeviceStatus"]
	require.True(t, ok, "missing DeviceStatus schema")
	version, ok := deviceStatus.Value.Properties["agentStatusVersion"]
	require.True(t, ok, "DeviceStatus must define agentStatusVersion")
	require.Equal(t, "int64", version.Value.Format)
	require.NotNil(t, version.Value.Min)
	require.Equal(t, float64(1), *version.Value.Min)
	require.NotNil(t, version.Value.Max)
	require.Equal(t, float64(MaxAgentStatusVersion), *version.Value.Max)
	require.NotContains(t, deviceStatus.Value.Required, "agentStatusVersion")

	tests := []struct {
		name  string
		value any
		valid bool
	}{
		{name: "When the version is one it should accept it", value: 1, valid: true},
		{name: "When the version is the maximum it should accept it", value: MaxAgentStatusVersion, valid: true},
		{name: "When the version is zero it should reject it", value: 0},
		{name: "When the version is negative it should reject it", value: -1},
		{name: "When the version exceeds the maximum it should reject it", value: MaxAgentStatusVersion + 1},
		{name: "When the version is a string it should reject it", value: "1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := version.Value.VisitJSON(tt.value)
			if tt.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestDeviceEnrollmentHooksOutcomeSchema(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	hooks, ok := spec.Components.Schemas["DeviceEnrollmentHooksStatus"]
	require.True(t, ok, "missing DeviceEnrollmentHooksStatus schema")
	outcomeRef, ok := hooks.Value.Properties["outcome"]
	require.True(t, ok, "DeviceEnrollmentHooksStatus must define outcome")
	require.Contains(t, outcomeRef.Ref, "EnrollmentHookOutcome")

	require.NotContains(t, hooks.Value.Required, "outcome", "outcome must stay optional for snapshot-only statuses")

	outcome, ok := spec.Components.Schemas["EnrollmentHookOutcome"]
	require.True(t, ok, "missing EnrollmentHookOutcome schema")
	require.ElementsMatch(t, []string{"status", "observedAt"}, outcome.Value.Required)
	require.ElementsMatch(t, []any{"Succeeded", "Continued", "Failed"}, outcome.Value.Properties["status"].Value.Enum)
	require.Equal(t, "date-time", outcome.Value.Properties["observedAt"].Value.Format)

	require.Equal(t, EnrollmentHookOutcomeStatus("Succeeded"), EnrollmentHookOutcomeStatusSucceeded)
	require.Equal(t, EnrollmentHookOutcomeStatus("Continued"), EnrollmentHookOutcomeStatusContinued)
	require.Equal(t, EnrollmentHookOutcomeStatus("Failed"), EnrollmentHookOutcomeStatusFailed)

	tests := []struct {
		name    string
		payload map[string]any
		valid   bool
	}{
		{
			name:    "When the status is Succeeded it should accept the outcome",
			payload: map[string]any{"status": "Succeeded", "observedAt": "2026-12-17T12:00:00Z"},
			valid:   true,
		},
		{
			name:    "When the status is Continued it should accept the outcome",
			payload: map[string]any{"status": "Continued", "observedAt": "2026-12-17T12:00:00Z"},
			valid:   true,
		},
		{
			name:    "When the status is Failed with a message it should accept the outcome",
			payload: map[string]any{"status": "Failed", "message": "hook returned 500", "observedAt": "2026-12-17T12:00:00Z"},
			valid:   true,
		},
		{
			name:    "When the status is unknown it should reject the outcome",
			payload: map[string]any{"status": "Pending", "observedAt": "2026-12-17T12:00:00Z"},
		},
		{
			name:    "When the status is missing it should reject the outcome",
			payload: map[string]any{"observedAt": "2026-12-17T12:00:00Z"},
		},
		{
			name:    "When the observed time is missing it should reject the outcome",
			payload: map[string]any{"status": "Succeeded"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := outcome.Value.VisitJSON(tt.payload)
			if tt.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestDeviceStatusConflictDescriptions(t *testing.T) {
	spec, err := GetSpec()
	require.NoError(t, err)
	route := spec.Paths.Find("/devices/{name}/status")
	require.NotNil(t, route, "missing device status path")
	putConflict := route.Put.Responses.Status(409)
	require.NotNil(t, putConflict, "PUT must define a 409 response")
	require.NotNil(t, putConflict.Value.Description, "PUT must describe the 409 response")
	require.Contains(t, *putConflict.Value.Description, "StaleStatusVersion")
	require.Contains(t, *putConflict.Value.Description, "EnrollmentHookTransitionConflict")
	patchConflict := route.Patch.Responses.Status(409)
	require.NotNil(t, patchConflict, "PATCH must define a 409 response")
	require.NotNil(t, patchConflict.Value.Description, "PATCH must describe the 409 response")
	require.Contains(t, *patchConflict.Value.Description, "StaleStatusVersion")
	require.Contains(t, *patchConflict.Value.Description, "EnrollmentHookTransitionConflict")
}
