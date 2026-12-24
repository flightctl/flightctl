package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestPrivateFirmwareSpec(t *testing.T) PrivateFirmwareSpec {
	t.Helper()
	var spec PrivateFirmwareSpec
	require.NoError(t, json.Unmarshal([]byte(testPrivateFirmwareSpecJSON), &spec))
	return spec
}

func newTestPrivateFirmwareStatus(t *testing.T) PrivateFirmwareStatus {
	t.Helper()
	var status PrivateFirmwareStatus
	require.NoError(t, json.Unmarshal([]byte(testPrivateFirmwareStatusJSON), &status))
	return status
}

func firmwareConfigResource(f *PrivateFirmwareSpec, index int) map[string]any {
	return f.Updater.Config["resources"].([]any)[index].(map[string]any)
}

// requirePrivateFirmwareErrors asserts that errs holds exactly one error per entry in
// want, each containing the corresponding text.
func requirePrivateFirmwareErrors(t *testing.T, errs []error, want []string) {
	t.Helper()
	joined := errors.Join(errs...)
	if len(want) == 0 {
		require.Empty(t, errs, "unexpected errors: %v", joined)
		return
	}
	require.Len(t, errs, len(want), "errors: %v", joined)
	for _, text := range want {
		assert.Contains(t, joined.Error(), text)
	}
}

func TestPrivateFirmwareSpecValidateStructure(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(f *PrivateFirmwareSpec)
		wantErrs []string
	}{
		{
			name:   "When the firmware spec is complete it should pass",
			mutate: func(f *PrivateFirmwareSpec) {},
		},
		{
			name:     "When the updater name is empty it should be required",
			mutate:   func(f *PrivateFirmwareSpec) { f.Updater.Name = "" },
			wantErrs: []string{"spec.firmware.updater.name: Required value"},
		},
		{
			name:     "When the updater version is empty it should be required",
			mutate:   func(f *PrivateFirmwareSpec) { f.Updater.Version = "" },
			wantErrs: []string{"spec.firmware.updater.version: Required value"},
		},
		{
			name:     "When the updater config is absent it should require a JSON object",
			mutate:   func(f *PrivateFirmwareSpec) { f.Updater.Config = nil },
			wantErrs: []string{"spec.firmware.updater.config: Required value"},
		},
		{
			name:   "When the updater config is an empty object it should pass",
			mutate: func(f *PrivateFirmwareSpec) { f.Updater.Config = map[string]any{} },
		},
		{
			name:     "When retryGeneration is negative it should be rejected",
			mutate:   func(f *PrivateFirmwareSpec) { f.RetryGeneration = lo.ToPtr(int64(-1)) },
			wantErrs: []string{"spec.firmware.retryGeneration: Invalid value: -1"},
		},
		{
			name:   "When retryGeneration is zero it should pass",
			mutate: func(f *PrivateFirmwareSpec) { f.RetryGeneration = lo.ToPtr(int64(0)) },
		},
		{
			name:   "When retryGeneration is omitted it should pass",
			mutate: func(f *PrivateFirmwareSpec) { f.RetryGeneration = nil },
		},
	}

	for _, fleetTemplate := range []bool{false, true} {
		for _, tt := range tests {
			name := tt.name
			if fleetTemplate {
				name += " in a fleet template"
			}
			t.Run(name, func(t *testing.T) {
				spec := newTestPrivateFirmwareSpec(t)
				tt.mutate(&spec)
				requirePrivateFirmwareErrors(t, spec.Validate(fleetTemplate), tt.wantErrs)
			})
		}
	}
}

func TestPrivateFirmwareConfigTemplateValidationBounds(t *testing.T) {
	t.Run("When configuration nesting exceeds the depth limit it should be rejected", func(t *testing.T) {
		value := any("{{ .metadata.labels.value }}")
		for range 65 {
			value = map[string]any{"nested": value}
		}
		spec := newTestPrivateFirmwareSpec(t)
		spec.Updater.Config = map[string]any{"deep": value}

		errs := spec.Validate(true)
		requirePrivateFirmwareErrors(t, errs, []string{"spec.firmware.updater.config.deep"})
		assert.Contains(t, errors.Join(errs...).Error(), "must not nest deeper than 64 levels")
	})

	t.Run("When configuration size exceeds the node limit it should be rejected", func(t *testing.T) {
		config := make(map[string]any, firmwareConfigMaxNodes+1)
		for i := range firmwareConfigMaxNodes + 1 {
			config[fmt.Sprintf("key-%d", i)] = "value"
		}
		spec := newTestPrivateFirmwareSpec(t)
		spec.Updater.Config = config

		errs := spec.Validate(true)
		require.Len(t, errs, 1)
		assert.Contains(t, errors.Join(errs...).Error(), "must contain at most 10000 values")
	})

	t.Run("When configuration validation produces too many errors it should cap them", func(t *testing.T) {
		config := make(map[string]any, firmwareConfigMaxErrors+1)
		for i := range firmwareConfigMaxErrors + 1 {
			config[fmt.Sprintf("{{ .metadata.labels.key%d }}", i)] = "value"
		}
		spec := newTestPrivateFirmwareSpec(t)
		spec.Updater.Config = config

		errs := spec.Validate(true)
		require.Len(t, errs, firmwareConfigMaxErrors)
	})
}

func TestPrivateFirmwareSpecValidateTemplates(t *testing.T) {
	const (
		labelParameter   = "{{ .metadata.labels.board }}"
		unclosedTemplate = "{{ .metadata.labels.board"
		standaloneDetail = "template parameters are only supported in fleet templates"
	)

	tests := []struct {
		name          string
		fleetTemplate bool
		mutate        func(f *PrivateFirmwareSpec)
		wantErrs      []string
		wantText      []string
	}{
		{
			name:          "When config and updater identity use template parameters in a fleet template it should pass",
			fleetTemplate: true,
			mutate: func(f *PrivateFirmwareSpec) {
				f.Updater.Config["profile"] = "{{ .metadata.labels.profile }}"
				f.Updater.Name = "{{ .metadata.labels.updater }}"
				f.Updater.Version = "{{ .metadata.labels.version }}"
			},
		},
		{
			name:          "When a templated config string mixes literal text and parameters in a fleet template it should pass",
			fleetTemplate: true,
			mutate:        func(f *PrivateFirmwareSpec) { f.Updater.Config["profile"] = "orin-" + labelParameter },
		},
		{
			name:          "When a templated field uses template functions in a fleet template it should pass",
			fleetTemplate: true,
			mutate: func(f *PrivateFirmwareSpec) {
				f.Updater.Version = `{{ getOrDefault .metadata.labels "updater-version" "0.1.0" }}`
			},
		},
		{
			name:          "When a templated config string has invalid syntax in a fleet template it should be rejected",
			fleetTemplate: true,
			mutate:        func(f *PrivateFirmwareSpec) { f.Updater.Config["profile"] = unclosedTemplate },
			wantErrs:      []string{"spec.firmware.updater.config.profile: Invalid value"},
			wantText:      []string{"invalid parameter syntax"},
		},
		{
			name:          "When a templated updater name accesses an unsupported field in a fleet template it should be rejected",
			fleetTemplate: true,
			mutate:        func(f *PrivateFirmwareSpec) { f.Updater.Name = "{{ .metadata.annotations.updater }}" },
			wantErrs:      []string{"spec.firmware.updater.name: Invalid value"},
		},
		{
			name:          "When a config string uses template parameters in a fleet template it should leave placement to the updater release",
			fleetTemplate: true,
			mutate: func(f *PrivateFirmwareSpec) {
				firmwareConfigResource(f, 0)["targetGuid"] = "{{ .metadata.labels.guid }}"
			},
		},
		{
			name:          "When a config string has invalid template syntax in a fleet template it should be rejected",
			fleetTemplate: true,
			mutate:        func(f *PrivateFirmwareSpec) { firmwareConfigResource(f, 0)["targetGuid"] = unclosedTemplate },
			wantErrs:      []string{"spec.firmware.updater.config.resources[0].targetGuid: Invalid value"},
			wantText:      []string{"invalid parameter syntax"},
		},
		{
			name:          "When a config key uses template parameters in a fleet template it should be rejected",
			fleetTemplate: true,
			mutate:        func(f *PrivateFirmwareSpec) { f.Updater.Config[labelParameter] = "value" },
			wantErrs:      []string{"template parameters are not supported in configuration keys"},
			wantText:      []string{"spec.firmware.updater.config.{{ .metadata.labels.board }}"},
		},
		{
			name:     "When a config string uses template parameters on a standalone device it should be rejected",
			mutate:   func(f *PrivateFirmwareSpec) { f.Updater.Config["profile"] = labelParameter },
			wantErrs: []string{"spec.firmware.updater.config.profile: Invalid value"},
			wantText: []string{standaloneDetail},
		},
		{
			name: "When the updater identity uses template parameters on a standalone device it should be rejected",
			mutate: func(f *PrivateFirmwareSpec) {
				f.Updater.Name = "{{ .metadata.labels.updater }}"
				f.Updater.Version = "{{ .metadata.labels.version }}"
			},
			wantErrs: []string{
				"spec.firmware.updater.name: Invalid value",
				"spec.firmware.updater.version: Invalid value",
			},
		},
		{
			name: "When a config string uses template parameters on a standalone device it should be rejected",
			mutate: func(f *PrivateFirmwareSpec) {
				firmwareConfigResource(f, 0)["targetGuid"] = "{{ .metadata.labels.guid }}"
			},
			wantErrs: []string{"spec.firmware.updater.config.resources[0].targetGuid: Invalid value"},
			wantText: []string{standaloneDetail},
		},
		{
			name: "When a nested config string uses an unclosed template on a standalone device it should be rejected",
			mutate: func(f *PrivateFirmwareSpec) {
				f.Updater.Config["releases"].([]any)[0].(map[string]any)["profiles"] = []any{unclosedTemplate}
			},
			wantErrs: []string{"spec.firmware.updater.config.releases[0].profiles[0]: Invalid value"},
			wantText: []string{standaloneDetail},
		},
		{
			name:     "When a config key uses template parameters on a standalone device it should be rejected",
			mutate:   func(f *PrivateFirmwareSpec) { f.Updater.Config[labelParameter] = "value" },
			wantErrs: []string{"template parameters are not supported in configuration keys"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := newTestPrivateFirmwareSpec(t)
			tt.mutate(&spec)
			errs := spec.Validate(tt.fleetTemplate)
			requirePrivateFirmwareErrors(t, errs, tt.wantErrs)
			for _, text := range tt.wantText {
				assert.Contains(t, errors.Join(errs...).Error(), text)
			}
		})
	}
}

func TestPrivateFirmwareSpecUpdaterIdentityTemplated(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(f *PrivateFirmwareSpec)
		want   bool
	}{
		{name: "When the updater name and version are literal it should report a concrete identity", mutate: func(f *PrivateFirmwareSpec) {}},
		{
			name:   "When the updater name uses template parameters it should report a templated identity",
			mutate: func(f *PrivateFirmwareSpec) { f.Updater.Name = "{{ .metadata.labels.updater }}" },
			want:   true,
		},
		{
			name:   "When the updater version uses template parameters it should report a templated identity",
			mutate: func(f *PrivateFirmwareSpec) { f.Updater.Version = "0.{{ .metadata.labels.minor }}.0" },
			want:   true,
		},
		{
			name: "When only a config string uses template parameters it should report a concrete identity",
			mutate: func(f *PrivateFirmwareSpec) {
				firmwareConfigResource(f, 0)["targetGuid"] = "{{ .metadata.labels.guid }}"
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := newTestPrivateFirmwareSpec(t)
			tt.mutate(&spec)
			assert.Equal(t, tt.want, spec.UpdaterIdentityTemplated())
		})
	}
}

func TestPrivateFirmwareStatusValidate(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(s *PrivateFirmwareStatus)
		wantErrs []string
	}{
		{
			name:   "When the firmware status is complete it should pass",
			mutate: func(s *PrivateFirmwareStatus) {},
		},
		{
			name:   "When no attempt is reported it should pass",
			mutate: func(s *PrivateFirmwareStatus) { s.Attempt = nil },
		},
		{
			name:     "When the attempt phase is not a known phase it should be rejected",
			mutate:   func(s *PrivateFirmwareStatus) { s.Attempt.Phase = "Flashing" },
			wantErrs: []string{`status.firmware.attempt.phase: Unsupported value: "Flashing"`},
		},
		{
			name:     "When the attempt phase is empty it should be required",
			mutate:   func(s *PrivateFirmwareStatus) { s.Attempt.Phase = "" },
			wantErrs: []string{"status.firmware.attempt.phase: Required value"},
		},
		{
			name: "When a canceled attempt has no cancellation reason it should be rejected",
			mutate: func(s *PrivateFirmwareStatus) {
				s.Attempt.Phase = PrivateFirmwareAttemptPhaseCanceled
				s.Attempt.CancellationReason = nil
			},
			wantErrs: []string{"status.firmware.attempt.cancellationReason: Required value"},
		},
		{
			name: "When a canceled attempt was superseded it should pass",
			mutate: func(s *PrivateFirmwareStatus) {
				s.Attempt.Phase = PrivateFirmwareAttemptPhaseCanceled
				s.Attempt.CancellationReason = lo.ToPtr(PrivateFirmwareCancellationReasonSuperseded)
			},
		},
		{
			name: "When the cancellation reason is not a known reason it should be rejected",
			mutate: func(s *PrivateFirmwareStatus) {
				s.Attempt.Phase = PrivateFirmwareAttemptPhaseCanceled
				s.Attempt.CancellationReason = lo.ToPtr(PrivateFirmwareCancellationReason("OperatorRequest"))
			},
			wantErrs: []string{`status.firmware.attempt.cancellationReason: Unsupported value: "OperatorRequest"`},
		},
		{
			name:     "When the attempt retry generation is negative it should be rejected",
			mutate:   func(s *PrivateFirmwareStatus) { s.Attempt.RetryGeneration = -1 },
			wantErrs: []string{"status.firmware.attempt.retryGeneration: Invalid value: -1"},
		},
		{
			name:     "When the attempt error has no reason it should be required",
			mutate:   func(s *PrivateFirmwareStatus) { s.Attempt.Error.Reason = "" },
			wantErrs: []string{"status.firmware.attempt.error.reason: Required value"},
		},
		{
			name:     "When the attempt error has no message it should be required",
			mutate:   func(s *PrivateFirmwareStatus) { s.Attempt.Error.Message = "" },
			wantErrs: []string{"status.firmware.attempt.error.message: Required value"},
		},
		{
			name:   "When support is omitted it should accept unknown eligibility",
			mutate: func(s *PrivateFirmwareStatus) { s.Support = nil },
		},
		{
			name:     "When the boot-relative observation time is negative it should be rejected",
			mutate:   func(s *PrivateFirmwareStatus) { s.ObservedBootTimeNs = lo.ToPtr(int64(-1)) },
			wantErrs: []string{"status.firmware.observedBootTimeNs: Invalid value: -1"},
		},
		{
			name:     "When the support contract version is below 1 it should be rejected",
			mutate:   func(s *PrivateFirmwareStatus) { s.Support.ApiVersion = 0 },
			wantErrs: []string{"status.firmware.support.apiVersion: Invalid value: 0"},
		},
		{
			name:     "When a component type is not firmware or overlay it should be rejected",
			mutate:   func(s *PrivateFirmwareStatus) { s.Components[0].Type = "bootloader" },
			wantErrs: []string{`status.firmware.components[0].type: Unsupported value: "bootloader"`},
		},
		{
			name:     "When a component type is empty it should be required",
			mutate:   func(s *PrivateFirmwareStatus) { s.Components[1].Type = "" },
			wantErrs: []string{"status.firmware.components[1].type: Required value"},
		},
		{
			name:     "When a component state is not a known state it should be rejected",
			mutate:   func(s *PrivateFirmwareStatus) { s.Components[0].State = "Flashed" },
			wantErrs: []string{`status.firmware.components[0].state: Unsupported value: "Flashed"`},
		},
		{
			name:     "When a component state is empty it should be required",
			mutate:   func(s *PrivateFirmwareStatus) { s.Components[0].State = "" },
			wantErrs: []string{"status.firmware.components[0].state: Required value"},
		},
		{
			name: "When a component error lacks its reason and message it should require both",
			mutate: func(s *PrivateFirmwareStatus) {
				s.Components[0].Error.Reason = ""
				s.Components[0].Error.Message = ""
			},
			wantErrs: []string{
				"status.firmware.components[0].error.reason: Required value",
				"status.firmware.components[0].error.message: Required value",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := newTestPrivateFirmwareStatus(t)
			tt.mutate(&status)
			requirePrivateFirmwareErrors(t, status.Validate(), tt.wantErrs)
		})
	}
}

func TestPrivateFirmwareStatusValidateExceededBudgetPresence(t *testing.T) {
	type location struct {
		name  string
		path  string
		error func(s *PrivateFirmwareStatus) *PrivateFirmwareError
	}
	locations := []location{
		{name: "attempt", path: "status.firmware.attempt.error.exceededBudget", error: func(s *PrivateFirmwareStatus) *PrivateFirmwareError { return s.Attempt.Error }},
		{name: "component", path: "status.firmware.components[0].error.exceededBudget", error: func(s *PrivateFirmwareStatus) *PrivateFirmwareError { return s.Components[0].Error }},
	}
	tests := []struct {
		name    string
		reason  string
		budget  *string
		wantErr string
	}{
		{name: "a limit failure that names its budget", reason: PrivateFirmwareErrorReasonResourceLimitExceeded, budget: lo.ToPtr("maxArtifactBytes")},
		{name: "a limit failure without a budget", reason: PrivateFirmwareErrorReasonResourceLimitExceeded, wantErr: "Required value"},
		{name: "a limit failure with an empty budget", reason: PrivateFirmwareErrorReasonResourceLimitExceeded, budget: lo.ToPtr(""), wantErr: "Required value"},
		{name: "an unauthenticated artifact failure that names a budget", reason: "ArtifactUnauthenticated", budget: lo.ToPtr("maxArtifactBytes"), wantErr: "Forbidden"},
		{name: "a digest mismatch that names a budget", reason: "ArtifactDigestMismatch", budget: lo.ToPtr("maxArtifactBytes"), wantErr: "Forbidden"},
		{name: "a failure with another reason that names an unknown budget", reason: "StagingFailed", budget: lo.ToPtr("noSuchBudget"), wantErr: "Forbidden"},
		{name: "a failure with another reason and an empty budget", reason: "ArtifactUnauthenticated", budget: lo.ToPtr(""), wantErr: "Forbidden"},
		{name: "an unauthenticated artifact failure without a budget", reason: "ArtifactUnauthenticated"},
		{name: "a failure with an unlisted reason and no budget", reason: "VendorSpecificFailure"},
	}
	for _, loc := range locations {
		for _, tt := range tests {
			outcome := "it should pass"
			if tt.wantErr != "" {
				outcome = "it should reject the exceeded budget"
			}
			t.Run("When the "+loc.name+" reports "+tt.name+" "+outcome, func(t *testing.T) {
				status := newTestPrivateFirmwareStatus(t)
				status.Attempt.Error = &PrivateFirmwareError{Reason: "StagingFailed", Message: "staging failed", Retryable: false}
				status.Components[0].Error = &PrivateFirmwareError{Reason: "ArtifactDigestMismatch", Message: "digest mismatch", Retryable: false}
				firmwareErr := loc.error(&status)
				firmwareErr.Reason = tt.reason
				firmwareErr.ExceededBudget = tt.budget
				if tt.wantErr == "" {
					requirePrivateFirmwareErrors(t, status.Validate(), nil)
					return
				}
				requirePrivateFirmwareErrors(t, status.Validate(), []string{loc.path + ": " + tt.wantErr})
			})
		}
	}
}

func TestPrivateFirmwareStatusValidateAcceptsEveryEnumValue(t *testing.T) {
	phases := []PrivateFirmwareAttemptPhase{
		PrivateFirmwareAttemptPhasePreparing, PrivateFirmwareAttemptPhaseWaitingForPolicy, PrivateFirmwareAttemptPhaseStaging,
		PrivateFirmwareAttemptPhaseAwaitingReboot, PrivateFirmwareAttemptPhaseVerifying, PrivateFirmwareAttemptPhaseSucceeded,
		PrivateFirmwareAttemptPhaseFailed, PrivateFirmwareAttemptPhaseCanceled,
	}
	for _, phase := range phases {
		t.Run("When the attempt phase is "+string(phase)+" it should pass", func(t *testing.T) {
			status := newTestPrivateFirmwareStatus(t)
			status.Attempt.Phase = phase
			if phase == PrivateFirmwareAttemptPhaseCanceled {
				status.Attempt.CancellationReason = lo.ToPtr(PrivateFirmwareCancellationReasonSuperseded)
			}
			requirePrivateFirmwareErrors(t, status.Validate(), nil)
		})
	}

	for _, componentType := range []PrivateFirmwareComponentType{PrivateFirmwareComponentTypeFirmware, PrivateFirmwareComponentTypeOverlay} {
		for _, state := range []PrivateFirmwareComponentState{PrivateFirmwareComponentStateUnknown, PrivateFirmwareComponentStatePending, PrivateFirmwareComponentStateActive, PrivateFirmwareComponentStateFailed} {
			t.Run("When a "+string(componentType)+" component is "+string(state)+" it should pass", func(t *testing.T) {
				status := newTestPrivateFirmwareStatus(t)
				status.Components[0].Type = componentType
				status.Components[0].State = state
				requirePrivateFirmwareErrors(t, status.Validate(), nil)
			})
		}
	}
}

func TestPrivateFirmwareStatusIdentityValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*PrivateFirmwareStatus)
		path   string
	}{
		{"When an attempt ID is empty it should reject it", func(s *PrivateFirmwareStatus) { s.Attempt.Id = "" }, "attempt.id"},
		{"When a target hash is empty it should reject it", func(s *PrivateFirmwareStatus) { s.Attempt.SpecHash = "" }, "attempt.specHash"},
		{"When a boot ID is empty it should reject it", func(s *PrivateFirmwareStatus) { s.BootID = "" }, "firmware.bootID"},
		{"When a component name is empty it should reject it", func(s *PrivateFirmwareStatus) { s.Components[0].Name = "" }, "components[0].name"},
		{"When a component name is invalid it should reject it", func(s *PrivateFirmwareStatus) { s.Components[0].Name = "Bad_Name" }, "components[0].name"},
		{"When status names repeat across component types it should reject them", func(s *PrivateFirmwareStatus) {
			c := s.Components[0]
			c.Type = PrivateFirmwareComponentTypeOverlay
			s.Components = append(s.Components, c)
		}, "name"},
		{"When an error phase is unknown it should reject it", func(s *PrivateFirmwareStatus) {
			s.Attempt.Error = &PrivateFirmwareError{Reason: "Failed", Message: "failure", Phase: lo.ToPtr(PrivateFirmwareAttemptPhase("Stagging"))}
		}, "attempt.error.phase"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status := newTestPrivateFirmwareStatus(t)
			tc.mutate(&status)
			requirePrivateFirmwareErrors(t, status.Validate(), []string{tc.path})
		})
	}
}

func TestPrivateFirmwareConfigArrayDepth(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		for _, levels := range []int{60, 65} {
			kind := "array-only"
			if mixed {
				kind = "mixed map and array"
			}
			outcome := "accept it"
			if levels > 64 {
				outcome = "reject it"
			}
			t.Run(fmt.Sprintf("When %s nesting has %d levels it should %s", kind, levels, outcome), func(t *testing.T) {
				var value any = "value"
				for i := 0; i < levels; i++ {
					if mixed && i%2 == 0 {
						value = map[string]any{"nested": value}
					} else {
						value = []any{value}
					}
				}
				spec := newTestPrivateFirmwareSpec(t)
				spec.Updater.Config = map[string]any{"nested": value}
				errs := spec.Validate(true)
				if levels > 64 {
					require.ErrorContains(t, errors.Join(errs...), "must not nest deeper than 64 levels")
				} else {
					require.Empty(t, errs)
				}
			})
		}
	}
}
