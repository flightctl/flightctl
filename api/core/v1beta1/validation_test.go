package v1beta1

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"text/template"

	"github.com/flightctl/flightctl/internal/api/common"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/identity"
	"github.com/robfig/cron/v3"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateUpdateScheduleCron(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name     string
		schedule string
		wantErr  bool
	}{
		{
			name:     "valid every minute",
			schedule: "* * * * *",
		},
		{
			name:     "valid hourly",
			schedule: "0 * * * *",
		},
		{
			name:     "valid daily",
			schedule: "0 0 * * *",
		},
		{
			name:     "valid weekly",
			schedule: "0 0 * * 0",
		},
		{
			name:     "valid monthly",
			schedule: "0 0 1 * *",
		},
		{
			name:     "valid yearly",
			schedule: "0 0 1 1 *",
		},
		{
			name:     "valid step",
			schedule: "*/15 * * * *",
		},
		{
			name:     "valid range",
			schedule: "0-30 * * * *",
		},
		{
			name:     "valid list",
			schedule: "0,15,30,45 * * * *",
			wantErr:  false,
		},
		{
			name:     "valid multiple ranges",
			schedule: "0-15,30-45 * * * *",
		},

		// invalid
		{
			name:     "invalid too few fields",
			schedule: "* * * *",
			wantErr:  true,
		},
		{
			name:     "invalid too many fields",
			schedule: "* * * * * *",
			wantErr:  true,
		},
		{
			name:     "invalid minute out of range",
			schedule: "60 * * * *",
			wantErr:  true,
		},
		{
			name:     "invalid hour out of range",
			schedule: "* 24 * * *",
			wantErr:  true,
		},
		{
			name:     "invalid day of month out of range",
			schedule: "* * 32 * *",
			wantErr:  true,
		},
		{
			name:     "invalid month out of range",
			schedule: "* * * 13 *",
			wantErr:  true,
		},
		{
			name:     "invalid day of week out of range",
			schedule: "* * * * 7",
			wantErr:  true,
		},
		{
			name:     "invalid step syntax",
			schedule: "*/f * * * *",
			wantErr:  true,
		},
		{
			name:     "invalid range syntax",
			schedule: "0-f * * * *",
			wantErr:  true,
		},
		{
			name:     "invalid range start greater",
			schedule: "30-15 * * * *",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schedule := UpdateSchedule{
				At:                 tt.schedule,
				TimeZone:           lo.ToPtr("America/New_York"),
				StartGraceDuration: Duration("30s"),
			}

			errs := schedule.Validate()
			if tt.wantErr {
				require.NotEmpty(errs)
				return
			}
			require.Empty(errs)
		})
	}
}

func TestValidateUpdateScheduleForms(t *testing.T) {
	validOneTimeWindows := lo.ToPtr([]OneTimeWindow{
		{
			Date:               "2026-11-15",
			StartTime:          "22:00",
			StartGraceDuration: "90m",
		},
	})

	tests := []struct {
		name     string
		schedule UpdateSchedule
		wantErr  bool
	}{
		{
			name: "When one-time windows are provided without recurring fields it should pass",
			schedule: UpdateSchedule{
				OneTimeWindows: validOneTimeWindows,
			},
		},
		{
			name: "When recurring fields are provided it should pass",
			schedule: UpdateSchedule{
				At:                 CronExpression("0 4 * * 1"),
				StartGraceDuration: Duration("1h"),
			},
		},
		{
			name: "When recurring and one-time fields are provided it should pass",
			schedule: UpdateSchedule{
				At:                 CronExpression("0 4 * * 1"),
				StartGraceDuration: Duration("1h"),
				OneTimeWindows:     validOneTimeWindows,
			},
		},
		{
			name: "When only at is provided it should fail",
			schedule: UpdateSchedule{
				At: CronExpression("0 4 * * 1"),
			},
			wantErr: true,
		},
		{
			name: "When only start grace duration is provided it should fail",
			schedule: UpdateSchedule{
				StartGraceDuration: Duration("1h"),
			},
			wantErr: true,
		},
		{
			name:     "When no schedule form is provided it should fail",
			schedule: UpdateSchedule{},
			wantErr:  true,
		},
		{
			name: "When one-time windows are empty it should fail",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{}),
			},
			wantErr: true,
		},
		{
			name: "When a one-time window has invalid values it should fail",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{
					{
						Date:               "2026-02-31",
						StartTime:          "24:00",
						StartGraceDuration: "invalid",
					},
				}),
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.schedule.Validate()
			if tt.wantErr {
				require.NotEmpty(t, errs)
				return
			}
			require.Empty(t, errs)
		})
	}
}

func TestValidateUpdateScheduleOneTimeWindows(t *testing.T) {
	tests := []struct {
		name        string
		schedule    UpdateSchedule
		wantErrText string
	}{
		{
			name: "When a one-time-only schedule is valid it should pass",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-11-15",
					StartTime:          "22:00",
					StartGraceDuration: "90m",
					TimeZone:           lo.ToPtr(TimeZone("America/New_York")),
				}}),
			},
		},
		{
			name: "When a combined recurring and one-time schedule is valid it should pass",
			schedule: UpdateSchedule{
				At:                 CronExpression("0 4 * * 1"),
				StartGraceDuration: Duration("1h"),
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-11-16",
					StartTime:          "04:00",
					StartGraceDuration: "2h",
				}}),
			},
		},
		{
			name: "When the schedule is empty it should fail with a schedule error",
			schedule: UpdateSchedule{
				TimeZone: lo.ToPtr(TimeZone("UTC")),
			},
			wantErrText: "schedule",
		},
		{
			name: "When a one-time date is invalid it should identify the date field",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-02-30",
					StartTime:          "22:00",
					StartGraceDuration: "90m",
				}}),
			},
			wantErrText: "oneTimeWindows[0].date",
		},
		{
			name: "When a one-time start time is invalid it should identify the startTime field",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-11-15",
					StartTime:          "24:00",
					StartGraceDuration: "90m",
				}}),
			},
			wantErrText: "oneTimeWindows[0].startTime",
		},
		{
			name: "When a one-time window omits both time fields it should fail",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-11-15",
					StartGraceDuration: "90m",
				}}),
			},
			wantErrText: "oneTimeWindows[0].startTime",
		},
		{
			name: "When a one-time duration is not positive it should identify the duration field",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-11-15",
					StartTime:          "22:00",
					StartGraceDuration: "0s",
				}}),
			},
			wantErrText: "oneTimeWindows[0].startGraceDuration",
		},
		{
			name: "When a one-time duration uses an unsupported unit it should identify the duration field",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-11-15",
					StartTime:          "22:00",
					StartGraceDuration: "1ms",
				}}),
			},
			wantErrText: "oneTimeWindows[0].startGraceDuration",
		},
		{
			name: "invalid one-time time zone",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-11-15",
					StartTime:          "22:00",
					StartGraceDuration: "90m",
					TimeZone:           lo.ToPtr(TimeZone("America/Not_A_Time_Zone")),
				}}),
			},
			wantErrText: "oneTimeWindows[0].timeZone",
		},
		{
			name: "nonexistent one-time local time in an explicit time zone",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-03-08",
					StartTime:          "02:30",
					StartGraceDuration: "90m",
					TimeZone:           lo.ToPtr(TimeZone("America/New_York")),
				}}),
			},
			wantErrText: "oneTimeWindows[0].startTime",
		},
		{
			name: "nonexistent inherited local time in the schedule time zone",
			schedule: UpdateSchedule{
				TimeZone: lo.ToPtr(TimeZone("America/New_York")),
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-03-08",
					StartTime:          "02:30",
					StartGraceDuration: "90m",
				}}),
			},
			wantErrText: "oneTimeWindows[0].startTime",
		},
		{
			name: "valid local time immediately after a spring-forward transition",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-03-08",
					StartTime:          "03:30",
					StartGraceDuration: "90m",
					TimeZone:           lo.ToPtr(TimeZone("America/New_York")),
				}}),
			},
		},
		{
			name: "empty one-time time zone",
			schedule: UpdateSchedule{
				OneTimeWindows: lo.ToPtr([]OneTimeWindow{{
					Date:               "2026-11-15",
					StartTime:          "22:00",
					StartGraceDuration: "90m",
					TimeZone:           lo.ToPtr(TimeZone("")),
				}}),
			},
			wantErrText: "oneTimeWindows[0].timeZone",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.schedule.Validate()
			if tt.wantErrText == "" {
				require.Empty(t, errs)
				return
			}

			require.NotEmpty(t, errs)
			assert.Condition(t, func() bool {
				for _, err := range errs {
					if strings.Contains(err.Error(), tt.wantErrText) {
						return true
					}
				}
				return false
			})
		})
	}
}

func TestValidateUpdateScheduleTimeZone(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name     string
		timeZone string
		wantErr  bool
	}{
		{
			name:     "valid time zone",
			timeZone: "America/Los_Angeles",
		},
		{
			name:     "valid default time zone",
			timeZone: "Local",
		},
		{
			name:     "invalid time zone name with ..",
			timeZone: "America/..",
			wantErr:  true,
		},
		{
			name:     "invalid time zone name with - prefix",
			timeZone: "-America/New_York",
			wantErr:  true,
		},
		{
			name:     "invalid name which exceeds 14 characters",
			timeZone: "ThisShouldNotBePossible/New_York",
			wantErr:  true,
		},
		{
			name:     "invalid ambiguous time zone",
			timeZone: "EST",
			wantErr:  true,
		},
		{
			name:     "valid UTC time zone",
			timeZone: "UTC",
		},
		{
			name:     "valid GMT time zone",
			timeZone: "UTC",
		},
		{
			name:     "invalid time zone with space",
			timeZone: "America/ New_York",
			wantErr:  true,
		},
		{
			name:     "invalid time zone with special characters",
			timeZone: "America/New_York!",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schedule := UpdateSchedule{
				At:                 CronExpression("* * * * *"),
				TimeZone:           lo.ToPtr(tt.timeZone),
				StartGraceDuration: Duration("30s"),
			}

			errs := schedule.Validate()
			if tt.wantErr {
				require.NotEmpty(errs)
				return
			}
			require.Empty(errs)
		})
	}
}

func TestValidateGraceDuration(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name           string
		cronExpression string
		duration       string
		expectError    error
		wantErrText    string
	}{
		{
			name:           "graceDuration within interval",
			cronExpression: "0 * * * *", // every hr
			duration:       "30m",
		},
		{
			name:           "graceDuration exceeds cron interval",
			cronExpression: "0 * * * *", // every hr
			duration:       "2h",
			expectError:    ErrStartGraceDurationExceedsCronInterval,
		},
		{
			name:           "cron every 15 minutes graceDuration within interval",
			cronExpression: "*/15 * * * *", // every 15 minutes
			duration:       "10m",
		},
		{
			name:           "cron every 15 minutes graceDuration exceeds interval",
			cronExpression: "*/15 * * * *", // every 15 minutes
			duration:       "30m",
			expectError:    ErrStartGraceDurationExceedsCronInterval,
		},
		{
			name:           "daily cron graceDuration within interval",
			cronExpression: "0 0 * * *", // every day at midnight (24h)
			duration:       "12h",
		},
		{
			name:           "complex cron graceDuration within interval",
			cronExpression: "0 9,12,15 * * *", // 9 AM, 12 PM, 3 PM
			duration:       "2h",              // shortest interval is 3 hours
		},
		{
			name:           "cron with irregular schedule, graceDuration exceeds shortest interval",
			cronExpression: "0 9,12,15 * * *", // 9 AM, 12 PM, 3 PM
			duration:       "4h",              // shortest interval is 3 hours
			expectError:    ErrStartGraceDurationExceedsCronInterval,
		},
		{
			name:           "zero graceDuration should be rejected",
			cronExpression: "0 * * * *",
			duration:       "0s",
			wantErrText:    "must be positive",
		},
		{
			name:           "negative graceDuration should be rejected",
			cronExpression: "0 * * * *",
			duration:       "-1m",
			wantErrText:    "must be positive",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
			schedule, err := parser.Parse(tt.cronExpression)
			require.NoError(err)

			err = validateGraceDuration(schedule, tt.duration)
			if tt.expectError != nil {
				require.Error(err)
				return
			}
			if tt.wantErrText != "" {
				require.ErrorContains(err, tt.wantErrText)
				return
			}
			require.NoError(err)
		})
	}
}

func TestValidateScheduleAndGraceDuration(t *testing.T) {
	tests := []struct {
		name           string
		cronExpression string
		duration       string
		errMsg         string
	}{
		{
			name:           "invalid cron expression, valid duration",
			cronExpression: "* * * * * *", // invalid expression, too many *s
			duration:       "30m",
			errMsg:         "cannot validate grace duration",
		},
		{
			name:           "valid cron expression, invalid duration",
			cronExpression: "0 * * * *", // every hr
			duration:       "invalid",
			errMsg:         "invalid duration",
		},
		// basic case that is handled more in depth in the TestValidateGraceDuration cases
		{
			name:           "valid cron expression, valid duration",
			cronExpression: "0 * * * *", // every hr
			duration:       "30m",
			errMsg:         "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			schedule := UpdateSchedule{
				At:                 tt.cronExpression,
				StartGraceDuration: tt.duration,
			}

			errs := schedule.Validate()
			if tt.errMsg != "" {
				require.Condition(func() bool {
					for _, err := range errs {
						if strings.Contains(err.Error(), tt.errMsg) {
							return true
						}
					}
					return false
				})
				return
			}
			require.Empty(errs)
		})
	}
}

func TestValidateParametersInString(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name           string
		paramString    string
		containsParams bool
		expectError    int
	}{
		{
			name:           "no parameters",
			paramString:    "hello world",
			containsParams: false,
			expectError:    0,
		},
		{
			name:           "simple name access",
			paramString:    "hello {{ .metadata.name }} world",
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "name access using Go struct syntax fails",
			paramString:    "hello {{ .Metadata.Name }} world",
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "label access using Go struct syntax fails",
			paramString:    "hello {{ .Metadata.Labels.key }} world",
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "accessing non-exposed field fails",
			paramString:    "hello {{ .metadata.annotations.key }} world",
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "upper name",
			paramString:    "{{ upper .metadata.name }}",
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "upper label",
			paramString:    "{{ upper .metadata.labels.key }}",
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "lower name",
			paramString:    "{{ lower .metadata.name }}",
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "lower label",
			paramString:    "{{ lower .metadata.labels.key }}",
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "replace name",
			paramString:    "{{ replace \"old\" \"new\" .metadata.name }}",
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "replace label",
			paramString:    "{{ replace \"old\" \"new\" .metadata.labels.key }}",
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "index",
			paramString:    "{{ index .metadata.labels \"key\" }}",
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "missing function",
			paramString:    "{{ badfunction .metadata.labels \"key\" }}",
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "using range",
			paramString:    "Labels: {{range $key, $value := .metadata.labels }} {{$key}}: {{$value}} {{ end }}",
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "using if",
			paramString:    "{{if .metadata.name }} Resource Name: {{ .metadata.name }} {{ else }} Resource Name is not set. {{ end }}",
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "using else if",
			paramString:    `{{if eq .metadata.name "prod"}}production{{else if eq .metadata.name "dev"}}development{{else}}unknown{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "using with",
			paramString:    `{{with .metadata.name}}Name: {{.}}{{else}}no name{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "nested if",
			paramString:    `{{if .metadata.name}}{{if eq .metadata.name "prod"}}production{{end}}{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "if with comparison",
			paramString:    `{{if ne .metadata.name ""}}{{.metadata.name}}{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "range inside if is rejected",
			paramString:    `{{if .metadata.name}}{{range $k, $v := .metadata.labels}}{{$k}}={{$v}}{{end}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "range inside with is rejected",
			paramString:    `{{with .metadata.labels}}{{range $k, $v := .}}{{$k}}={{$v}}{{end}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "range inside else branch is rejected",
			paramString:    `{{if .metadata.name}}ok{{else}}{{range $k, $v := .metadata.labels}}{{$k}}={{$v}}{{end}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "invalid field access in else branch is rejected",
			paramString:    `{{if .metadata.name}}ok{{else}}{{.metadata.annotations.key}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "invalid field access in label-gated branch is rejected",
			paramString:    `{{if .metadata.labels.env}}{{.metadata.annotations.key}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "invalid field access in with body is rejected",
			paramString:    `{{with .metadata.labels.region}}{{.metadata.annotations}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "root field without dollar in with body is rejected",
			paramString:    `{{with .metadata.labels.region}}{{.metadata.name}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "else if with label comparisons",
			paramString:    `{{if eq .metadata.labels.env "prod"}}production{{else if eq .metadata.labels.env "staging"}}staging{{else}}development{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "dollar-rooted invalid field access is rejected",
			paramString:    `{{$.metadata.annotations.key}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "dollar-rooted invalid field inside with body is rejected",
			paramString:    `{{with .metadata.labels.region}}{{$.metadata.annotations.key}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "dollar-rooted valid field access",
			paramString:    `{{with .metadata.labels.region}}region={{.}} name={{$.metadata.name}}{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "chained field access is rejected",
			paramString:    `{{with .metadata.labels.region}}{{(index $ "metadata").annotations.key}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "with else branch preserves root context",
			paramString:    `{{with .metadata.labels.region}}{{.}}{{else}}{{.metadata.name}}{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "if inside with body using dollar",
			paramString:    `{{with .metadata.labels.region}}{{if $.metadata.name}}{{.}}{{end}}{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "valid dot access in with body",
			paramString:    `{{with .metadata.labels.region}}Region: {{.}}{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "getOrDefault in conditional",
			paramString:    `{{if getOrDefault .metadata.labels "env" ""}}yes{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "index in conditional",
			paramString:    `{{if index .metadata.labels "my-key"}}yes{{end}}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "deviceHasImageMode guard",
			paramString:    `{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "deviceHasImageMode guard with a label reference in the body",
			paramString:    `{{ if deviceHasImageMode }}quay.io/org/os:{{ .metadata.labels.version }}{{ end }}`,
			containsParams: true,
			expectError:    0,
		},
		{
			name:           "deviceHasImageMode with an argument is rejected",
			paramString:    `{{ if deviceHasImageMode .metadata.labels }}yes{{ end }}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "excessive nesting depth is rejected",
			paramString:    `{{if .metadata.name}}{{if .metadata.name}}{{if .metadata.name}}{{if .metadata.name}}{{if .metadata.name}}{{if .metadata.name}}{{if .metadata.name}}{{if .metadata.name}}{{if .metadata.name}}{{if .metadata.name}}{{if .metadata.name}}deep{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}{{end}}`,
			containsParams: true,
			expectError:    1,
		},
		{
			name:           "pipeline",
			paramString:    "{{ .metadata.labels.key | lower | replace \" \" \"-\"}}",
			containsParams: true,
			expectError:    0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			containsParams, errs := validateParametersInString(&(tt.paramString), "path", true)
			require.Len(errs, tt.expectError)
			if len(errs) == 0 {
				require.Equal(tt.containsParams, containsParams)
			}
		})
	}
}

func TestValidateInlineApplicationProviderSpec(t *testing.T) {
	plain := EncodingPlain
	base64Enc := EncodingBase64
	composeSpec := `version: '3'
services:
  app:
    image: quay.io/flightctl-tests/alpine:v1`

	composeInvalidSpecContainerName := `version: '3'
services:
  app:
    container_name: app
    image: quay.io/flightctl-tests/alpine:v1`

	composeInvalidSpecContainerShortname := `version: '3'
services:
  app:
    image: nginx:latest`

	quadletContainerSpec := `[Container]
Image=quay.io/podman/hello:latest
PublishPort=8080:80`

	quadletBuildSpec := `[Build]
ContextDir=/tmp/build`

	base64Content := base64.StdEncoding.EncodeToString([]byte(composeSpec))
	tests := []struct {
		name          string
		appType       AppType
		spec          InlineApplicationProviderSpec
		fleetTemplate bool
		expectErr     bool
	}{
		{
			name:    "valid plain content",
			appType: AppTypeCompose,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{
						Path:            "docker-compose.yaml",
						Content:         lo.ToPtr(composeSpec),
						ContentEncoding: &plain,
					},
				},
			},
			expectErr: false,
		},
		{
			name:    "duplicate path",
			appType: AppTypeCompose,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{Path: "docker-compose.yaml", Content: lo.ToPtr("abc"), ContentEncoding: &plain},
					{Path: "docker-compose.yaml", Content: lo.ToPtr("def"), ContentEncoding: &plain},
				},
			},
			expectErr: true,
		},
		{
			name:    "invalid base64 content",
			appType: AppTypeCompose,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{Path: "podman-compose.yaml", Content: lo.ToPtr(composeSpec), ContentEncoding: &base64Enc},
				},
			},
			expectErr: true,
		},
		{
			name:    "valid base64 content",
			appType: AppTypeCompose,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{Path: "podman-compose.yml", Content: &base64Content, ContentEncoding: &base64Enc},
				},
			},
			expectErr: false,
		},
		{
			name:    "unknown encoding",
			appType: AppTypeCompose,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{Path: "docker-compose.yaml", Content: lo.ToPtr(composeSpec), ContentEncoding: lo.ToPtr(EncodingType("unknown"))},
				},
			},
			expectErr: true,
		},
		{
			name:    "invalid compose path",
			appType: AppTypeCompose,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{Path: "invalid-compose.yaml", Content: lo.ToPtr(composeSpec), ContentEncoding: &plain},
				},
			},
			expectErr: true,
		},
		{
			name:    "invalid use of container_name",
			appType: AppTypeCompose,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{Path: "docker-compose.yaml", Content: lo.ToPtr(composeInvalidSpecContainerName), ContentEncoding: &plain},
				},
			},
			expectErr: true,
		},
		{
			name:    "invalid container short name",
			appType: AppTypeCompose,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{Path: "docker-compose.yaml", Content: lo.ToPtr(composeInvalidSpecContainerShortname), ContentEncoding: &plain},
				},
			},
			expectErr: true,
		},
		{
			name:    "valid quadlet container file",
			appType: AppTypeQuadlet,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{Path: "app.container", Content: lo.ToPtr(quadletContainerSpec), ContentEncoding: &plain},
				},
			},
			expectErr: false,
		},
		{
			name:    "unsupported quadlet build type",
			appType: AppTypeQuadlet,
			spec: InlineApplicationProviderSpec{
				Inline: []ApplicationContent{
					{Path: "app.build", Content: lo.ToPtr(quadletBuildSpec), ContentEncoding: &plain},
				},
			},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.spec.Validate(tt.appType, tt.fleetTemplate)
			if tt.expectErr {
				require.NotEmpty(t, errs, "expected errors but got none")
			} else {
				require.Empty(t, errs, "expected no errors but got: %v", errs)
			}
		})
	}
}

func TestInlineApplicationProviderSpecValidateQuadletNames(t *testing.T) {
	tests := []struct {
		name       string
		inline     []ApplicationContent
		wantErr    bool
		wantSubstr string
	}{
		{
			name: "duplicate volume names",
			inline: []ApplicationContent{
				{
					Path:    "test.volume",
					Content: lo.ToPtr("[Volume]\nVolumeName=testdata\nDriver=local\n"),
				},
				{
					Path:    "test2.volume",
					Content: lo.ToPtr("[Volume]\nVolumeName=testdata\nDriver=local\n"),
				},
			},
			wantErr:    true,
			wantSubstr: `duplicate VolumeName "testdata"`,
		},
		{
			name: "unique names across types",
			inline: []ApplicationContent{
				{
					Path:    "app.container",
					Content: lo.ToPtr("[Container]\nContainerName=shared\nImage=quay.io/podman/hello:latest\n"),
				},
				{
					Path:    "net.network",
					Content: lo.ToPtr("[Network]\nNetworkName=shared\n"),
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := InlineApplicationProviderSpec{Inline: tt.inline}
			errs := spec.Validate(AppTypeQuadlet, false)
			if tt.wantErr {
				require.NotEmpty(t, errs, "expected duplicate error, got none")
				found := false
				for _, err := range errs {
					if strings.Contains(err.Error(), tt.wantSubstr) {
						found = true
						break
					}
				}
				require.True(t, found, "expected error containing %q, got %v", tt.wantSubstr, errs)
			} else {
				for _, err := range errs {
					require.NotContains(t, err.Error(), "duplicate", "unexpected duplicate error: %v", err)
				}
			}
		})
	}
}

func TestValidateAlertRules(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name             string
		rules            []ResourceAlertRule
		samplingInterval string
		wantErrs         []error
	}{
		{
			name: "valid increasing thresholds",
			rules: []ResourceAlertRule{
				{Severity: ResourceAlertSeverityTypeInfo, Percentage: 10, Duration: "3s"},
				{Severity: ResourceAlertSeverityTypeWarning, Percentage: 20, Duration: "4s"},
				{Severity: ResourceAlertSeverityTypeCritical, Percentage: 30, Duration: "3s"},
			},
			samplingInterval: "1s",
			wantErrs:         nil,
		},
		{
			name: "info equals warning",
			rules: []ResourceAlertRule{
				{Severity: ResourceAlertSeverityTypeInfo, Percentage: 20, Duration: "4s"},
				{Severity: ResourceAlertSeverityTypeWarning, Percentage: 20, Duration: "3s"},
			},
			wantErrs:         []error{ErrInfoAlertLessThanWarn},
			samplingInterval: "1s",
		},
		{
			name: "warning greater than critical",
			rules: []ResourceAlertRule{
				{Severity: ResourceAlertSeverityTypeWarning, Percentage: 50, Duration: "4s"},
				{Severity: ResourceAlertSeverityTypeCritical, Percentage: 40, Duration: "3s"},
			},
			wantErrs:         []error{ErrWarnAlertLessThanCritical},
			samplingInterval: "1s",
		},
		{
			name: "info greater than critical",
			rules: []ResourceAlertRule{
				{Severity: ResourceAlertSeverityTypeInfo, Percentage: 90, Duration: "3s"},
				{Severity: ResourceAlertSeverityTypeCritical, Percentage: 70, Duration: "4s"},
			},
			wantErrs:         []error{ErrInfoAlertLessThanCritical},
			samplingInterval: "1s",
		},
		{
			name: "duplicate severity and percentage",
			rules: []ResourceAlertRule{
				{Severity: ResourceAlertSeverityTypeWarning, Percentage: 10, Duration: "3s"},
				{Severity: ResourceAlertSeverityTypeWarning, Percentage: 10, Duration: "3s"},
			},
			wantErrs:         []error{ErrDuplicateAlertSeverity},
			samplingInterval: "1s",
		},
		{
			name: "duplicate severity",
			rules: []ResourceAlertRule{
				{Severity: ResourceAlertSeverityTypeWarning, Percentage: 20, Duration: "3s"},
				{Severity: ResourceAlertSeverityTypeWarning, Percentage: 10, Duration: "5s"},
			},
			wantErrs:         []error{ErrDuplicateAlertSeverity},
			samplingInterval: "1s",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validateAlertRules(tt.rules, tt.samplingInterval)
			if len(tt.wantErrs) > 0 {
				require.Len(errs, len(tt.wantErrs), "expected %d errors but got %d", len(tt.wantErrs), len(errs))
				for i, wantErr := range tt.wantErrs {
					require.ErrorIs(errs[i], wantErr, "expected error at index %d to be %v, got: %v", i, wantErr, errs[i])
				}
			} else {
				require.Empty(errs, "expected no errors but got: %v", errs)
			}
		})
	}
}

func TestValidateConfigs(t *testing.T) {
	const (
		dupName    = "my-config"
		sharedName = "shared-name"
		pathA      = "/path/a"
		pathB      = "/path/b"
		pathC      = "/path/c"
		mntSecret  = "/mnt/secret"
	)

	require := require.New(t)
	tests := []struct {
		name    string
		configs []ConfigProviderSpec
		wantErr bool
	}{
		{
			name:    "duplicate http paths",
			configs: []ConfigProviderSpec{newHttpConfigProviderSpec("/dupe"), newHttpConfigProviderSpec("/dupe")},
			wantErr: true,
		},
		{
			name:    "duplicate inline paths",
			configs: []ConfigProviderSpec{newInlineConfigProviderSpec([]string{"/dupe", "/dupe"})},
			wantErr: true,
		},
		{
			name:    "http vs inline same path",
			configs: []ConfigProviderSpec{newHttpConfigProviderSpec("/dupe"), newInlineConfigProviderSpec([]string{"/dupe"})},
			wantErr: true,
		},
		{
			name:    "http vs multiple inline same path",
			configs: []ConfigProviderSpec{newHttpConfigProviderSpec("/dupe"), newInlineConfigProviderSpec([]string{"/new", "/dupe"})},
			wantErr: true,
		},
		{
			name:    "all unique",
			configs: []ConfigProviderSpec{newHttpConfigProviderSpec("/new"), newInlineConfigProviderSpec([]string{"/new2"})},
			wantErr: false,
		},
		{
			name:    "empty configs",
			configs: []ConfigProviderSpec{},
			wantErr: false,
		},
		{
			name: "When duplicate http config names are used it should reject",
			configs: []ConfigProviderSpec{
				newNamedHttpConfigProviderSpec(dupName, pathA),
				newNamedHttpConfigProviderSpec(dupName, pathB),
			},
			wantErr: true,
		},
		{
			name: "When duplicate inline config names are used it should reject",
			configs: []ConfigProviderSpec{
				newNamedInlineConfigProviderSpec(dupName, []string{pathA}),
				newNamedInlineConfigProviderSpec(dupName, []string{pathB}),
			},
			wantErr: true,
		},
		{
			name: "When duplicate names across http and inline types it should reject",
			configs: []ConfigProviderSpec{
				newNamedHttpConfigProviderSpec(sharedName, pathA),
				newNamedInlineConfigProviderSpec(sharedName, []string{pathB}),
			},
			wantErr: true,
		},
		{
			name: "When duplicate names across git and http types it should reject",
			configs: []ConfigProviderSpec{
				newNamedGitConfigProviderSpec(sharedName),
				newNamedHttpConfigProviderSpec(sharedName, pathA),
			},
			wantErr: true,
		},
		{
			name: "When duplicate names across k8s and inline types it should reject",
			configs: []ConfigProviderSpec{
				newNamedK8sSecretConfigProviderSpec(sharedName, mntSecret),
				newNamedInlineConfigProviderSpec(sharedName, []string{pathA}),
			},
			wantErr: true,
		},
		{
			name: "When all config names are unique it should accept",
			configs: []ConfigProviderSpec{
				newNamedHttpConfigProviderSpec("config-a", pathA),
				newNamedHttpConfigProviderSpec("config-b", pathB),
				newNamedInlineConfigProviderSpec("config-c", []string{pathC}),
				newNamedGitConfigProviderSpec("config-d"),
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validateConfigs(tt.configs, true)
			if tt.wantErr {
				require.NotEmpty(errs, "expected errors but got none")
				return
			}
			require.Empty(errs, "expected no errors but got: %v", errs)
		})
	}
}

func newHttpConfigProviderSpec(path string) ConfigProviderSpec {
	var provider ConfigProviderSpec
	spec := HttpConfigProviderSpec{
		Name: "default-provider",
		HttpRef: struct {
			FilePath   string  `json:"filePath"`
			Repository string  `json:"repository"`
			Suffix     *string `json:"suffix,omitempty"`
		}{
			FilePath:   path,
			Repository: "default-repo",
			Suffix:     nil,
		},
	}
	_ = provider.FromHttpConfigProviderSpec(spec)
	return provider
}

func newInlineConfigProviderSpec(paths []string) ConfigProviderSpec {
	var provider ConfigProviderSpec
	var inlines []FileSpec

	for _, path := range paths {
		inlines = append(inlines, FileSpec{
			Path: path,
		})
	}

	spec := InlineConfigProviderSpec{
		Name:   "default-inline-provider",
		Inline: inlines,
	}

	_ = provider.FromInlineConfigProviderSpec(spec)
	return provider
}

func newNamedHttpConfigProviderSpec(name, path string) ConfigProviderSpec {
	var provider ConfigProviderSpec
	spec := HttpConfigProviderSpec{
		Name: name,
		HttpRef: struct {
			FilePath   string  `json:"filePath"`
			Repository string  `json:"repository"`
			Suffix     *string `json:"suffix,omitempty"`
		}{
			FilePath:   path,
			Repository: "default-repo",
			Suffix:     nil,
		},
	}
	_ = provider.FromHttpConfigProviderSpec(spec)
	return provider
}

func newNamedInlineConfigProviderSpec(name string, paths []string) ConfigProviderSpec {
	var provider ConfigProviderSpec
	var inlines []FileSpec
	for _, p := range paths {
		inlines = append(inlines, FileSpec{Path: p})
	}
	spec := InlineConfigProviderSpec{
		Name:   name,
		Inline: inlines,
	}
	_ = provider.FromInlineConfigProviderSpec(spec)
	return provider
}

func newNamedGitConfigProviderSpec(name string) ConfigProviderSpec {
	var provider ConfigProviderSpec
	spec := GitConfigProviderSpec{
		Name: name,
		GitRef: struct {
			Path           string `json:"path"`
			Repository     string `json:"repository"`
			TargetRevision string `json:"targetRevision"`
		}{
			Path:           "/etc/app",
			Repository:     "default-repo",
			TargetRevision: "main",
		},
	}
	_ = provider.FromGitConfigProviderSpec(spec)
	return provider
}

func newNamedK8sSecretConfigProviderSpec(name, mountPath string) ConfigProviderSpec {
	var provider ConfigProviderSpec
	spec := KubernetesSecretProviderSpec{
		Name: name,
		SecretRef: struct {
			Group     string   `json:"group,omitempty"`
			MountPath string   `json:"mountPath"`
			Name      string   `json:"name"`
			Namespace string   `json:"namespace"`
			User      Username `json:"user,omitempty"`
		}{
			MountPath: mountPath,
			Name:      "my-secret",
			Namespace: "default",
		},
	}
	_ = provider.FromKubernetesSecretProviderSpec(spec)
	return provider
}

func TestValidateApplications(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name          string
		apps          []ApplicationProviderSpec
		fleetTemplate bool
		wantErrs      []string
	}{
		{
			name: "duplicate volume name in single application",
			apps: []ApplicationProviderSpec{
				newTestApplication(require, "app1", "quay.io/app/image:1", "quay.io/vol/image:1", "vol1", "vol1"),
			},
			wantErrs: []string{"duplicate volume name for application"},
		},
		{
			name: "duplicate application name",
			apps: []ApplicationProviderSpec{
				newTestApplication(require, "app1", "quay.io/app/image:1", "quay.io/vol/image:1", "vol1"),
				newTestApplication(require, "app1", "quay.io/app/image:2", "quay.io/vol/image:1", "vol2"),
			},
			wantErrs: []string{"duplicate application name"},
		},
		{
			name: "duplicate volume name across multiple applications",
			apps: []ApplicationProviderSpec{
				newTestApplication(require, "app1", "quay.io/app/image:1", "quay.io/vol/image:1", "vol1"),
				newTestApplication(require, "app2", "quay.io/app/image:2", "quay.io/vol/image:1", "vol1"),
			},
		},
		{
			name: "When VM applications publish the same host port it should reject the configuration",
			apps: []ApplicationProviderSpec{
				newTestVmInlineAppWithPorts(t, "app1", []string{"8080:80"}),
				newTestVmInlineAppWithPorts(t, "app2", []string{"8080:81"}),
			},
			wantErrs: []string{"host port 8080/tcp is already used by application \"app1\""},
		},
		{
			name: "When VM applications publish the same host port with an explicit TCP protocol it should reject the configuration",
			apps: []ApplicationProviderSpec{
				newTestVmInlineAppWithPorts(t, "app1", []string{"8080:80"}),
				newTestVmInlineAppWithPorts(t, "app2", []string{"8080:81/tcp"}),
			},
			wantErrs: []string{"host port 8080/tcp is already used by application \"app1\""},
		},
		{
			name: "When VM applications publish the same host port on different protocols it should accept the configuration",
			apps: []ApplicationProviderSpec{
				newTestVmInlineAppWithPorts(t, "app1", []string{"8080:80/tcp"}),
				newTestVmInlineAppWithPorts(t, "app2", []string{"8080:81/udp"}),
			},
		},
		{
			name: "When VM and container applications publish the same host port it should reject the configuration",
			apps: []ApplicationProviderSpec{
				newTestVmInlineAppWithPorts(t, "vm-app", []string{"8080:80"}),
				newTestApplicationWithPortsAndResources(require, "container-app", "quay.io/app/image:1", []string{"8080:81"}, nil),
			},
			wantErrs: []string{"host port 8080/tcp is already used by application \"vm-app\""},
		},
		{
			name: "When Quadlet and VM applications publish the same host port it should reject the configuration",
			apps: []ApplicationProviderSpec{
				newTestQuadletInlineApp(t, "quadlet-app", map[string]string{
					"app.container": "[Container]\nImage=quay.io/app/image:1\nPublishPort=8080:80",
				}),
				newTestVmInlineAppWithPorts(t, "vm-app", []string{"8080:81"}),
			},
			wantErrs: []string{"host port 8080/tcp is already used by application \"quadlet-app\""},
		},
		{
			name: "When Quadlet and VM applications publish the same host port on different protocols it should accept the configuration",
			apps: []ApplicationProviderSpec{
				newTestQuadletInlineApp(t, "quadlet-app", map[string]string{
					"app.container": "[Container]\nImage=quay.io/app/image:1\nPublishPort=8080:80/udp",
				}),
				newTestVmInlineAppWithPorts(t, "vm-app", []string{"8080:81/tcp"}),
			},
		},
		{
			name: "invalid volume name",
			apps: []ApplicationProviderSpec{
				newTestApplication(require, "app1", "quay.io/app/image:1", "quay.io/vol/image:1", "vol@1"),
			},
			wantErrs: []string{"spec.applications[app1].volumes[0].name: Invalid value"},
		},

		{
			name: "invalid application name",
			apps: []ApplicationProviderSpec{
				newTestApplication(require, "app@1", "quay.io/app/image:1", "quay.io/vol/image:1", "vol1"),
			},
			wantErrs: []string{"spec.applications[].name: Invalid value"},
		},
		{
			name: "invalid application image",
			apps: []ApplicationProviderSpec{
				newTestApplication(require, "app1", "_invalid-app", "quay.io/vol/image:1", "vol1"),
			},
			wantErrs: []string{"spec.applications[app1].image: Invalid value"},
		},
		{
			name: "invalid application volume image",
			apps: []ApplicationProviderSpec{
				newTestApplication(require, "app1", "quay.io/app/image:1", "_invalid-vol", "vol1"),
			},
			wantErrs: []string{"spec.applications[app1].volumes[0].image.reference"},
		},
		{
			name: "container app with image volume - invalid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithVolume(require, "app1", AppTypeContainer, "quay.io/app/image:1", createImageVolume(t, "vol1", "quay.io/vol/image:1")),
			},
			wantErrs: []string{"image application volume provider invalid for app type: container"},
		},
		{
			name: "container app with mount volume - valid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithVolume(require, "app1", AppTypeContainer, "quay.io/app/image:1", createMountVolume(t, "vol1", "/host:/container")),
			},
		},
		{
			name: "container app with image-mount volume - valid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithVolume(require, "app1", AppTypeContainer, "quay.io/app/image:1", createImageMountVolume(t, "vol1", "quay.io/vol/image:1", "/host:/container")),
			},
		},
		{
			name: "compose app with image volume - valid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithVolume(require, "app1", AppTypeCompose, "quay.io/app/image:1", createImageVolume(t, "vol1", "quay.io/vol/image:1")),
			},
		},
		{
			name: "compose app with mount volume - invalid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithVolume(require, "app1", AppTypeCompose, "quay.io/app/image:1", createMountVolume(t, "vol1", "/host:/container")),
			},
			wantErrs: []string{"mount application volume provider invalid for app type: compose"},
		},
		{
			name: "compose app with image-mount volume - invalid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithVolume(require, "app1", AppTypeCompose, "quay.io/app/image:1", createImageMountVolume(t, "vol1", "quay.io/vol/image:1", "/host:/container")),
			},
			wantErrs: []string{"image mount application volume provider invalid for app type: compose"},
		},
		{
			name: "quadlet app with image volume - valid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithVolume(require, "app1", AppTypeQuadlet, "quay.io/app/image:1", createImageVolume(t, "vol1", "quay.io/vol/image:1")),
			},
		},
		{
			name: "quadlet app with mount volume - invalid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithVolume(require, "app1", AppTypeQuadlet, "quay.io/app/image:1", createMountVolume(t, "vol1", "/host:/container")),
			},
			wantErrs: []string{"mount application volume provider invalid for app type: quadlet"},
		},
		{
			name: "quadlet app with image-mount volume - invalid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithVolume(require, "app1", AppTypeQuadlet, "quay.io/app/image:1", createImageMountVolume(t, "vol1", "quay.io/vol/image:1", "/host:/container")),
			},
			wantErrs: []string{"image mount application volume provider invalid for app type: quadlet"},
		},
		{
			name: "container app with ports - valid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", []string{"8080:80"}, nil),
			},
		},
		{
			name: "container app with ports out of range",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", []string{"0:65536"}, nil),
			},
			wantErrs: []string{"must be a number in the valid port range", "must be a number in the valid port range"},
		},
		{
			name: "container app with resources - valid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Cpu:    lo.ToPtr("1"),
						Memory: lo.ToPtr("512m"),
					},
				}),
			},
		},
		{
			name: "container app with resources - valid",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Cpu:    lo.ToPtr("1e3"),
						Memory: lo.ToPtr("512000000"),
					},
				}),
			},
		},
		{
			name: "container app with valid port format",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", []string{"8080:80", "443:443"}, nil),
			},
		},
		{
			name: "container app with invalid port format - no colon",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", []string{"8080"}, nil),
			},
			wantErrs: []string{"must be in format 'portnumber:portnumber[/protocol]'"},
		},
		{
			name: "container app with invalid port format - not numbers",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", []string{"abc:def"}, nil),
			},
			wantErrs: []string{"must be in format 'portnumber:portnumber[/protocol]'"},
		},
		{
			name: "container app with invalid port format - too many colons",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", []string{"8080:80:90"}, nil),
			},
			wantErrs: []string{"must be in format 'portnumber:portnumber[/protocol]'"},
		},
		{
			name: "container app with valid CPU formats",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Cpu: lo.ToPtr("1.5"),
					},
				}),
			},
		},
		{
			name: "container app with invalid CPU format",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Cpu: lo.ToPtr("not-a-number"),
					},
				}),
			},
			wantErrs: []string{"must be a valid number"},
		},
		{
			name: "container app with valid memory formats",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Memory: lo.ToPtr("512m"),
					},
				}),
			},
		},
		{
			name: "container app with valid memory format - bytes",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Memory: lo.ToPtr("1024b"),
					},
				}),
			},
		},
		{
			name: "container app with valid memory format - kibibytes",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Memory: lo.ToPtr("256k"),
					},
				}),
			},
		},
		{
			name: "container app with valid memory format - gibibytes",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Memory: lo.ToPtr("2g"),
					},
				}),
			},
		},
		{
			name: "container app with invalid memory format - wrong unit",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Memory: lo.ToPtr("1gb"),
					},
				}),
			},
			wantErrs: []string{"must be in format 'number[unit]' where unit is b, k, m, or g"},
		},
		{
			name: "container app with invalid memory format - uppercase unit",
			apps: []ApplicationProviderSpec{
				newTestApplicationWithPortsAndResources(require, "app1", "quay.io/app/image:1", nil, &ApplicationResources{
					Limits: &ApplicationResourceLimits{
						Memory: lo.ToPtr("512M"),
					},
				}),
			},
			wantErrs: []string{"must be in format 'number[unit]' where unit is b, k, m, or g"},
		},
		{
			name: "container app with client-supplied desiredState is rejected",
			apps: []ApplicationProviderSpec{
				newTestContainerAppWithLifecycle(require, "app1", lo.ToPtr(ApplicationDesiredStateStopped), nil),
			},
			wantErrs: []string{"spec.applications[app1].desiredState is read-only"},
		},
		{
			name: "container app with client-supplied restartGeneration is rejected",
			apps: []ApplicationProviderSpec{
				newTestContainerAppWithLifecycle(require, "app1", nil, lo.ToPtr(1)),
			},
			wantErrs: []string{"spec.applications[app1].restartGeneration is read-only"},
		},
		{
			name: "container app with both client-supplied lifecycle fields is rejected for both",
			apps: []ApplicationProviderSpec{
				newTestContainerAppWithLifecycle(require, "app1", lo.ToPtr(ApplicationDesiredStateStopped), lo.ToPtr(1)),
			},
			wantErrs: []string{"spec.applications[app1].desiredState is read-only", "spec.applications[app1].restartGeneration is read-only"},
		},
		{
			name: "container app without lifecycle fields is valid",
			apps: []ApplicationProviderSpec{
				newTestContainerAppWithLifecycle(require, "app1", nil, nil),
			},
		},
		{
			name: "helm app with client-supplied desiredState is rejected",
			apps: []ApplicationProviderSpec{
				newTestHelmAppWithLifecycle(require, "app1", lo.ToPtr(ApplicationDesiredStateStopped), nil),
			},
			wantErrs: []string{"spec.applications[app1].desiredState is read-only"},
		},
		{
			name: "helm app with client-supplied restartGeneration is rejected",
			apps: []ApplicationProviderSpec{
				newTestHelmAppWithLifecycle(require, "app1", nil, lo.ToPtr(1)),
			},
			wantErrs: []string{"spec.applications[app1].restartGeneration is read-only"},
		},
		{
			name: "compose app with client-supplied desiredState is rejected",
			apps: []ApplicationProviderSpec{
				newTestComposeAppWithLifecycle(require, "app1", lo.ToPtr(ApplicationDesiredStateStopped), nil),
			},
			wantErrs: []string{"spec.applications[app1].desiredState is read-only"},
		},
		{
			name: "compose app with client-supplied restartGeneration is rejected",
			apps: []ApplicationProviderSpec{
				newTestComposeAppWithLifecycle(require, "app1", nil, lo.ToPtr(1)),
			},
			wantErrs: []string{"spec.applications[app1].restartGeneration is read-only"},
		},
		{
			name: "quadlet app with client-supplied desiredState is rejected",
			apps: []ApplicationProviderSpec{
				newTestQuadletAppWithLifecycle(require, "app1", lo.ToPtr(ApplicationDesiredStateStopped), nil),
			},
			wantErrs: []string{"spec.applications[app1].desiredState is read-only"},
		},
		{
			name: "quadlet app with client-supplied restartGeneration is rejected",
			apps: []ApplicationProviderSpec{
				newTestQuadletAppWithLifecycle(require, "app1", nil, lo.ToPtr(1)),
			},
			wantErrs: []string{"spec.applications[app1].restartGeneration is read-only"},
		},
		{
			name: "vm app with client-supplied desiredState is rejected",
			apps: []ApplicationProviderSpec{
				newTestVmAppWithLifecycle(require, "app1", lo.ToPtr(ApplicationDesiredStateStopped), nil),
			},
			wantErrs: []string{"spec.applications[app1].desiredState is read-only"},
		},
		{
			name: "vm app with client-supplied restartGeneration is rejected",
			apps: []ApplicationProviderSpec{
				newTestVmAppWithLifecycle(require, "app1", nil, lo.ToPtr(1)),
			},
			wantErrs: []string{"spec.applications[app1].restartGeneration is read-only"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotErrs := validateApplications(tt.apps, tt.fleetTemplate)
			if len(tt.wantErrs) > 0 {
				require.Len(gotErrs, len(tt.wantErrs), "expected %d errors but got %d", len(tt.wantErrs), len(gotErrs))
				for i, wantErr := range tt.wantErrs {
					require.Contains(gotErrs[i].Error(), wantErr, "expected error at index %d to contain %q, got: %v", i, wantErr, gotErrs[i])
				}
			} else {
				require.Empty(gotErrs, "expected no errors but got: %v", gotErrs)
			}
		})
	}
}

func TestValidateApplicationsRejectsClientDeltaHints(t *testing.T) {
	for _, appType := range []AppType{AppTypeContainer, AppTypeHelm, AppTypeCompose, AppTypeQuadlet, AppTypeVm} {
		t.Run("When a client supplies deltaImage on a "+string(appType)+" application it should reject it as read-only", func(t *testing.T) {
			app := newTestImageApplicationWithDeltaImage(t, appType)
			errs := validateApplications([]ApplicationProviderSpec{app}, false)
			require.Len(t, errs, 1)
			require.ErrorContains(t, errs[0], "spec.applications[app1].deltaImage is read-only")
		})
	}

	for _, appType := range []AppType{AppTypeCompose, AppTypeQuadlet, AppTypeVm} {
		t.Run("When a client supplies deltaImages on an inline "+string(appType)+" application it should reject them as read-only", func(t *testing.T) {
			app := newTestInlineApplicationWithDeltaImages(t, appType)
			errs := validateApplications([]ApplicationProviderSpec{app}, false)
			joinedErrs := make([]string, len(errs))
			for i, err := range errs {
				joinedErrs[i] = err.Error()
			}
			require.Contains(t, strings.Join(joinedErrs, "\n"), ".deltaImages is read-only")
		})
	}
}

func newTestImageApplicationWithDeltaImage(t *testing.T, appType AppType) ApplicationProviderSpec {
	t.Helper()

	const name = "app1"
	imageSpec := ImageApplicationProviderSpec{
		Image:      "quay.io/acme/app:v1",
		DeltaImage: lo.ToPtr("quay.io/acme/app-delta:v1"),
	}
	var app ApplicationProviderSpec
	switch appType {
	case AppTypeContainer:
		provider := ContainerApplication{Name: lo.ToPtr(name), AppType: appType}
		require.NoError(t, provider.FromImageApplicationProviderSpec(imageSpec))
		require.NoError(t, app.FromContainerApplication(provider))
	case AppTypeHelm:
		provider := HelmApplication{Name: lo.ToPtr(name), AppType: appType}
		require.NoError(t, provider.FromImageApplicationProviderSpec(imageSpec))
		require.NoError(t, app.FromHelmApplication(provider))
	case AppTypeCompose:
		provider := ComposeApplication{Name: lo.ToPtr(name), AppType: appType}
		require.NoError(t, provider.FromImageApplicationProviderSpec(imageSpec))
		require.NoError(t, app.FromComposeApplication(provider))
	case AppTypeQuadlet:
		provider := QuadletApplication{Name: lo.ToPtr(name), AppType: appType}
		require.NoError(t, provider.FromImageApplicationProviderSpec(imageSpec))
		require.NoError(t, app.FromQuadletApplication(provider))
	case AppTypeVm:
		provider := VmApplication{Name: lo.ToPtr(name), AppType: appType}
		require.NoError(t, provider.FromImageApplicationProviderSpec(imageSpec))
		require.NoError(t, app.FromVmApplication(provider))
	default:
		t.Fatalf("unsupported application type %q", appType)
	}
	return app
}

func newTestInlineApplicationWithDeltaImages(t *testing.T, appType AppType) ApplicationProviderSpec {
	t.Helper()

	deltaImages := []ImageDeltaHint{{
		TargetImage:  "quay.io/acme/nested:v1",
		TargetDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DeltaImage:   "quay.io/acme/nested-delta:v1",
	}}
	inlineSpec := InlineApplicationProviderSpec{DeltaImages: &deltaImages}
	switch appType {
	case AppTypeCompose:
		inlineSpec.Inline = []ApplicationContent{{
			Path:    "docker-compose.yaml",
			Content: lo.ToPtr("version: '3'\nservices:\n  app:\n    image: quay.io/acme/app:v1\n"),
		}}
		provider := ComposeApplication{Name: lo.ToPtr("app1"), AppType: appType}
		require.NoError(t, provider.FromInlineApplicationProviderSpec(inlineSpec))
		var app ApplicationProviderSpec
		require.NoError(t, app.FromComposeApplication(provider))
		return app
	case AppTypeQuadlet:
		inlineSpec.Inline = []ApplicationContent{{
			Path:    "app.container",
			Content: lo.ToPtr("[Container]\nImage=quay.io/acme/app:v1\n"),
		}}
		provider := QuadletApplication{Name: lo.ToPtr("app1"), AppType: appType}
		require.NoError(t, provider.FromInlineApplicationProviderSpec(inlineSpec))
		var app ApplicationProviderSpec
		require.NoError(t, app.FromQuadletApplication(provider))
		return app
	case AppTypeVm:
		inlineSpec.Inline = []ApplicationContent{{
			Path:    "vm.yaml",
			Content: lo.ToPtr(validVmYaml("app1")),
		}}
		provider := VmApplication{Name: lo.ToPtr("app1"), AppType: appType}
		require.NoError(t, provider.FromInlineApplicationProviderSpec(inlineSpec))
		var app ApplicationProviderSpec
		require.NoError(t, app.FromVmApplication(provider))
		return app
	default:
		t.Fatalf("unsupported inline application type %q", appType)
		return ApplicationProviderSpec{}
	}
}

func newTestApplication(require *require.Assertions, name string, appImage, volImage string, volumeNames ...string) ApplicationProviderSpec {
	var app ApplicationProviderSpec

	var volumes []ApplicationVolume
	for _, volName := range volumeNames {
		imageVolumeProvider := ImageVolumeProviderSpec{
			Image: ImageVolumeSource{
				Reference:  volImage,
				PullPolicy: lo.ToPtr(PullIfNotPresent),
			},
		}

		volumeProvider := ApplicationVolume{Name: volName}
		require.NoError(volumeProvider.FromImageVolumeProviderSpec(imageVolumeProvider))
		volumes = append(volumes, volumeProvider)
	}

	imageSpec := ImageApplicationProviderSpec{
		Image: appImage,
	}

	composeApp := ComposeApplication{
		Name:    lo.ToPtr(name),
		AppType: AppTypeCompose,
		Volumes: &volumes,
	}
	require.NoError(composeApp.FromImageApplicationProviderSpec(imageSpec))
	require.NoError(app.FromComposeApplication(composeApp))

	return app
}

func newTestApplicationWithVolume(require *require.Assertions, name string, appType AppType, appImage string, volume ApplicationVolume) ApplicationProviderSpec {
	var app ApplicationProviderSpec

	volumes := []ApplicationVolume{volume}

	switch appType {
	case AppTypeContainer:
		imageSpec := ImageApplicationProviderSpec{
			Image: appImage,
		}
		containerApp := ContainerApplication{
			Name:    lo.ToPtr(name),
			AppType: appType,
			Volumes: &volumes,
		}
		require.NoError(containerApp.FromImageApplicationProviderSpec(imageSpec))
		require.NoError(app.FromContainerApplication(containerApp))
	case AppTypeCompose:
		imageSpec := ImageApplicationProviderSpec{
			Image: appImage,
		}
		composeApp := ComposeApplication{
			Name:    lo.ToPtr(name),
			AppType: appType,
			Volumes: &volumes,
		}
		require.NoError(composeApp.FromImageApplicationProviderSpec(imageSpec))
		require.NoError(app.FromComposeApplication(composeApp))
	case AppTypeQuadlet:
		imageSpec := ImageApplicationProviderSpec{
			Image: appImage,
		}
		quadletApp := QuadletApplication{
			Name:    lo.ToPtr(name),
			AppType: appType,
			Volumes: &volumes,
		}
		require.NoError(quadletApp.FromImageApplicationProviderSpec(imageSpec))
		require.NoError(app.FromQuadletApplication(quadletApp))
	default:
		require.FailNow("unsupported app type for volume test helper: %s", appType)
	}

	return app
}

func newTestApplicationWithPortsAndResources(require *require.Assertions, name string, appImage string, ports []string, resources *ApplicationResources) ApplicationProviderSpec {
	var app ApplicationProviderSpec

	var appPorts *[]ApplicationPort
	if len(ports) > 0 {
		appPorts = &ports
	}

	imageSpec := ImageApplicationProviderSpec{
		Image: appImage,
	}
	containerApp := ContainerApplication{
		Name:      lo.ToPtr(name),
		AppType:   AppTypeContainer,
		Ports:     appPorts,
		Resources: resources,
	}
	require.NoError(containerApp.FromImageApplicationProviderSpec(imageSpec))
	require.NoError(app.FromContainerApplication(containerApp))

	return app
}

func TestValidateVolumeAppTypeCompatibility(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name          string
		appType       AppType
		volume        func(t *testing.T) ApplicationVolume
		fleetTemplate bool
		expectErr     bool
		errorSubstr   string
	}{
		{
			name:          "image volume with container app - invalid",
			appType:       AppTypeContainer,
			volume:        func(t *testing.T) ApplicationVolume { return createImageVolume(t, "vol1", "quay.io/test/image:v1") },
			fleetTemplate: false,
			expectErr:     true,
			errorSubstr:   "image application volume provider invalid for app type: container",
		},
		{
			name:          "image volume with compose app - valid",
			appType:       AppTypeCompose,
			volume:        func(t *testing.T) ApplicationVolume { return createImageVolume(t, "vol1", "quay.io/test/image:v1") },
			fleetTemplate: false,
			expectErr:     false,
		},
		{
			name:          "image volume with quadlet app - valid",
			appType:       AppTypeQuadlet,
			volume:        func(t *testing.T) ApplicationVolume { return createImageVolume(t, "vol1", "quay.io/test/image:v1") },
			fleetTemplate: false,
			expectErr:     false,
		},
		{
			name:          "mount volume with container app - valid",
			appType:       AppTypeContainer,
			volume:        func(t *testing.T) ApplicationVolume { return createMountVolume(t, "vol1", "/host:/container") },
			fleetTemplate: false,
			expectErr:     false,
		},
		{
			name:          "mount volume with compose app - invalid",
			appType:       AppTypeCompose,
			volume:        func(t *testing.T) ApplicationVolume { return createMountVolume(t, "vol1", "/host:/container") },
			fleetTemplate: false,
			expectErr:     true,
			errorSubstr:   "mount application volume provider invalid for app type: compose",
		},
		{
			name:          "mount volume with quadlet app - invalid",
			appType:       AppTypeQuadlet,
			volume:        func(t *testing.T) ApplicationVolume { return createMountVolume(t, "vol1", "/host:/container") },
			fleetTemplate: false,
			expectErr:     true,
			errorSubstr:   "mount application volume provider invalid for app type: quadlet",
		},
		{
			name:    "image-mount volume with container app - valid",
			appType: AppTypeContainer,
			volume: func(t *testing.T) ApplicationVolume {
				return createImageMountVolume(t, "vol1", "quay.io/test/image:v1", "/host:/container")
			},
			fleetTemplate: false,
			expectErr:     false,
		},
		{
			name:    "image-mount volume with compose app - invalid",
			appType: AppTypeCompose,
			volume: func(t *testing.T) ApplicationVolume {
				return createImageMountVolume(t, "vol1", "quay.io/test/image:v1", "/host:/container")
			},
			fleetTemplate: false,
			expectErr:     true,
			errorSubstr:   "image mount application volume provider invalid for app type: compose",
		},
		{
			name:    "image-mount volume with quadlet app - invalid",
			appType: AppTypeQuadlet,
			volume: func(t *testing.T) ApplicationVolume {
				return createImageMountVolume(t, "vol1", "quay.io/test/image:v1", "/host:/container")
			},
			fleetTemplate: false,
			expectErr:     true,
			errorSubstr:   "image mount application volume provider invalid for app type: quadlet",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vol := tt.volume(t)
			path := "spec.applications[test].volumes[0]"
			errs := validateVolume(vol, path, tt.fleetTemplate, tt.appType)

			if tt.expectErr {
				require.NotEmpty(errs, "expected errors but got none")
				if tt.errorSubstr != "" {
					found := false
					for _, err := range errs {
						if strings.Contains(err.Error(), tt.errorSubstr) {
							found = true
							break
						}
					}
					require.True(found, "expected error containing %q, got errors: %v", tt.errorSubstr, errs)
				}
			} else {
				require.Empty(errs, "expected no errors but got: %v", errs)
			}
		})
	}
}

func TestValidateVolumeReclaimPolicy(t *testing.T) {
	require := require.New(t)

	t.Run("delete reclaim policy unsupported", func(t *testing.T) {
		vol := createImageVolume(t, "data", "quay.io/test/image:v1")
		policy := ApplicationVolumeReclaimPolicy("Delete")
		vol.ReclaimPolicy = &policy

		errs := validateVolume(vol, "spec.applications[test].volumes[0]", false, AppTypeCompose)
		require.NotEmpty(errs)
		require.Contains(errs[0].Error(), "only \"Retain\" is supported")
	})

	t.Run("invalid reclaim policy value", func(t *testing.T) {
		vol := createImageVolume(t, "data", "quay.io/test/image:v1")
		policy := ApplicationVolumeReclaimPolicy("Recycle")
		vol.ReclaimPolicy = &policy

		errs := validateVolume(vol, "spec.applications[test].volumes[0]", false, AppTypeCompose)
		require.Len(errs, 1)
		require.Contains(errs[0].Error(), "reclaimPolicy")
	})
}

func TestValidateVolumeCatalogItemRef(t *testing.T) {
	tests := []struct {
		name        string
		appType     AppType
		volume      func(t *testing.T) ApplicationVolume
		expectErr   bool
		errorSubstr string
	}{
		{
			name:    "When image volume has catalog item ref it should be valid",
			appType: AppTypeCompose,
			volume: func(t *testing.T) ApplicationVolume {
				return createCatalogRefImageVolume(t, "vol1", "my-catalog", "my-item", "1.0.0")
			},
			expectErr: false,
		},
		{
			name:    "When image-mount volume has catalog item ref it should be valid",
			appType: AppTypeContainer,
			volume: func(t *testing.T) ApplicationVolume {
				return createCatalogRefImageMountVolume(t, "vol1", "my-catalog", "my-item", "1.0.0", "/data:ro")
			},
			expectErr: false,
		},
		{
			name:    "When image volume has both reference and catalog item ref it should be invalid",
			appType: AppTypeCompose,
			volume: func(t *testing.T) ApplicationVolume {
				t.Helper()
				var volume ApplicationVolume
				volume.Name = "vol1"
				err := volume.FromImageVolumeProviderSpec(ImageVolumeProviderSpec{
					Image: ImageVolumeSource{
						Reference: "quay.io/test/image:v1",
						CatalogItemRef: &CatalogItemRefSpec{
							Catalog: "my-catalog",
							Item:    "my-item",
							Version: "1.0.0",
						},
					},
				})
				require.NoError(t, err)
				return volume
			},
			expectErr:   true,
			errorSubstr: "cannot have both reference and catalogItemRef",
		},
		{
			name:    "When image volume has neither reference nor catalog item ref it should be invalid",
			appType: AppTypeCompose,
			volume: func(t *testing.T) ApplicationVolume {
				t.Helper()
				var volume ApplicationVolume
				volume.Name = "vol1"
				err := volume.FromImageVolumeProviderSpec(ImageVolumeProviderSpec{
					Image: ImageVolumeSource{},
				})
				require.NoError(t, err)
				return volume
			},
			expectErr:   true,
			errorSubstr: "must have either reference or catalogItemRef",
		},
		{
			name:    "When catalog item ref has empty fields it should be invalid",
			appType: AppTypeCompose,
			volume: func(t *testing.T) ApplicationVolume {
				return createCatalogRefImageVolume(t, "vol1", "", "my-item", "1.0.0")
			},
			expectErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			vol := tt.volume(t)
			path := "spec.applications[test].volumes[0]"
			errs := validateVolume(vol, path, false, tt.appType)

			if tt.expectErr {
				require.NotEmpty(errs, "expected errors but got none")
				if tt.errorSubstr != "" {
					found := false
					for _, err := range errs {
						if strings.Contains(err.Error(), tt.errorSubstr) {
							found = true
							break
						}
					}
					require.True(found, "expected error containing %q, got errors: %v", tt.errorSubstr, errs)
				}
			} else {
				require.Empty(errs, "expected no errors but got: %v", errs)
			}
		})
	}
}

func TestValidateResourceMonitor(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name      string
		resources []ResourceMonitor
		wantErrs  []error
	}{
		{
			name: "valid unique monitor types",
			resources: []ResourceMonitor{
				createCPUMonitor(t),
				createDiskMonitor(t),
				createMemoryMonitor(t),
			},
			wantErrs: nil,
		},
		{
			name: "duplicate CPU monitor types",
			resources: []ResourceMonitor{
				createCPUMonitor(t),
				createCPUMonitor(t),
			},
			wantErrs: []error{ErrDuplicateMonitorType},
		},
		{
			name: "duplicate Disk monitor types",
			resources: []ResourceMonitor{
				createDiskMonitor(t),
				createDiskMonitor(t),
			},
			wantErrs: []error{ErrDuplicateMonitorType},
		},
		{
			name: "duplicate Memory monitor types",
			resources: []ResourceMonitor{
				createMemoryMonitor(t),
				createMemoryMonitor(t),
			},
			wantErrs: []error{ErrDuplicateMonitorType},
		},
		{
			name: "multiple duplicates",
			resources: []ResourceMonitor{
				createCPUMonitor(t),
				createCPUMonitor(t),
				createDiskMonitor(t),
				createDiskMonitor(t),
			},
			wantErrs: []error{ErrDuplicateMonitorType, ErrDuplicateMonitorType},
		},
		{
			name:      "empty resources array",
			resources: []ResourceMonitor{},
			wantErrs:  nil,
		},
		{
			name: "single monitor type",
			resources: []ResourceMonitor{
				createCPUMonitor(t),
			},
			wantErrs: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validateResourceMonitor(tt.resources)
			if len(tt.wantErrs) > 0 {
				require.Len(errs, len(tt.wantErrs), "expected %d errors but got %d", len(tt.wantErrs), len(errs))
				for i, wantErr := range tt.wantErrs {
					require.ErrorIs(errs[i], wantErr, "expected error at index %d to be %v, got: %v", i, wantErr, errs[i])
				}
			} else {
				require.Empty(errs, "expected no errors but got: %v", errs)
			}
		})
	}
}

func TestResourceMonitorValidate_CPUPathField(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name     string
		monitor  ResourceMonitor
		wantErrs []error
	}{
		{
			name:     "valid CPU monitor without path",
			monitor:  createCPUMonitor(t),
			wantErrs: nil,
		},
		{
			name:     "invalid CPU monitor with path field",
			monitor:  createCPUMonitorWithPath(t),
			wantErrs: []error{ErrInvalidCPUMonitorField},
		},
		{
			name:     "valid Disk monitor with path",
			monitor:  createDiskMonitor(t),
			wantErrs: nil,
		},
		{
			name:     "valid Memory monitor without path",
			monitor:  createMemoryMonitor(t),
			wantErrs: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.monitor.Validate()
			if len(tt.wantErrs) > 0 {
				require.Len(errs, len(tt.wantErrs), "expected %d errors but got %d", len(tt.wantErrs), len(errs))
				for i, wantErr := range tt.wantErrs {
					require.ErrorIs(errs[i], wantErr, "expected error at index %d to be %v, got: %v", i, wantErr, errs[i])
				}
			} else {
				require.Empty(errs, "expected no errors but got: %v", errs)
			}
		})
	}
}

func TestDeviceSpecValidate_ResourceMonitors(t *testing.T) {
	require := require.New(t)
	tests := []struct {
		name         string
		resources    *[]ResourceMonitor
		wantErrs     []error
		errorStrings []string
	}{
		{
			name:      "valid mixed monitors",
			resources: &[]ResourceMonitor{createCPUMonitor(t), createDiskMonitor(t)},
			wantErrs:  nil,
		},
		{
			name:         "duplicate monitors in DeviceSpec",
			resources:    &[]ResourceMonitor{createCPUMonitor(t), createCPUMonitor(t)},
			errorStrings: []string{"duplicate monitorType in resources: CPU"},
		},
		{
			name:         "CPU monitor with invalid path field",
			resources:    &[]ResourceMonitor{createCPUMonitorWithPath(t)},
			errorStrings: []string{"CPU monitors cannot have a path field"},
		},
		{
			name: "combination of duplicate and invalid path",
			resources: &[]ResourceMonitor{
				createCPUMonitorWithPath(t),
				createCPUMonitorWithPath(t),
			},
			errorStrings: []string{"CPU monitors cannot have a path field", "CPU monitors cannot have a path field", "duplicate monitorType in resources: CPU"},
		},
		{
			name:      "nil resources",
			resources: nil,
			wantErrs:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := DeviceSpec{
				Resources: tt.resources,
			}
			errs := spec.Validate(false)

			if len(tt.wantErrs) > 0 {
				require.Len(errs, len(tt.wantErrs), "expected %d errors but got %d", len(tt.wantErrs), len(errs))
				for i, wantErr := range tt.wantErrs {
					require.ErrorIs(errs[i], wantErr, "expected error at index %d to be %v, got: %v", i, wantErr, errs[i])
				}
			} else if len(tt.errorStrings) > 0 {
				require.Len(errs, len(tt.errorStrings), "expected %d errors but got %d", len(tt.errorStrings), len(errs))
				for i, errStr := range tt.errorStrings {
					require.Contains(errs[i].Error(), errStr, "expected error at index %d to contain %q, got: %v", i, errStr, errs[i])
				}
			} else {
				require.Empty(errs, "expected no errors but got: %v", errs)
			}
		})
	}
}

// Helper functions to create test ResourceMonitor instances

func createCPUMonitor(t *testing.T) ResourceMonitor {
	var monitor ResourceMonitor
	err := monitor.FromCpuResourceMonitorSpec(CpuResourceMonitorSpec{
		MonitorType:      "CPU",
		SamplingInterval: "30s",
		AlertRules: []ResourceAlertRule{
			{
				Severity:    ResourceAlertSeverityTypeWarning,
				Percentage:  75,
				Duration:    "5m",
				Description: "CPU usage above 75%",
			},
		},
	})
	if err != nil {
		t.Fatalf("Failed to create CPU monitor: %v", err)
	}
	return monitor
}

func createCPUMonitorWithPath(t *testing.T) ResourceMonitor {
	// We need to create a ResourceMonitor with path field manually
	// since FromCpuResourceMonitorSpec doesn't accept path field
	cpuSpec := CpuResourceMonitorSpec{
		MonitorType:      "CPU",
		SamplingInterval: "30s",
		AlertRules: []ResourceAlertRule{
			{
				Severity:    ResourceAlertSeverityTypeWarning,
				Percentage:  75,
				Duration:    "5m",
				Description: "CPU usage above 75%",
			},
		},
	}

	// Create monitor first without path
	var monitor ResourceMonitor
	err := monitor.FromCpuResourceMonitorSpec(cpuSpec)
	if err != nil {
		t.Fatalf("Failed to create CPU monitor: %v", err)
	}

	// Now manually inject the path field into the raw JSON
	// This simulates what would happen if someone manually included a path field
	rawWithPath := `{
		"monitorType": "CPU",
		"samplingInterval": "30s", 
		"path": "/invalid/path/for/cpu",
		"alertRules": [
			{
				"severity": "Warning",
				"percentage": 75,
				"duration": "5m",
				"description": "CPU usage above 75%"
			}
		]
	}`
	monitor.union = []byte(rawWithPath)

	return monitor
}

func createDiskMonitor(t *testing.T) ResourceMonitor {
	var monitor ResourceMonitor
	err := monitor.FromDiskResourceMonitorSpec(DiskResourceMonitorSpec{
		MonitorType:      "Disk",
		Path:             "/var/data",
		SamplingInterval: "30s",
		AlertRules: []ResourceAlertRule{
			{
				Severity:    ResourceAlertSeverityTypeCritical,
				Percentage:  90,
				Duration:    "3m",
				Description: "Disk usage above 90%",
			},
		},
	})
	if err != nil {
		t.Fatalf("Failed to create Disk monitor: %v", err)
	}
	return monitor
}

func createMemoryMonitor(t *testing.T) ResourceMonitor {
	var monitor ResourceMonitor
	err := monitor.FromMemoryResourceMonitorSpec(MemoryResourceMonitorSpec{
		MonitorType:      "Memory",
		SamplingInterval: "30s",
		AlertRules: []ResourceAlertRule{
			{
				Severity:    ResourceAlertSeverityTypeInfo,
				Percentage:  80,
				Duration:    "10m",
				Description: "Memory usage above 80%",
			},
		},
	})
	if err != nil {
		t.Fatalf("Failed to create Memory monitor: %v", err)
	}
	return monitor
}

func createImageVolume(t *testing.T, name, imageRef string) ApplicationVolume {
	var volume ApplicationVolume
	volume.Name = name
	imageVolumeProvider := ImageVolumeProviderSpec{
		Image: ImageVolumeSource{
			Reference:  imageRef,
			PullPolicy: lo.ToPtr(PullIfNotPresent),
		},
	}
	err := volume.FromImageVolumeProviderSpec(imageVolumeProvider)
	if err != nil {
		t.Fatalf("Failed to create image volume: %v", err)
	}
	return volume
}

func createMountVolume(t *testing.T, name, path string) ApplicationVolume {
	var volume ApplicationVolume
	volume.Name = name
	mountVolumeProvider := MountVolumeProviderSpec{
		Mount: VolumeMount{
			Path: path,
		},
	}
	err := volume.FromMountVolumeProviderSpec(mountVolumeProvider)
	if err != nil {
		t.Fatalf("Failed to create mount volume: %v", err)
	}
	return volume
}

func createImageMountVolume(t *testing.T, name, imageRef, path string) ApplicationVolume {
	var volume ApplicationVolume
	volume.Name = name
	imageMountVolumeProvider := ImageMountVolumeProviderSpec{
		Image: ImageVolumeSource{
			Reference:  imageRef,
			PullPolicy: lo.ToPtr(PullIfNotPresent),
		},
		Mount: VolumeMount{
			Path: path,
		},
	}
	err := volume.FromImageMountVolumeProviderSpec(imageMountVolumeProvider)
	if err != nil {
		t.Fatalf("Failed to create image-mount volume: %v", err)
	}
	return volume
}

func createCatalogRefImageVolume(t *testing.T, name, catalog, item, version string) ApplicationVolume {
	t.Helper()
	var volume ApplicationVolume
	volume.Name = name
	err := volume.FromImageVolumeProviderSpec(ImageVolumeProviderSpec{
		Image: ImageVolumeSource{
			CatalogItemRef: &CatalogItemRefSpec{
				Catalog: catalog,
				Item:    item,
				Version: version,
			},
			PullPolicy: lo.ToPtr(PullIfNotPresent),
		},
	})
	if err != nil {
		t.Fatalf("Failed to create catalog ref image volume: %v", err)
	}
	return volume
}

func createCatalogRefImageMountVolume(t *testing.T, name, catalog, item, version, path string) ApplicationVolume {
	t.Helper()
	var volume ApplicationVolume
	volume.Name = name
	err := volume.FromImageMountVolumeProviderSpec(ImageMountVolumeProviderSpec{
		Image: ImageVolumeSource{
			CatalogItemRef: &CatalogItemRefSpec{
				Catalog: catalog,
				Item:    item,
				Version: version,
			},
			PullPolicy: lo.ToPtr(PullIfNotPresent),
		},
		Mount: VolumeMount{
			Path: path,
		},
	})
	if err != nil {
		t.Fatalf("Failed to create catalog ref image-mount volume: %v", err)
	}
	return volume
}

func TestValidateApplicationContentQuadlet(t *testing.T) {
	require := require.New(t)

	tests := []struct {
		name          string
		content       string
		path          string
		fleetTemplate bool
		wantErrCount  int
		wantErrSubstr string
	}{
		{
			name: "valid container quadlet with OCI image",
			content: `[Container]
Image=quay.io/podman/hello:latest
PublishPort=8080:80`,
			path:         "test.container",
			wantErrCount: 0,
		},
		{
			name: "valid container quadlet with .image reference",
			content: `[Container]
Image=my-app.image
PublishPort=8080:80`,
			path:         "test.container",
			wantErrCount: 0,
		},
		{
			name: "valid volume quadlet",
			content: `[Volume]
Image=quay.io/containers/volume:latest`,
			path:         "test.volume",
			wantErrCount: 0,
		},
		{
			name: "valid image quadlet",
			content: `[Image]
Image=quay.io/fedora/fedora:latest`,
			path:         "test.image",
			wantErrCount: 0,
		},
		{
			name: "valid network quadlet",
			content: `[Network]
Subnet=10.0.0.0/24`,
			path:         "test.network",
			wantErrCount: 0,
		},
		{
			name: "valid pod quadlet",
			content: `[Pod]
PodName=my-pod`,
			path:         "test.pod",
			wantErrCount: 0,
		},
		{
			name: "invalid quadlet - parsing error (bad INI)",
			content: `[Container
Image=test`,
			path:          "test.container",
			wantErrCount:  1,
			wantErrSubstr: "parse quadlet spec",
		},
		{
			name: "invalid quadlet - .build reference",
			content: `[Container]
Image=my-app.build`,
			path:          "test.container",
			wantErrCount:  1,
			wantErrSubstr: ".build quadlet types are unsupported",
		},
		{
			name: "invalid quadlet - short OCI reference",
			content: `[Container]
Image=nginx:latest`,
			path:          "test.container",
			wantErrCount:  1,
			wantErrSubstr: "container.image",
		},
		{
			name: "invalid quadlet - image type missing Image key",
			content: `[Image]
Label=test`,
			wantErrCount:  1,
			path:          "test.image",
			wantErrSubstr: ".image quadlet must have an Image key",
		},
		{
			name: "invalid quadlet - unsupported Build type",
			content: `[Build]
ContextDir=/tmp/build`,
			path:          "test.build",
			wantErrCount:  1,
			wantErrSubstr: "parse quadlet spec",
		},
		{
			name: "non-quadlet systemd file",
			content: `[Service]
Type=simple
ExecStart=/usr/bin/myapp`,
			path:          "test.container",
			wantErrCount:  1,
			wantErrSubstr: "non quadlet type",
		},
		{
			name:         "non-quadlet config file",
			content:      `{"key": "val"}`,
			path:         "conf.json",
			wantErrCount: 0,
		},
		{
			name: "valid container quadlet with templated image tag - fleet template enabled",
			content: `[Container]
Image=quay.io/flightctl-tests/alpine:{{ .metadata.labels.version }}
PublishPort=8080:80`,
			path:          "test.container",
			fleetTemplate: true,
			wantErrCount:  0,
		},
		{
			name: "invalid container quadlet with templated image tag - fleet template disabled",
			content: `[Container]
Image=quay.io/flightctl-tests/alpine:{{ .metadata.labels.version }}
PublishPort=8080:80`,
			path:          "test.container",
			fleetTemplate: false,
			wantErrCount:  1,
			wantErrSubstr: "container.image",
		},
		{
			name: "valid image quadlet with templated tag - fleet template enabled",
			content: `[Image]
Image=quay.io/fedora/fedora:{{ .metadata.labels.fedora_version }}`,
			path:          "test.image",
			fleetTemplate: true,
			wantErrCount:  0,
		},
		{
			name: "invalid image quadlet with templated tag - fleet template disabled",
			content: `[Image]
Image=quay.io/fedora/fedora:{{ .metadata.labels.fedora_version }}`,
			path:          "test.image",
			fleetTemplate: false,
			wantErrCount:  1,
			wantErrSubstr: "image.image",
		},
		{
			name: "valid volume quadlet with templated image - fleet template enabled",
			content: `[Volume]
Image=quay.io/containers/volume:{{ .metadata.labels.vol_version }}`,
			path:          "test.volume",
			fleetTemplate: true,
			wantErrCount:  0,
		},
		{
			name: "invalid template expression - bad field access",
			content: `[Container]
Image=quay.io/flightctl-tests/alpine:{{ .metadata.annotations.key }}
PublishPort=8080:80`,
			path:          "test.container",
			fleetTemplate: true,
			wantErrCount:  1,
			wantErrSubstr: "annotations",
		},
		{
			name: "valid template with upper function",
			content: `[Container]
Image=quay.io/flightctl-tests/alpine:{{ upper .metadata.labels.version }}
PublishPort=8080:80`,
			path:          "test.container",
			fleetTemplate: true,
			wantErrCount:  0,
		},
		{
			name: "valid template with lower function",
			content: `[Container]
Image=quay.io/flightctl-tests/alpine:{{ lower .metadata.labels.version }}
PublishPort=8080:80`,
			path:          "test.container",
			fleetTemplate: true,
			wantErrCount:  0,
		},
		{
			name: "invalid template with unsupported function",
			content: `[Container]
Image=quay.io/flightctl-tests/alpine:{{ badfunction .metadata.labels.version }}
PublishPort=8080:80`,
			path:          "test.container",
			fleetTemplate: true,
			wantErrCount:  1,
			wantErrSubstr: "badfunction",
		},
		{
			name: "valid kube quadlet",
			content: `[Kube]
Yaml=pod.yaml`,
			path:         "my-vm.kube",
			wantErrCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := []byte(tt.content)
			validator := quadletValidator{quadlets: make(map[string]*common.QuadletReferences)}
			errs := validator.ValidateContents(tt.path, content, tt.fleetTemplate)

			require.Len(errs, tt.wantErrCount, "expected %d errors, got %d: %v", tt.wantErrCount, len(errs), errs)
			if tt.wantErrSubstr != "" && len(errs) > 0 {
				require.Contains(errs[0].Error(), tt.wantErrSubstr)
			}
		})
	}
}

func TestValidateQuadletApplication_KubeYamlValidation(t *testing.T) {
	t.Parallel()

	validPodYAML := "apiVersion: v1\nkind: Pod\nmetadata:\n  name: my-vm\n"
	validKubeUnit := "[Kube]\nYaml=pod.yaml\n"

	newQuadletInlineApp := func(t *testing.T, files map[string]string) ApplicationProviderSpec {
		t.Helper()
		contents := make([]ApplicationContent, 0, len(files))
		for path, content := range files {
			c := content
			contents = append(contents, ApplicationContent{Path: path, Content: &c})
		}
		inlineSpec := InlineApplicationProviderSpec{Inline: contents}
		app := QuadletApplication{AppType: AppTypeQuadlet, Name: lo.ToPtr("my-vm")}
		require.NoError(t, app.FromInlineApplicationProviderSpec(inlineSpec))
		var spec ApplicationProviderSpec
		require.NoError(t, spec.FromQuadletApplication(app))
		return spec
	}

	tests := []struct {
		name     string
		files    map[string]string
		wantErrs []string
		wantPass bool
	}{
		{
			name: "When .kube has Yaml=pod.yaml and pod.yaml is a valid Pod manifest it should be valid",
			files: map[string]string{
				"my-vm.kube": validKubeUnit,
				"pod.yaml":   validPodYAML,
			},
			wantPass: true,
		},
		{
			name: "When .kube has Yaml=pod.yaml but pod.yaml is absent it should fail",
			files: map[string]string{
				"my-vm.kube": validKubeUnit,
			},
			wantErrs: []string{"pod.yaml", "not present in the inline set"},
		},
		{
			name: "When .kube has Yaml=pod.yaml but pod.yaml has kind Deployment it should fail",
			files: map[string]string{
				"my-vm.kube": validKubeUnit,
				"pod.yaml":   "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: my-vm\n",
			},
			wantErrs: []string{"kind must be \"Pod\""},
		},
		{
			name: "When .kube has no Yaml= directive it should be valid (no target to check)",
			files: map[string]string{
				"my-vm.kube": "[Kube]\n",
			},
			wantPass: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := newQuadletInlineApp(t, tc.files)
			errs := validateQuadletApplication(spec, "my-vm", false)

			if tc.wantPass {
				assert.Empty(t, errs, "expected no errors but got: %v", errs)
				return
			}
			require.NotEmpty(t, errs)
			allErrText := ""
			for _, e := range errs {
				allErrText += e.Error() + "\n"
			}
			for _, substr := range tc.wantErrs {
				assert.Contains(t, allErrText, substr)
			}
		})
	}
}

// contextWithSuperAdmin creates a context with a super admin mapped identity
func contextWithSuperAdmin(ctx context.Context) context.Context {
	mappedIdentity := identity.NewMappedIdentity("admin", "admin-uid", nil, nil, true, nil)
	return context.WithValue(ctx, consts.MappedIdentityCtxKey, mappedIdentity)
}

func TestAuthStaticRoleAssignment_Validate(t *testing.T) {
	require := require.New(t)
	baseCtx := context.Background()
	superAdminCtx := contextWithSuperAdmin(baseCtx)

	tests := []struct {
		name       string
		ctx        context.Context
		assignment AuthStaticRoleAssignment
		wantErrs   int
		errSubstrs []string
	}{
		{
			name: "empty roles list",
			ctx:  baseCtx,
			assignment: AuthStaticRoleAssignment{
				Type:  AuthStaticRoleAssignmentTypeStatic,
				Roles: []string{},
			},
			wantErrs:   1,
			errSubstrs: []string{"at least one role is required"},
		},
		{
			name: "invalid custom role",
			ctx:  superAdminCtx,
			assignment: AuthStaticRoleAssignment{
				Type:  AuthStaticRoleAssignmentTypeStatic,
				Roles: []string{ExternalRoleAdmin, ExternalRoleViewer, "custom-role"},
			},
			wantErrs:   1,
			errSubstrs: []string{"is not a valid role"},
		},
		{
			name: "valid known roles",
			ctx:  superAdminCtx,
			assignment: AuthStaticRoleAssignment{
				Type:  AuthStaticRoleAssignmentTypeStatic,
				Roles: []string{ExternalRoleAdmin, ExternalRoleViewer, ExternalRoleOperator},
			},
			wantErrs: 0,
		},
		{
			name: "invalid role",
			ctx:  superAdminCtx,
			assignment: AuthStaticRoleAssignment{
				Type:  AuthStaticRoleAssignmentTypeStatic,
				Roles: []string{ExternalRoleAdmin, "invalid-role"},
			},
			wantErrs:   1,
			errSubstrs: []string{"is not a valid role"},
		},
		{
			name: "empty role string",
			ctx:  superAdminCtx,
			assignment: AuthStaticRoleAssignment{
				Type:  AuthStaticRoleAssignmentTypeStatic,
				Roles: []string{ExternalRoleAdmin, ""},
			},
			wantErrs:   2,
			errSubstrs: []string{"cannot be empty", "is not a valid role"},
		},
		{
			name: "all known external roles",
			ctx:  superAdminCtx,
			assignment: AuthStaticRoleAssignment{
				Type:  AuthStaticRoleAssignmentTypeStatic,
				Roles: []string{ExternalRoleAdmin, ExternalRoleOrgAdmin, ExternalRoleOperator, ExternalRoleViewer, ExternalRoleInstaller},
			},
			wantErrs: 0,
		},
		{
			name: "multiple invalid roles",
			ctx:  baseCtx,
			assignment: AuthStaticRoleAssignment{
				Type:  AuthStaticRoleAssignmentTypeStatic,
				Roles: []string{"invalid-role-1", "invalid-role-2"},
			},
			wantErrs:   2,
			errSubstrs: []string{"is not a valid role", "is not a valid role"},
		},
		{
			name: "mix of valid and invalid roles",
			ctx:  superAdminCtx,
			assignment: AuthStaticRoleAssignment{
				Type:  AuthStaticRoleAssignmentTypeStatic,
				Roles: []string{ExternalRoleAdmin, "invalid-role", ExternalRoleViewer},
			},
			wantErrs:   1,
			errSubstrs: []string{"is not a valid role"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.assignment.Validate(tt.ctx)
			require.Len(errs, tt.wantErrs, "expected %d errors, got %d: %v", tt.wantErrs, len(errs), errs)

			if len(tt.errSubstrs) > 0 {
				require.Equal(len(tt.errSubstrs), len(errs), "number of error substrings (%d) must match number of actual errors (%d)", len(tt.errSubstrs), len(errs))
				for i, substr := range tt.errSubstrs {
					if i < len(errs) {
						require.Contains(errs[i].Error(), substr, "error at index %d should contain %q", i, substr)
					}
				}
			}
		})
	}
}

func TestInlineConfigProviderSpec_Validate_ForbiddenPaths(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"reject /var/lib/flightctl", "/var/lib/flightctl/data.txt", true},
		{"reject /usr/lib/flightctl", "/usr/lib/flightctl/binary", true},
		{"reject /etc/flightctl/certs", "/etc/flightctl/certs/ca.crt", true},
		{"reject /etc/flightctl/config.yaml", "/etc/flightctl/config.yaml", true},
		{"allow /etc/myapp", "/etc/myapp/config.txt", false},
		{"allow /etc/flightctl custom", "/etc/flightctl/custom.txt", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := InlineConfigProviderSpec{
				Name:   "test-config",
				Inline: []FileSpec{{Path: tt.path, Content: "test", Mode: lo.ToPtr(0644)}},
			}

			errs := spec.Validate(false)

			if tt.wantErr {
				require.NotEmpty(t, errs)
			} else {
				require.Empty(t, errs)
			}
		})
	}
}

func TestHttpConfigProviderSpec_Validate_ForbiddenPaths(t *testing.T) {
	tests := []struct {
		name     string
		filePath string
		wantErr  bool
	}{
		{"reject /var/lib/flightctl", "/var/lib/flightctl/data.txt", true},
		{"reject /etc/flightctl/certs", "/etc/flightctl/certs/key.pem", true},
		{"allow /etc/myapp", "/etc/myapp/config.yaml", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := HttpConfigProviderSpec{
				Name: "test-http-config",
				HttpRef: struct {
					FilePath   string  `json:"filePath"`
					Repository string  `json:"repository"`
					Suffix     *string `json:"suffix,omitempty"`
				}{
					FilePath:   tt.filePath,
					Repository: "test-repo",
				},
			}

			errs := spec.Validate(false)

			if tt.wantErr {
				require.NotEmpty(t, errs)
			} else {
				require.Empty(t, errs)
			}
		})
	}
}

func TestKubernetesSecretProviderSpec_Validate_ForbiddenPaths(t *testing.T) {
	tests := []struct {
		name      string
		mountPath string
		wantErr   bool
	}{
		{"reject /etc/flightctl/certs", "/etc/flightctl/certs", true},
		{"reject /var/lib/flightctl", "/var/lib/flightctl/data", true},
		{"allow /etc/myapp", "/etc/myapp/secrets", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := KubernetesSecretProviderSpec{
				Name: "test-k8s-config",
				SecretRef: struct {
					Group     string   `json:"group,omitempty"`
					MountPath string   `json:"mountPath"`
					Name      string   `json:"name"`
					Namespace string   `json:"namespace"`
					User      Username `json:"user,omitempty"`
				}{
					MountPath: tt.mountPath,
					Name:      "test-secret",
					Namespace: "default",
				},
			}

			errs := spec.Validate(false)

			if tt.wantErr {
				require.NotEmpty(t, errs)
			} else {
				require.Empty(t, errs)
			}
		})
	}
}

func newOciAuth(username, password string) *OciAuth {
	auth := &OciAuth{}
	_ = auth.FromDockerAuth(DockerAuth{
		Username: username,
		Password: password,
	})
	return auth
}

func TestRepository_Validate_OciRepoSpec(t *testing.T) {
	tests := []struct {
		name    string
		spec    OciRepoSpec
		wantErr bool
		errMsg  string
	}{
		{
			name: "valid OCI repo with credentials",
			spec: OciRepoSpec{
				Registry: "quay.io",
				Type:     "oci",
				OciAuth:  newOciAuth("myuser", "mypassword"),
			},
			wantErr: false,
		},
		{
			name: "valid OCI repo without credentials (public registry)",
			spec: OciRepoSpec{
				Registry: "registry.redhat.io",
				Type:     "oci",
			},
			wantErr: false,
		},
		{
			name: "invalid - empty URL",
			spec: OciRepoSpec{
				Registry: "",
				Type:     "oci",
			},
			wantErr: true,
			errMsg:  "spec.registry",
		},
		{
			name: "invalid - empty username in auth",
			spec: OciRepoSpec{
				Registry: "quay.io",
				Type:     "oci",
				OciAuth:  newOciAuth("", "mypassword"),
			},
			wantErr: true,
			errMsg:  "spec.ociAuth.username",
		},
		{
			name: "invalid - empty password in auth",
			spec: OciRepoSpec{
				Registry: "quay.io",
				Type:     "oci",
				OciAuth:  newOciAuth("myuser", ""),
			},
			wantErr: true,
			errMsg:  "spec.ociAuth.password",
		},
		{
			name: "When repository and namespace are both set it should reject",
			spec: OciRepoSpec{
				Registry:   "my-registry.com",
				Type:       "oci",
				Repository: lo.ToPtr("my-org/diffs"),
				Namespace:  lo.ToPtr("my-org"),
			},
			wantErr: true,
			errMsg:  "mutually exclusive",
		},
		{
			name: "When only repository is set it should accept",
			spec: OciRepoSpec{
				Registry:   "my-registry.com",
				Type:       "oci",
				Repository: lo.ToPtr("my-org/diffs"),
			},
			wantErr: false,
		},
		{
			name: "When only namespace is set it should accept",
			spec: OciRepoSpec{
				Registry:  "my-registry.com",
				Type:      "oci",
				Namespace: lo.ToPtr("my-org"),
			},
			wantErr: false,
		},
		{
			name: "When deltaStorageTarget is true without accessMode it should reject",
			spec: OciRepoSpec{
				Registry:           "my-registry.com",
				Type:               "oci",
				Repository:         lo.ToPtr("my-org/diffs"),
				DeltaStorageTarget: lo.ToPtr(true),
			},
			wantErr: true,
			errMsg:  "ReadWrite",
		},
		{
			name: "When deltaStorageTarget is true with Read accessMode it should reject",
			spec: OciRepoSpec{
				Registry:           "my-registry.com",
				Type:               "oci",
				Repository:         lo.ToPtr("my-org/diffs"),
				DeltaStorageTarget: lo.ToPtr(true),
				AccessMode:         lo.ToPtr(Read),
			},
			wantErr: true,
			errMsg:  "ReadWrite",
		},
		{
			name: "When deltaStorageTarget is true with ReadWrite it should accept",
			spec: OciRepoSpec{
				Registry:           "my-registry.com",
				Type:               "oci",
				Repository:         lo.ToPtr("my-org/diffs"),
				DeltaStorageTarget: lo.ToPtr(true),
				AccessMode:         lo.ToPtr(ReadWrite),
			},
			wantErr: false,
		},
		{
			name: "When repository is empty and namespace is set it should accept",
			spec: OciRepoSpec{
				Registry:   "my-registry.com",
				Type:       "oci",
				Repository: lo.ToPtr(""),
				Namespace:  lo.ToPtr("my-org"),
			},
			wantErr: false,
		},
		{
			name: "When repository contains a tag it should reject",
			spec: OciRepoSpec{
				Registry:   "my-registry.com",
				Type:       "oci",
				Repository: lo.ToPtr("my-org/diffs:latest"),
			},
			wantErr: true,
			errMsg:  "spec.repository",
		},
		{
			name: "When namespace contains a digest it should reject",
			spec: OciRepoSpec{
				Registry:  "my-registry.com",
				Type:      "oci",
				Namespace: lo.ToPtr("my-org@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"),
			},
			wantErr: true,
			errMsg:  "spec.namespace",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoSpec := RepositorySpec{}
			err := repoSpec.FromOciRepoSpec(tt.spec)
			require.NoError(t, err)

			repo := Repository{
				ApiVersion: "v1beta1",
				Kind:       "Repository",
				Metadata: ObjectMeta{
					Name: lo.ToPtr("test-oci-repo"),
				},
				Spec: repoSpec,
			}

			errs := repo.Validate()

			if tt.wantErr {
				require.NotEmpty(t, errs, "expected validation error")
				if tt.errMsg != "" {
					found := false
					for _, e := range errs {
						if strings.Contains(e.Error(), tt.errMsg) {
							found = true
							break
						}
					}
					require.True(t, found, "expected error containing %q, got %v", tt.errMsg, errs)
				}
			} else {
				require.Empty(t, errs, "unexpected validation errors: %v", errs)
			}
		})
	}
}

func TestRepository_Validate_BaseImages(t *testing.T) {
	makeBaseImage := func(imageName string, tags ...string) BaseImageEntry {
		return BaseImageEntry{ImageName: imageName, Tags: tags}
	}

	tests := []struct {
		name    string
		images  []BaseImageEntry
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid - single base image",
			images:  []BaseImageEntry{makeBaseImage("centos-bootc/centos-bootc", "stream9")},
			wantErr: false,
		},
		{
			name: "valid - multiple base images with unique image names",
			images: []BaseImageEntry{
				makeBaseImage("centos-bootc/centos-bootc", "stream9"),
				makeBaseImage("rhel/rhel-bootc", "9.4"),
			},
			wantErr: false,
		},
		{
			name: "invalid - duplicate imageName across entries",
			images: []BaseImageEntry{
				makeBaseImage("centos-bootc/centos-bootc", "stream9"),
				makeBaseImage("centos-bootc/centos-bootc", "stream10"),
			},
			wantErr: true,
			errMsg:  "spec.baseImages[1].imageName: duplicate imageName",
		},
		{
			name: "invalid - triplicate imageName: second and third are both flagged",
			images: []BaseImageEntry{
				makeBaseImage("my-org/my-image", "v1"),
				makeBaseImage("my-org/my-image", "v2"),
				makeBaseImage("my-org/my-image", "v3"),
			},
			wantErr: true,
			errMsg:  "spec.baseImages[1].imageName: duplicate imageName",
		},
		{
			name: "invalid - duplicate tags within an entry",
			images: []BaseImageEntry{
				makeBaseImage("centos-bootc/centos-bootc", "stream9", "stream9"),
			},
			wantErr: true,
			errMsg:  `spec.baseImages[0].tags[1]: duplicate tag "stream9"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoSpec := RepositorySpec{}
			err := repoSpec.FromOciRepoSpec(OciRepoSpec{
				Registry:   "quay.io",
				Type:       "oci",
				BaseImages: &tt.images,
			})
			require.NoError(t, err)

			repo := Repository{
				ApiVersion: "v1beta1",
				Kind:       "Repository",
				Metadata: ObjectMeta{
					Name: lo.ToPtr("test-oci-repo"),
				},
				Spec: repoSpec,
			}

			errs := repo.Validate()

			if tt.wantErr {
				require.NotEmpty(t, errs, "expected validation error")
				if tt.errMsg != "" {
					found := false
					for _, e := range errs {
						if strings.Contains(e.Error(), tt.errMsg) {
							found = true
							break
						}
					}
					require.True(t, found, "expected error containing %q, got %v", tt.errMsg, errs)
				}
			} else {
				require.Empty(t, errs, "unexpected validation errors: %v", errs)
			}
		})
	}
}

func TestRepository_Validate_BackwardCompatibility(t *testing.T) {
	// Ensure existing git repository specs still work
	t.Run("GitRepoSpec without auth works", func(t *testing.T) {
		repoSpec := RepositorySpec{}
		err := repoSpec.FromGitRepoSpec(GitRepoSpec{
			Url:  "https://github.com/example/repo.git",
			Type: GitRepoSpecTypeGit,
		})
		require.NoError(t, err)

		repo := Repository{
			ApiVersion: "v1beta1",
			Kind:       "Repository",
			Metadata: ObjectMeta{
				Name: lo.ToPtr("test-git-repo"),
			},
			Spec: repoSpec,
		}

		errs := repo.Validate()
		require.Empty(t, errs, "GitRepoSpec should validate successfully")
	})

	t.Run("GitRepoSpec with httpConfig works", func(t *testing.T) {
		repoSpec := RepositorySpec{}
		err := repoSpec.FromGitRepoSpec(GitRepoSpec{
			Url:  "https://github.com/example/repo.git",
			Type: GitRepoSpecTypeGit,
			HttpConfig: &HttpConfig{
				Username: lo.ToPtr("user"),
				Password: lo.ToPtr("pass"),
			},
		})
		require.NoError(t, err)

		repo := Repository{
			ApiVersion: "v1beta1",
			Kind:       "Repository",
			Metadata: ObjectMeta{
				Name: lo.ToPtr("test-git-http-repo"),
			},
			Spec: repoSpec,
		}

		errs := repo.Validate()
		require.Empty(t, errs, "GitRepoSpec with httpConfig should validate successfully")
	})

	t.Run("GitRepoSpec with sshConfig works", func(t *testing.T) {
		repoSpec := RepositorySpec{}
		err := repoSpec.FromGitRepoSpec(GitRepoSpec{
			Url:  "git@github.com:example/repo.git",
			Type: GitRepoSpecTypeGit,
			SshConfig: &SshConfig{
				SshPrivateKey: lo.ToPtr("UExBQ0VIT0xERVJfUFJJVkFURV9LRVlfREFUQQ=="),
			},
		})
		require.NoError(t, err)

		repo := Repository{
			ApiVersion: "v1beta1",
			Kind:       "Repository",
			Metadata: ObjectMeta{
				Name: lo.ToPtr("test-git-ssh-repo"),
			},
			Spec: repoSpec,
		}

		errs := repo.Validate()
		require.Empty(t, errs, "GitRepoSpec with sshConfig should validate successfully")
	})

	t.Run("GitRepoSpec rejects both httpConfig and sshConfig", func(t *testing.T) {
		repoSpec := RepositorySpec{}
		err := repoSpec.FromGitRepoSpec(GitRepoSpec{
			Url:  "https://github.com/example/repo.git",
			Type: GitRepoSpecTypeGit,
			HttpConfig: &HttpConfig{
				Username: lo.ToPtr("user"),
				Password: lo.ToPtr("pass"),
			},
			SshConfig: &SshConfig{
				SshPrivateKey: lo.ToPtr("UExBQ0VIT0xERVJfUFJJVkFURV9LRVlfREFUQQ=="),
			},
		})
		require.NoError(t, err)

		repo := Repository{
			ApiVersion: "v1beta1",
			Kind:       "Repository",
			Metadata: ObjectMeta{
				Name: lo.ToPtr("test-git-both-repo"),
			},
			Spec: repoSpec,
		}

		errs := repo.Validate()
		require.NotEmpty(t, errs, "GitRepoSpec with both configs should fail validation")
	})

	t.Run("HttpRepoSpec still works", func(t *testing.T) {
		repoSpec := RepositorySpec{}
		err := repoSpec.FromHttpRepoSpec(HttpRepoSpec{
			Url:        "https://example.com/config",
			Type:       HttpRepoSpecTypeHttp,
			HttpConfig: &HttpConfig{},
		})
		require.NoError(t, err)

		repo := Repository{
			ApiVersion: "v1beta1",
			Kind:       "Repository",
			Metadata: ObjectMeta{
				Name: lo.ToPtr("test-http-repo"),
			},
			Spec: repoSpec,
		}

		errs := repo.Validate()
		require.Empty(t, errs, "HttpRepoSpec should validate successfully")
	})
}

func TestValidateVmApplication(t *testing.T) {
	tests := []struct {
		name     string
		app      func(t *testing.T) ApplicationProviderSpec
		wantErrs []string
	}{
		// ── Inline — valid paths ──────────────────────────────────────────
		{
			name: "When inline has valid vm.yaml it should be valid",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineApp(t, "my-vm", map[string]string{
					"vm.yaml": validVmYaml("my-vm"),
				})
			},
		},
		// ── Image provider — valid path ───────────────────────────────────
		{
			name: "When image provider has valid OCI reference it should be valid",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmImageApp(t, "my-vm", "quay.io/containerdisks/fedora:40")
			},
		},

		// ── Missing vm.yaml ───────────────────────────────────────────────
		{
			name: "When inline is empty it should fail with vm.yaml error",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineApp(t, "my-vm", map[string]string{})
			},
			wantErrs: []string{"vm.yaml"},
		},
		{
			name: "When inline has only a .kube file and no vm.yaml it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineApp(t, "my-vm", map[string]string{
					"my-vm.kube": "[Kube]\nYaml=vm.yaml\n",
				})
			},
			wantErrs: []string{"vm.yaml"},
		},

		// ── vm.yaml content validation ────────────────────────────────────
		{
			name: "When vm.yaml has wrong kind it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineApp(t, "my-vm", map[string]string{
					"vm.yaml": "apiVersion: kubevirt.io/v1\nkind: Deployment\nmetadata:\n  name: my-vm\n",
				})
			},
			wantErrs: []string{"kind"},
		},
		{
			name: "When vm.yaml has wrong apiVersion it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineApp(t, "my-vm", map[string]string{
					"vm.yaml": "apiVersion: apps/v1\nkind: VirtualMachine\nmetadata:\n  name: my-vm\n",
				})
			},
			wantErrs: []string{"apiVersion"},
		},
		{
			name: "When vm.yaml metadata.name does not match app name it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineApp(t, "my-vm", map[string]string{
					"vm.yaml": validVmYaml("other-vm"),
				})
			},
			wantErrs: []string{"metadata.name"},
		},
		{
			name: "When vm.yaml is not valid YAML it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineApp(t, "my-vm", map[string]string{
					"vm.yaml": "{ invalid: yaml: :",
				})
			},
			wantErrs: []string{"vm.yaml"},
		},

		// ── extra files rejected ──────────────────────────────────────────
		{
			name: "When inline has extra files alongside vm.yaml it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineApp(t, "my-vm", map[string]string{
					"vm.yaml": validVmYaml("my-vm"),
					"a.kube":  "[Kube]\nYaml=vm.yaml\n",
					"b.kube":  "[Kube]\nYaml=vm.yaml\n",
				})
			},
			wantErrs: []string{"only vm.yaml is allowed"},
		},

		// ── Unrecognised files ────────────────────────────────────────────
		{
			name: "When inline has an unrecognised file it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineApp(t, "my-vm", map[string]string{
					"vm.yaml":  validVmYaml("my-vm"),
					"extra.sh": "#!/bin/sh\n",
				})
			},
			wantErrs: []string{"unrecognised"},
		},

		// ── Duplicate inline paths ────────────────────────────────────────
		{
			name: "When inline has duplicate paths it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				vm := VmApplication{AppType: AppTypeVm, Name: lo.ToPtr("my-vm")}
				require.NoError(t, vm.FromInlineApplicationProviderSpec(InlineApplicationProviderSpec{
					Inline: []ApplicationContent{
						{Path: "vm.yaml", Content: lo.ToPtr(validVmYaml("my-vm"))},
						{Path: "vm.yaml", Content: lo.ToPtr(validVmYaml("my-vm"))},
					},
				}))
				var spec ApplicationProviderSpec
				require.NoError(t, spec.FromVmApplication(vm))
				return spec
			},
			wantErrs: []string{"duplicate"},
		},
		// ── Image provider — invalid OCI reference ────────────────────────
		{
			name: "When image provider has invalid OCI reference it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmImageApp(t, "my-vm", "not a valid image!!!")
			},
			wantErrs: []string{"image"},
		},

		// ── publishPorts validation ───────────────────────────────────────
		{
			name: "When publishPorts has a valid mapping it should be valid",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineAppWithPorts(t, "my-vm", []string{"2222:22"})
			},
		},
		{
			name: "When publishPorts has a valid mapping with protocol it should be valid",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineAppWithPorts(t, "my-vm", []string{"8080:80/tcp"})
			},
		},
		{
			name: "When publishPorts entry has no colon it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineAppWithPorts(t, "my-vm", []string{"2222"})
			},
			wantErrs: []string{"publishPorts"},
		},
		{
			name: "When publishPorts entry has an unknown protocol it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineAppWithPorts(t, "my-vm", []string{"2222:22/ftp"})
			},
			wantErrs: []string{"publishPorts"},
		},
		{
			name: "When publishPorts entry has port 0 it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineAppWithPorts(t, "my-vm", []string{"0:22"})
			},
			wantErrs: []string{"publishPorts"},
		},
		{
			name: "When publishPorts entry has port above 65535 it should fail",
			app: func(t *testing.T) ApplicationProviderSpec {
				return newTestVmInlineAppWithPorts(t, "my-vm", []string{"2222:99999"})
			},
			wantErrs: []string{"publishPorts"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apps := []ApplicationProviderSpec{tt.app(t)}
			gotErrs := validateApplications(apps, false)
			if len(tt.wantErrs) > 0 {
				require.NotEmpty(t, gotErrs, "expected errors containing %v but got none", tt.wantErrs)
				for _, wantErr := range tt.wantErrs {
					found := false
					for _, gotErr := range gotErrs {
						if strings.Contains(gotErr.Error(), wantErr) {
							found = true
							break
						}
					}
					require.True(t, found, "expected an error containing %q, got: %v", wantErr, gotErrs)
				}
			} else {
				require.Empty(t, gotErrs, "expected no errors but got: %v", gotErrs)
			}
		})
	}
}

func TestPublishedPortKeyRejectsInvalidGuestPort(t *testing.T) {
	_, ok := publishedPortKey("8080:0")
	require.False(t, ok)
}

// validVmYaml returns a minimal valid KubeVirt VirtualMachine YAML for the given name.
func validVmYaml(name string) string {
	return "apiVersion: kubevirt.io/v1\nkind: VirtualMachine\nmetadata:\n  name: " + name + "\nspec:\n  running: false\n"
}

// newTestVmInlineApp builds a VmApplication with an inline: provider from a map of path→content.
func newTestVmInlineApp(t *testing.T, name string, files map[string]string) ApplicationProviderSpec {
	t.Helper()
	inline := make([]ApplicationContent, 0, len(files))
	for path, content := range files {
		inline = append(inline, ApplicationContent{
			Path:    path,
			Content: lo.ToPtr(content),
		})
	}
	vm := VmApplication{
		AppType: AppTypeVm,
		Name:    lo.ToPtr(name),
	}
	if name == "" {
		vm.Name = nil
	}
	require.NoError(t, vm.FromInlineApplicationProviderSpec(InlineApplicationProviderSpec{
		Inline: inline,
	}))
	var spec ApplicationProviderSpec
	require.NoError(t, spec.FromVmApplication(vm))
	return spec
}

// newTestVmInlineAppWithPorts builds a VmApplication with a valid vm.yaml and the given publishPorts.
func newTestVmInlineAppWithPorts(t *testing.T, name string, publishPorts []string) ApplicationProviderSpec {
	t.Helper()
	vm := VmApplication{
		AppType:      AppTypeVm,
		Name:         lo.ToPtr(name),
		PublishPorts: &publishPorts,
	}
	require.NoError(t, vm.FromInlineApplicationProviderSpec(InlineApplicationProviderSpec{
		Inline: []ApplicationContent{
			{Path: "vm.yaml", Content: lo.ToPtr(validVmYaml(name))},
		},
	}))
	var spec ApplicationProviderSpec
	require.NoError(t, spec.FromVmApplication(vm))
	return spec
}

// newTestQuadletInlineApp builds a Quadlet application with inline file contents.
func newTestQuadletInlineApp(t *testing.T, name string, files map[string]string) ApplicationProviderSpec {
	t.Helper()
	inline := make([]ApplicationContent, 0, len(files))
	for path, content := range files {
		inline = append(inline, ApplicationContent{Path: path, Content: lo.ToPtr(content)})
	}
	quadletApp := QuadletApplication{
		AppType: AppTypeQuadlet,
		Name:    lo.ToPtr(name),
	}
	require.NoError(t, quadletApp.FromInlineApplicationProviderSpec(InlineApplicationProviderSpec{Inline: inline}))
	var spec ApplicationProviderSpec
	require.NoError(t, spec.FromQuadletApplication(quadletApp))
	return spec
}

// newTestVmImageApp builds a VmApplication with an image: provider.
func newTestVmImageApp(t *testing.T, name, imageRef string) ApplicationProviderSpec {
	t.Helper()
	vm := VmApplication{
		AppType: AppTypeVm,
		Name:    lo.ToPtr(name),
	}
	require.NoError(t, vm.FromImageApplicationProviderSpec(ImageApplicationProviderSpec{
		Image: imageRef,
	}))
	var spec ApplicationProviderSpec
	require.NoError(t, spec.FromVmApplication(vm))
	return spec
}

func TestDisruptionBudgetValidateGroupBy(t *testing.T) {
	require := require.New(t)
	minAvail := 1

	tests := []struct {
		name    string
		groupBy []string
		wantErr bool
	}{
		{"valid single key", []string{"region"}, false},
		{"valid dotted key", []string{"node.kubernetes.io/zone"}, false},
		{"valid multi key", []string{"region", "zone"}, false},
		{"duplicate keys", []string{"region", "region"}, true},
		{"empty key", []string{""}, true},
		{"key with space", []string{"region zone"}, true},
		{"key with comma", []string{"key,value"}, true},
		{"key with parentheses", []string{"key(value)"}, true},
		{"key with single quote", []string{"key'value"}, true},
		{"key with semicolon", []string{"key;DROP"}, true},
		{"key with equals", []string{"key=value"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := &DisruptionBudget{
				MinAvailable: &minAvail,
				GroupBy:      lo.ToPtr(tt.groupBy),
			}
			errs := db.Validate()
			if tt.wantErr {
				require.NotEmpty(errs, "expected validation error for groupBy %v", tt.groupBy)
			} else {
				require.Empty(errs, "unexpected validation error for groupBy %v: %v", tt.groupBy, errs)
			}
		})
	}
}

func TestRolloutPolicyValidate(t *testing.T) {
	require := require.New(t)
	minAvail := 1

	deviceSelection := func() *RolloutDeviceSelection {
		ret := &RolloutDeviceSelection{}
		require.NoError(ret.FromBatchSequence(BatchSequence{
			Sequence: &[]Batch{{Limit: lo.ToPtr(Batch_Limit{})}},
		}))
		return ret
	}()

	tests := []struct {
		name    string
		policy  *RolloutPolicy
		wantErr bool
	}{
		{
			name: "When only deltaGeneration is defined it should pass",
			policy: &RolloutPolicy{
				DeltaGeneration: &RolloutPolicyDeltaGeneration{GenerateDelta: lo.ToPtr(false)},
			},
		},
		{
			name: "When only deviceSelection is defined it should pass",
			policy: &RolloutPolicy{
				DeviceSelection: deviceSelection,
			},
		},
		{
			name: "When only disruptionBudget is defined it should pass",
			policy: &RolloutPolicy{
				DisruptionBudget: &DisruptionBudget{MinAvailable: &minAvail},
			},
		},
		{
			name: "When only successThreshold is defined it should fail",
			policy: &RolloutPolicy{
				SuccessThreshold: lo.ToPtr(Percentage("80%")),
			},
			wantErr: true,
		},
		{
			name: "When only defaultUpdateTimeout is defined it should fail",
			policy: &RolloutPolicy{
				DefaultUpdateTimeout: lo.ToPtr(Duration("30s")),
			},
			wantErr: true,
		},
		{
			name: "When deltaGeneration is defined with successThreshold it should pass",
			policy: &RolloutPolicy{
				DeltaGeneration:  &RolloutPolicyDeltaGeneration{GenerateDelta: lo.ToPtr(true)},
				SuccessThreshold: lo.ToPtr(Percentage("80%")),
			},
		},
		{
			name:    "When rollout policy is empty it should fail",
			policy:  &RolloutPolicy{},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.policy.Validate()
			if tt.wantErr {
				require.NotEmpty(errs)
				require.Contains(errs[0].Error(), "at least one of")
			} else {
				require.Empty(errs, "unexpected validation errors: %v", errs)
			}
		})
	}
}

func TestDeviceSpecValidate_OsSpec(t *testing.T) {
	validCatalogItemRef := &CatalogItemRefSpec{
		Catalog: "my-catalog",
		Item:    "my-item",
		Version: "1.0.0",
	}

	tests := []struct {
		name         string
		os           *DeviceOsSpec
		wantErr      bool
		errorStrings []string
	}{
		{
			name:    "When os is nil it should pass",
			os:      nil,
			wantErr: false,
		},
		{
			name:    "When os has only a valid image it should pass",
			os:      &DeviceOsSpec{Image: "quay.io/org/image:latest"},
			wantErr: false,
		},
		{
			name:    "When os has only a valid catalog item ref it should pass",
			os:      &DeviceOsSpec{CatalogItemRef: validCatalogItemRef},
			wantErr: false,
		},
		{
			name:    "When os has neither image nor catalog item ref it should pass",
			os:      &DeviceOsSpec{},
			wantErr: false,
		},
		{
			name: "When os has both image and catalog item ref it should fail",
			os: &DeviceOsSpec{
				Image:          "quay.io/org/image:latest",
				CatalogItemRef: validCatalogItemRef,
			},
			wantErr:      true,
			errorStrings: []string{"cannot have both image and catalog item ref for device OS"},
		},
		{
			name:         "When os has an invalid image it should fail",
			os:           &DeviceOsSpec{Image: "invalid image!!!"},
			wantErr:      true,
			errorStrings: []string{"spec.os.image"},
		},
		{
			name: "When os deltaImage is client supplied it should fail as read-only",
			os: &DeviceOsSpec{
				Image:      "quay.io/org/image:latest",
				DeltaImage: lo.ToPtr("quay.io/org/os:delta"),
			},
			wantErr:      true,
			errorStrings: []string{"spec.os.deltaImage is read-only"},
		},
		{
			name: "When os deltaImage is client supplied with an invalid ref it should fail as read-only",
			os: &DeviceOsSpec{
				Image:      "quay.io/org/image:latest",
				DeltaImage: lo.ToPtr("invalid image!!!"),
			},
			wantErr:      true,
			errorStrings: []string{"spec.os.deltaImage is read-only"},
		},
		{
			name: "When os has a catalog item ref with missing fields it should fail",
			os: &DeviceOsSpec{
				CatalogItemRef: &CatalogItemRefSpec{
					Catalog: "",
					Item:    "",
					Version: "",
				},
			},
			wantErr:      true,
			errorStrings: []string{"catalog, item, and version are all required fields"},
		},
		{
			name: "When os has a catalog item ref with whitespace-padded fields it should fail",
			os: &DeviceOsSpec{
				CatalogItemRef: &CatalogItemRefSpec{
					Catalog: " my-catalog ",
					Item:    "my-item",
					Version: "1.0.0",
				},
			},
			wantErr:      true,
			errorStrings: []string{"must not contain leading or trailing whitespace"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			spec := DeviceSpec{
				Os: tt.os,
			}
			errs := spec.Validate(false)
			if tt.wantErr {
				require.NotEmpty(errs, "expected errors but got none")
				for _, errStr := range tt.errorStrings {
					found := false
					for _, err := range errs {
						if strings.Contains(err.Error(), errStr) {
							found = true
							break
						}
					}
					require.True(found, "expected error containing %q, got: %v", errStr, errs)
				}
			} else {
				require.Empty(errs, "expected no errors but got: %v", errs)
			}
		})
	}
}

func TestApplicationStatusTypeConstants(t *testing.T) {
	require.Equal(t, ApplicationStatusType("Stopped"), ApplicationStatusStopped)
	require.Equal(t, ApplicationStatusType("Stopping"), ApplicationStatusStopping)
}

func TestDeviceSpecValidate_OsImageConditionalTemplate(t *testing.T) {
	deepBody := strings.Repeat(`{{ if .metadata.name }}`, 11) + "quay.io/org/os:v2" + strings.Repeat(`{{ end }}`, 11)

	tests := []struct {
		name          string
		image         string
		fleetTemplate bool
		wantErr       bool
		errorStrings  []string
	}{
		{
			name:          "When a wholly conditional image uses the helper guard it should pass as a fleet template",
			image:         `{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a wholly conditional image uses a hand-written label guard it should pass as a fleet template",
			image:         `{{ if eq (getOrDefault .metadata.labels "feature.flightctl.io/os.mode" "image") "image" }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a wholly conditional image uses an arbitrary supported guard it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When the guarded body is a parameterized tag it should pass as a fleet template",
			image:         `{{ if deviceHasImageMode }}quay.io/org/os:{{ .metadata.labels.version }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When the wrapper uses trim markers it should pass as a fleet template",
			image:         `{{- if deviceHasImageMode -}}quay.io/org/os:v2{{- end -}}`,
			fleetTemplate: true,
		},
		{
			name:          "When the wrapper has no inner spaces it should pass as a fleet template",
			image:         `{{if deviceHasImageMode}}quay.io/org/os:v2{{end}}`,
			fleetTemplate: true,
		},
		{
			name:          "When the guarded body is not a valid OCI reference it should fail",
			image:         `{{ if deviceHasImageMode }}not a ref{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When the guarded body is empty it should fail",
			image:         `{{ if deviceHasImageMode }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When the wrapper is unterminated it should fail",
			image:         `{{ if deviceHasImageMode }}quay.io/org/os:v2`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"invalid parameter syntax"},
		},
		{
			name:          "When there are two sibling conditionals it should fail",
			image:         `{{ if deviceHasImageMode }}quay.io/org/a:v1{{ end }}{{ if deviceHasImageMode }}quay.io/org/b:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When the conditionals are nested it should fail",
			image:         `{{ if deviceHasImageMode }}{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When the wrapper has an else branch it should fail",
			image:         `{{ if deviceHasImageMode }}quay.io/org/a:v1{{ else }}quay.io/org/b:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When the wrapper has an else if branch it should fail",
			image:         `{{ if deviceHasImageMode }}quay.io/org/a:v1{{ else if deviceHasImageMode }}quay.io/org/b:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When a literal precedes the wrapper it should fail",
			image:         `quay.io/org/os:{{ if deviceHasImageMode }}v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When a literal follows the wrapper it should fail",
			image:         `{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}-suffix`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When the guard calls an undefined function it should fail",
			image:         `{{ if bogusFunc }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"invalid parameter syntax"},
		},
		{
			name:          "When the guard references an unsupported field it should fail",
			image:         `{{ if .metadata.annotations.foo }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"unsupported field"},
		},
		{
			name:          "When the body references an unsupported field it should fail",
			image:         `{{ if deviceHasImageMode }}quay.io/org/os:{{ .metadata.annotations.foo }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"unsupported field"},
		},
		{
			name:          "When the wrapper is a range it should fail as an unsupported element",
			image:         `{{ range .metadata.labels }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"unsupported elements"},
		},
		{
			name:          "When the template exceeds the nesting depth limit it should fail",
			image:         deepBody,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"nesting depth"},
		},
		{
			name:          "When a wholly conditional image is used outside a fleet template it should fail",
			image:         `{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: false,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When an unguarded literal image is validated as a fleet template it should pass",
			image:         "quay.io/org/os:v2",
			fleetTemplate: true,
		},
		{
			name:          "When an unguarded parameterized tag is validated as a fleet template it should pass",
			image:         `quay.io/org/os:{{ .metadata.labels.version }}`,
			fleetTemplate: true,
		},
		{
			name:          "When an unguarded literal image is validated outside a fleet template it should pass",
			image:         "quay.io/org/os:v2",
			fleetTemplate: false,
		},
		{
			name:          "When an unguarded parameterized tag is validated outside a fleet template it should fail",
			image:         `quay.io/org/os:{{ .metadata.labels.version }}`,
			fleetTemplate: false,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When an invalid literal image is validated as a fleet template it should fail",
			image:         "invalid image!!!",
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When the guard is empty it should fail",
			image:         `{{if }}quay.io/org/os:v2{{end}}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"invalid parameter syntax"},
		},
		{
			name:          "When the guard combines supported functions it should pass as a fleet template",
			image:         `{{ if and deviceHasImageMode .metadata.labels.tier }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When the guarded body is a digest reference it should pass as a fleet template",
			image:         `{{ if deviceHasImageMode }}quay.io/org/os@sha256:` + strings.Repeat("a", 64) + `{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When the guard declares a variable used in the body tag it should pass as a fleet template",
			image:         `{{ if $version := .metadata.labels.version }}quay.io/org/os:{{ $version }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a guard-scoped variable is the entire body it should fail",
			image:         `{{ if $v := .metadata.labels.version }}{{ $v }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"spec.os.image"},
		},
		{
			name:          "When the guarded body exceeds the maximum reference length it should fail",
			image:         `{{ if deviceHasImageMode }}quay.io/org/` + strings.Repeat("a", 3000) + `:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"Too long"},
		},
		{
			name:          "When the guard makes the value exceed the maximum reference length it should fail",
			image:         `{{ if or ` + strings.Repeat("deviceHasImageMode ", 200) + `}}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"Too long"},
		},
		{
			// index with only its first argument returns that argument, so
			// this renders a numeric tag. It must keep being admitted.
			name:          "When a guarded body uses one-argument index it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ index 5 }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a guarded body uses one-argument index of a bool it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ index true }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			// A literal false guard settles that the body can never render,
			// so admission accepted it before and must keep doing so.
			name:          "When a statically false guard hides a determinate misuse it should pass as a fleet template",
			image:         `{{ if false }}quay.io/org/os:{{ len 5 }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			// slice always needs a sliceable operand, even with no indices.
			name:          "When a false guard hides one-argument slice of a number it should fail",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ slice 5 }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"invalid call to slice"},
		},
		{
			// Arity alone does not catch this: len takes one argument. An
			// unguarded image with the same call is already rejected by the
			// dummy render, so a guard must not make it acceptable.
			name:          "When a false guard hides len applied to a numeric literal it should fail",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ len 5 }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"invalid call to len"},
		},
		{
			name:          "When a false guard hides indexing a numeric literal it should fail",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ index 5 1 }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"invalid call to index"},
		},
		{
			name:          "When a false guard hides an incomparable ordering it should fail",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ lt "a" 1 }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"invalid call to lt"},
		},
		{
			// eq returns on its first match, so a later operand of another
			// kind is never compared. The standard library accepts this and
			// so must validation.
			name:          "When a guarded body uses variadic eq that matches first it should pass as a fleet template",
			image:         `{{ if eq "a" "a" 1 }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a guarded body uses variadic eq on numbers that match first it should pass as a fleet template",
			image:         `{{ if eq 1 1 "x" }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
		},
		{
			// In the guard itself the dummy render already executes the call,
			// so the existing rejection stands unchanged.
			name:          "When the guard itself compares incompatible literals it should fail as before",
			image:         `{{ if eq "a" 1 "a" }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"incompatible types for comparison"},
		},
		{
			// In the skipped body only the new check can see it.
			name:          "When a false guard hides a provably incompatible first eq comparison it should fail",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ eq "a" 1 "a" }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"invalid call to eq"},
		},
		{
			name:          "When a false guard hides a variadic eq that matches first it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ eq "a" "a" 1 }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a guarded body applies len to a string literal it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ len "abc" }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a guarded body applies len to a label it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ len .metadata.labels.tier }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a guard-scoped variable is an operand it should pass as a fleet template",
			image:         `{{ if $v := .metadata.labels.version }}quay.io/org/os:{{ len $v }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a bad call sits in a short-circuited and operand it should pass as a fleet template",
			image:         `{{ if and false (len 5) }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a custom helper gets a numeric operand it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ upper 5 }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When the migration-generated guard wraps a literal it should pass as a fleet template",
			image:         `{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a piped call has a non-constant operand it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ .metadata.labels.tier | upper }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a false guard hides a builtin called with too few arguments it should fail",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ len }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"wrong number of args for len: want 1 got 0"},
		},
		{
			name:          "When a false guard hides a custom function called with too few arguments it should fail",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ upper }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"wrong number of args for upper: want 1 got 0"},
		},
		{
			name:          "When a false guard hides a custom function called with too many arguments it should fail",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ replace "a" "b" "c" "d" }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"wrong number of args for replace: want 3 got 4"},
		},
		{
			name:          "When a false else branch hides a bad call it should fail",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:v2{{ end }}{{ if .metadata.name }}{{ else }}{{ len }}{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"wrong number of args for len: want 1 got 0"},
		},
		{
			name:          "When a false guard hides a bad call in the guard expression it should fail",
			image:         `{{ if and (not) .metadata.labels.tier }}quay.io/org/os:v2{{ end }}`,
			fleetTemplate: true,
			wantErr:       true,
			errorStrings:  []string{"wrong number of args for not: want 1 got 0"},
		},
		{
			name:          "When a guarded body pipes a value into a function it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ .metadata.labels.tier | upper }}{{ end }}`,
			fleetTemplate: true,
		},
		{
			name:          "When a guarded body nests supported function calls it should pass as a fleet template",
			image:         `{{ if .metadata.labels.tier }}quay.io/org/os:{{ upper (getOrDefault .metadata.labels "tier" "base") }}{{ end }}`,
			fleetTemplate: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			spec := DeviceSpec{Os: &DeviceOsSpec{Image: tt.image}}
			errs := spec.Validate(tt.fleetTemplate)
			if tt.wantErr {
				require.NotEmpty(errs, "expected errors but got none")
				for _, errStr := range tt.errorStrings {
					found := false
					for _, err := range errs {
						if strings.Contains(err.Error(), errStr) {
							found = true
							break
						}
					}
					require.True(found, "expected error containing %q, got: %v", errStr, errs)
				}
			} else {
				require.Empty(errs, "expected no errors but got: %v", errs)
			}
		})
	}
}

func TestDeviceSpecValidate_ConditionalImageOnlyAppliesToOsImage(t *testing.T) {
	const conditional = `{{ if deviceHasImageMode }}quay.io/org/app:v2{{ end }}`

	require := require.New(t)
	spec := DeviceSpec{
		Applications: &[]ApplicationProviderSpec{
			newTestApplication(require, "app", conditional, ""),
		},
	}

	errs := spec.Validate(true)
	require.NotEmpty(errs, "a wholly conditional reference must stay invalid for application images")
}

// TestTemplateBuiltinArityMatchesTextTemplate pins builtinTemplateFuncArities to
// the behaviour of the text/template package in use, so a Go upgrade that
// changes a builtin's signature cannot silently turn the arity check into a
// source of spurious rejections.
func TestTemplateBuiltinArityMatchesTextTemplate(t *testing.T) {
	// text/template reports a miscounted call either from its own arity check
	// or, for the comparison builtins, from inside the function itself.
	isArityError := func(err error) bool {
		if err == nil {
			return false
		}
		msg := err.Error()
		return strings.Contains(msg, "wrong number of args") ||
			strings.Contains(msg, "missing argument for comparison")
	}

	funcs := GetGoTemplateFuncMap()
	names := make([]string, 0, len(builtinTemplateFuncArities))
	for name := range builtinTemplateFuncArities {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, name := range names {
		arity := builtinTemplateFuncArities[name]
		require.NotContains(t, funcs, name,
			"%s is a custom function, so its arity must come from reflection, not the builtin table", name)

		for argc := 0; argc <= 4; argc++ {
			t.Run(fmt.Sprintf("When %s is called with %d args the table should agree with text/template", name, argc), func(t *testing.T) {
				require := require.New(t)

				text := "{{ " + name + strings.Repeat(` "a"`, argc) + " }}"
				tmpl, err := template.New("t").Funcs(funcs).Parse(text)
				require.NoError(err, "the builtin call must parse")

				execErr := tmpl.Execute(io.Discard, nil)

				tableRejects := argc < arity.min || (arity.max >= 0 && argc > arity.max)
				require.Equal(tableRejects, isArityError(execErr),
					"table says rejects=%v for %s/%d args, text/template returned: %v", tableRejects, name, argc, execErr)
			})
		}
	}
}

// TestTemplateFunctionArityAcceptsEveryCustomFunction guards against the arity
// check rejecting a correct call to one of the functions fleet templates are
// documented to use.
func TestTemplateFunctionArityAcceptsEveryCustomFunction(t *testing.T) {
	validCalls := map[string]string{
		"upper":              `{{ upper .metadata.name }}`,
		"lower":              `{{ lower .metadata.name }}`,
		"replace":            `{{ replace "a" "b" .metadata.name }}`,
		"getOrDefault":       `{{ getOrDefault .metadata.labels "tier" "base" }}`,
		"deviceHasImageMode": `{{ if deviceHasImageMode }}x{{ end }}`,
	}

	funcs := GetGoTemplateFuncMap()
	require.Len(t, validCalls, len(funcs), "every custom template function needs a valid-call case")

	for name, text := range validCalls {
		t.Run("When "+name+" is called correctly it should be accepted", func(t *testing.T) {
			require := require.New(t)
			require.Contains(funcs, name)

			tmpl, err := template.New("t").Funcs(funcs).Parse(text)
			require.NoError(err)
			require.NoError(validateTemplateFunctionArity(tmpl.Root.Nodes, funcs))
		})
	}
}

// TestConstantCallRejectionMatchesTextTemplate pins the rule table to the
// behaviour of the text/template package in use. Validation itself never
// executes anything; this test does, so a rule claiming a call is impossible
// is checked against the renderer, and a call the table allows is checked to
// really render.
func TestConstantCallRejectionMatchesTextTemplate(t *testing.T) {
	cases := []struct {
		name string
		args string
		kind []literalKind
	}{
		{"len", `"abc"`, []literalKind{literalString}},
		{"len", `5`, []literalKind{literalNumber}},
		{"len", `true`, []literalKind{literalBool}},

		{"index", `5`, []literalKind{literalNumber}},
		{"index", `true`, []literalKind{literalBool}},
		{"index", `"abc"`, []literalKind{literalString}},
		{"slice", `5`, []literalKind{literalNumber}},
		{"slice", `"abc"`, []literalKind{literalString}},
		{"index", `"abc" 1`, []literalKind{literalString, literalNumber}},
		{"index", `5 1`, []literalKind{literalNumber, literalNumber}},
		{"index", `"abc" "x"`, []literalKind{literalString, literalString}},
		{"index", `true 1`, []literalKind{literalBool, literalNumber}},

		{"slice", `"abcd" 1 2`, []literalKind{literalString, literalNumber, literalNumber}},
		{"slice", `5 1`, []literalKind{literalNumber, literalNumber}},
		{"slice", `"abc" "x"`, []literalKind{literalString, literalString}},

		{"lt", `1 2`, []literalKind{literalNumber, literalNumber}},
		{"lt", `"a" "b"`, []literalKind{literalString, literalString}},
		{"lt", `"a" 1`, []literalKind{literalString, literalNumber}},
		{"lt", `true false`, []literalKind{literalBool, literalBool}},
		{"gt", `2 1`, []literalKind{literalNumber, literalNumber}},
		{"ge", `"b" 1`, []literalKind{literalString, literalNumber}},
		{"le", `1 "b"`, []literalKind{literalNumber, literalString}},

		// eq returns on the first match, so only the first comparison is
		// certain to happen. These pin that exact behaviour.
		{"eq", `1 1`, []literalKind{literalNumber, literalNumber}},
		{"eq", `"a" "a"`, []literalKind{literalString, literalString}},
		{"eq", `"a" 1`, []literalKind{literalString, literalNumber}},
		{"eq", `"a" "a" 1`, []literalKind{literalString, literalString, literalNumber}},
		{"eq", `1 1 "x"`, []literalKind{literalNumber, literalNumber, literalString}},
		{"eq", `"a" 1 "a"`, []literalKind{literalString, literalNumber, literalString}},
		{"ne", `true false`, []literalKind{literalBool, literalBool}},
		{"ne", `"a" 1`, []literalKind{literalString, literalNumber}},

		{"call", `5`, []literalKind{literalNumber}},

		// Built-ins deliberately absent from the table: none of these fails
		// on operand type alone.
		{"not", `5`, []literalKind{literalNumber}},
		{"and", `1 2`, []literalKind{literalNumber, literalNumber}},
		{"or", `false 0`, []literalKind{literalBool, literalNumber}},
		{"print", `5 "a"`, []literalKind{literalNumber, literalString}},
		{"printf", `"%d" "x"`, []literalKind{literalString, literalString}},
		{"html", `5`, []literalKind{literalNumber}},
		{"urlquery", `5`, []literalKind{literalNumber}},
	}

	for _, tc := range cases {
		text := "{{ " + tc.name + " " + tc.args + " }}"
		t.Run("When "+text+" is checked the table should agree with text/template", func(t *testing.T) {
			require := require.New(t)

			tmpl, err := template.New("t").Funcs(GetGoTemplateFuncMap()).Parse(text)
			require.NoError(err)
			execErr := tmpl.Execute(io.Discard, nil)

			tableRejects := constantCallRejection(tc.name, tc.kind) != ""
			require.Equal(execErr != nil, tableRejects,
				"table rejects=%v but text/template returned: %v", tableRejects, execErr)
		})
	}
}

// The new check must never run anything the author wrote. A counting stub in
// the func map makes that provable: if the walker called it, the counter
// would move. The stub has no effect beyond incrementing a local integer.
func TestConstantCallWalkerExecutesNothing(t *testing.T) {
	require := require.New(t)

	calls := 0
	funcs := template.FuncMap{
		"countingHelper": func(args ...any) string {
			calls++
			return "called"
		},
	}

	text := `{{ if .metadata.labels.tier }}{{ countingHelper "a" }}{{ len 5 }}{{ end }}`
	tmpl, err := template.New("t").Option("missingkey=zero").Funcs(funcs).Parse(text)
	require.NoError(err)

	err = walkConstantCalls(tmpl.Root.Nodes, funcs, false)
	require.ErrorContains(err, "invalid call to len",
		"the determinate built-in misuse is still reported")
	require.Zero(calls, "no authored call may be executed during validation")
}

// Scope guard: only the guarded OS image reaches the new check. Every other
// consumer of the shared parameter validation keeps its existing admission
// behaviour, including for a call the new table would reject.
func TestConstantCallCheckIsScopedToTheOsImage(t *testing.T) {
	const badCall = `{{ if .metadata.labels.tier }}{{ len 5 }}{{ end }}`

	t.Run("When a non-OS parameter hides the same call it should keep its existing behaviour", func(t *testing.T) {
		require := require.New(t)

		value := badCall
		_, errs := validateParametersInString(&value, "spec.config[].inline[0].content", true)
		require.Empty(errs,
			"the shared parameter path must be unchanged for non-OS consumers")
	})

	t.Run("When the same call is in a guarded OS image it should be rejected", func(t *testing.T) {
		require := require.New(t)

		image := `{{ if .metadata.labels.tier }}quay.io/org/os:{{ len 5 }}{{ end }}`
		require.NotEmpty(validateOsImageConstantCalls(&image, "spec.os.image"))
	})
}

// A guard written as a boolean literal settles which branch can ever render.
// The unreachable one must not be inspected, because admission already
// accepts such a template. Only a literal is treated this way: no helper is
// evaluated and nothing is assumed about a device-dependent guard.
func TestConstantCallWalkerSkipsUnreachableBranches(t *testing.T) {
	funcs := GetGoTemplateFuncMap()
	check := func(text string) error {
		tmpl, err := template.New("t").Option("missingkey=zero").Funcs(funcs).Parse(text)
		require.NoError(t, err)
		return walkConstantCalls(tmpl.Root.Nodes, funcs, false)
	}

	t.Run("When a literal false guard hides a misuse it should be accepted", func(t *testing.T) {
		require.NoError(t, check(`{{ if false }}{{ len 5 }}{{ end }}`))
	})
	t.Run("When a literal true guard hides a misuse in its else branch it should be accepted", func(t *testing.T) {
		require.NoError(t, check(`{{ if true }}ok{{ else }}{{ len 5 }}{{ end }}`))
	})
	t.Run("When a literal true guard holds a misuse in its taken branch it should be rejected", func(t *testing.T) {
		require.ErrorContains(t, check(`{{ if true }}{{ len 5 }}{{ end }}`), "invalid call to len")
	})
	t.Run("When a literal false guard holds a misuse in its else branch it should be rejected", func(t *testing.T) {
		require.ErrorContains(t, check(`{{ if false }}ok{{ else }}{{ len 5 }}{{ end }}`), "invalid call to len")
	})
	t.Run("When the guard is device dependent the body is still inspected", func(t *testing.T) {
		require.ErrorContains(t, check(`{{ if .metadata.labels.tier }}{{ len 5 }}{{ end }}`), "invalid call to len")
	})
	t.Run("When the guard declares a variable it is not treated as settled", func(t *testing.T) {
		require.ErrorContains(t, check(`{{ if $v := true }}{{ len 5 }}{{ end }}`), "invalid call to len")
	})
}
