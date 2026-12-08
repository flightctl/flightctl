package v1beta1

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func specWithOsImage(image string) *DeviceSpec {
	return &DeviceSpec{Os: &DeviceOsSpec{Image: image}}
}

// TestFindGatedFuncUsesDetectsRealCalls covers the detection contract: a call
// is found wherever the parser puts it, and a mere mention of the name is
// never mistaken for one.
func TestFindGatedFuncUsesDetectsRealCalls(t *testing.T) {
	tests := []struct {
		name     string
		image    string
		wantCall bool
	}{
		{
			name:     "When the helper guards the whole value it should be detected",
			image:    "{{ if deviceHasImageMode }}quay.io/org/img:1{{ end }}",
			wantCall: true,
		},
		{
			name:     "When the call is nested in a with body it should be detected",
			image:    "{{ with $.metadata.labels }}{{ if deviceHasImageMode }}quay.io/org/img:1{{ end }}{{ end }}",
			wantCall: true,
		},
		{
			name:     "When the call is nested in a range body it should be detected",
			image:    "{{ range $k, $v := $.metadata.labels }}{{ if deviceHasImageMode }}a{{ end }}{{ end }}",
			wantCall: true,
		},
		{
			name:     "When the call is parenthesized inside another call it should be detected",
			image:    "{{ if not (deviceHasImageMode) }}quay.io/org/img:1{{ end }}",
			wantCall: true,
		},
		{
			name:     "When the call is an argument to and it should be detected",
			image:    `{{ if and (ne $.metadata.name "x") deviceHasImageMode }}a{{ end }}`,
			wantCall: true,
		},
		{
			name:     "When the call is a pipeline stage it should be detected",
			image:    "{{ if deviceHasImageMode | not }}a{{ end }}",
			wantCall: true,
		},
		{
			name:     "When the call is in an else branch it should be detected",
			image:    "{{ if $.metadata.name }}a{{ else }}{{ if deviceHasImageMode }}b{{ end }}{{ end }}",
			wantCall: true,
		},
		{
			name:     "When the call is inside a defined template it should be detected",
			image:    `{{ define "g" }}{{ if deviceHasImageMode }}a{{ end }}{{ end }}{{ template "g" }}`,
			wantCall: true,
		},
		{
			name:     "When the name appears only as plain text it should not be detected",
			image:    "quay.io/org/deviceHasImageMode:1",
			wantCall: false,
		},
		{
			name:     "When the name appears only in a comment it should not be detected",
			image:    "{{/* deviceHasImageMode */}}quay.io/org/img:1",
			wantCall: false,
		},
		{
			name:     "When the name is used as a variable it should not be detected",
			image:    `{{ $deviceHasImageMode := "x" }}{{ $deviceHasImageMode }}`,
			wantCall: false,
		},
		{
			name:     "When the name is used as a field it should not be detected",
			image:    "{{ .metadata.deviceHasImageMode }}",
			wantCall: false,
		},
		{
			name: "When the value is the inline predicate form it should not be detected",
			// The rollback rewrites the helper into this, so it has to pass
			// while the capability is off.
			image:    `{{ if ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package" }}quay.io/org/img:1{{ end }}`,
			wantCall: false,
		},
		{
			name:     "When the value is a plain image it should not be detected",
			image:    "quay.io/org/img:1",
			wantCall: false,
		},
		{
			name:     "When the value does not parse it should not be detected",
			image:    "{{ if deviceHasImageMode }}unterminated",
			wantCall: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uses, err := FindGatedFuncUses(specWithOsImage(tt.image))
			require.NoError(t, err)
			if tt.wantCall {
				require.Len(t, uses, 1)
				require.Equal(t, "os.image", uses[0].Path)
				require.Equal(t, DeviceHasImageModeFunc, uses[0].Func)
				require.Equal(t, tt.image, uses[0].Value)
			} else {
				require.Empty(t, uses)
			}
		})
	}
}

// TestFindGatedFuncUsesCoversEveryTemplatedField shows the search is not tied
// to a fixed list of fields, so a field the parameter parser supports is
// covered without this code naming it.
func TestFindGatedFuncUsesCoversEveryTemplatedField(t *testing.T) {
	guarded := "{{ if deviceHasImageMode }}value{{ end }}"
	spec := &DeviceSpec{Os: &DeviceOsSpec{Image: guarded}}
	spec.Systemd = &struct {
		MatchPatterns *[]string `json:"matchPatterns,omitempty"`
	}{MatchPatterns: lo.ToPtr([]string{"unrelated.service", guarded})}

	uses, err := FindGatedFuncUses(spec)
	require.NoError(t, err)
	require.Len(t, uses, 2)

	var paths []string
	for _, use := range uses {
		paths = append(paths, use.Path)
	}
	require.Contains(t, paths, "os.image")
	require.Contains(t, paths, "systemd.matchPatterns.1",
		"a string the parameter parser supports is reached without this code naming the field")
}

func TestFindGatedFuncUsesOnNilSpec(t *testing.T) {
	uses, err := FindGatedFuncUses(nil)
	require.NoError(t, err)
	require.Empty(t, uses)
}

// TestNewGatedFuncUses covers the rule that keeps already-stored fleets
// usable without letting a new call in through the same door.
func TestNewGatedFuncUses(t *testing.T) {
	guard := "{{ if deviceHasImageMode }}a{{ end }}"
	otherGuard := "{{ if deviceHasImageMode }}b{{ end }}"
	at := func(path, value string) GatedFuncUse {
		return GatedFuncUse{Path: path, Func: DeviceHasImageModeFunc, Value: value}
	}

	tests := []struct {
		name      string
		stored    []GatedFuncUse
		submitted []GatedFuncUse
		wantNew   int
	}{
		{
			name:      "When nothing is stored and a call is submitted it should be new",
			submitted: []GatedFuncUse{at("os.image", guard)},
			wantNew:   1,
		},
		{
			name:      "When the stored call is resubmitted unchanged it should not be new",
			stored:    []GatedFuncUse{at("os.image", guard)},
			submitted: []GatedFuncUse{at("os.image", guard)},
			wantNew:   0,
		},
		{
			name:      "When the stored call is removed it should not be new",
			stored:    []GatedFuncUse{at("os.image", guard)},
			submitted: nil,
			wantNew:   0,
		},
		{
			name:      "When the stored call moves to another field it should be new",
			stored:    []GatedFuncUse{at("os.image", guard)},
			submitted: []GatedFuncUse{at("applications.0.name", guard)},
			wantNew:   1,
		},
		{
			name:      "When the stored call is duplicated into a second field it should be new",
			stored:    []GatedFuncUse{at("os.image", guard)},
			submitted: []GatedFuncUse{at("os.image", guard), at("applications.0.name", guard)},
			wantNew:   1,
		},
		{
			name:      "When the stored call's value is edited it should be new",
			stored:    []GatedFuncUse{at("os.image", guard)},
			submitted: []GatedFuncUse{at("os.image", otherGuard)},
			wantNew:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Len(t, NewGatedFuncUses(tt.stored, tt.submitted), tt.wantNew)
		})
	}
}
