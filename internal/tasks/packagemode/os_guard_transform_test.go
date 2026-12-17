package packagemode

import (
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestRewriteOsGuardToPredicate(t *testing.T) {
	tests := []struct {
		name        string
		image       string
		want        string
		wantChanged bool
		wantBlocker string
	}{
		{
			name:        "When the whole value is a helper guard it should become an inline predicate",
			image:       "{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}",
			want:        `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`,
			wantChanged: true,
		},
		{
			name:        "When the guard uses trim markers it should preserve them",
			image:       "{{- if deviceHasImageMode -}}quay.io/org/os:v2{{- end -}}",
			want:        `{{- if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") -}}quay.io/org/os:v2{{- end -}}`,
			wantChanged: true,
		},
		{
			name:        "When the guard has no inner spaces it should preserve the surrounding text",
			image:       "{{if deviceHasImageMode}}quay.io/org/os:v2{{end}}",
			want:        `{{if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package")}}quay.io/org/os:v2{{end}}`,
			wantChanged: true,
		},
		{
			name:        "When the helper call is inverted it should keep the inversion",
			image:       "{{ if not deviceHasImageMode }}quay.io/org/pkg:v2{{ end }}",
			want:        `{{ if not (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/pkg:v2{{ end }}`,
			wantChanged: true,
		},
		{
			name:        "When the helper call is part of a compound condition it should keep the other operands",
			image:       `{{ if and deviceHasImageMode (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`,
			want:        `{{ if and (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`,
			wantChanged: true,
		},
		{
			name:        "When the helper call appears in an else branch it should be rewritten too",
			image:       "{{ if deviceHasImageMode }}a.io/o/i:1{{ else }}{{ if deviceHasImageMode }}b.io/o/i:1{{ end }}{{ end }}",
			want:        `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}a.io/o/i:1{{ else }}{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}b.io/o/i:1{{ end }}{{ end }}`,
			wantChanged: true,
		},
		{
			name:        "When the helper call is piped it should keep the pipeline",
			image:       "{{ if deviceHasImageMode | not }}quay.io/org/pkg:v2{{ end }}",
			want:        `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") | not }}quay.io/org/pkg:v2{{ end }}`,
			wantChanged: true,
		},
		{
			name:  "When the value is already an inline predicate it should be unchanged",
			image: `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`,
			want:  `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`,
		},
		{
			name:  "When the value is a bare literal it should be unchanged",
			image: "quay.io/org/os:v2",
			want:  "quay.io/org/os:v2",
		},
		{
			name:  "When the helper name appears as literal text it should be unchanged",
			image: "quay.io/org/deviceHasImageMode:v2",
			want:  "quay.io/org/deviceHasImageMode:v2",
		},
		{
			name:  "When the helper name appears inside a quoted string it should be unchanged",
			image: `{{ if eq $.metadata.labels.mode "deviceHasImageMode" }}quay.io/org/os:v2{{ end }}`,
			want:  `{{ if eq $.metadata.labels.mode "deviceHasImageMode" }}quay.io/org/os:v2{{ end }}`,
		},
		{
			name:  "When the value guards on an unrelated condition it should be unchanged",
			image: "{{ if $.metadata.labels.tier }}quay.io/org/os:v2{{ end }}",
			want:  "{{ if $.metadata.labels.tier }}quay.io/org/os:v2{{ end }}",
		},
		{
			name:        "When the value does not parse it should report a blocker",
			image:       "{{ if deviceHasImageMode }}quay.io/org/os:v2",
			want:        "{{ if deviceHasImageMode }}quay.io/org/os:v2",
			wantBlocker: "cannot be parsed",
		},
		{
			name:        "When the helper is called with arguments it should report a blocker",
			image:       "{{ if deviceHasImageMode $.metadata.name }}quay.io/org/os:v2{{ end }}",
			want:        "{{ if deviceHasImageMode $.metadata.name }}quay.io/org/os:v2{{ end }}",
			wantBlocker: "arguments",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RewriteOsGuard(tt.image, OsGuardTargetPredicate)
			require.Equal(t, tt.want, got.Image)
			require.Equal(t, tt.wantChanged, got.Changed)
			if tt.wantBlocker == "" {
				require.Empty(t, got.Blocker)
			} else {
				require.Contains(t, got.Blocker, tt.wantBlocker)
			}
		})
	}
}

func TestRewriteOsGuardToLiteral(t *testing.T) {
	tests := []struct {
		name        string
		image       string
		want        string
		wantChanged bool
		wantBlocker string
	}{
		{
			name:        "When the whole value is a helper guard it should unwrap to the body",
			image:       "{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}",
			want:        "quay.io/org/os:v2",
			wantChanged: true,
		},
		{
			name:        "When the whole value is an inline predicate guard it should unwrap to the body",
			image:       `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`,
			want:        "quay.io/org/os:v2",
			wantChanged: true,
		},
		{
			name:        "When the inline predicate has no outer parentheses it should unwrap to the body",
			image:       `{{ if ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package" }}quay.io/org/os:v2{{ end }}`,
			want:        "quay.io/org/os:v2",
			wantChanged: true,
		},
		{
			name:        "When the guard uses trim markers it should unwrap to the body",
			image:       "{{- if deviceHasImageMode -}}quay.io/org/os:v2{{- end -}}",
			want:        "quay.io/org/os:v2",
			wantChanged: true,
		},
		{
			name:        "When the guarded body is parameterized it should unwrap to the parameterized body",
			image:       "{{ if deviceHasImageMode }}quay.io/org/os:{{ .metadata.labels.version }}{{ end }}",
			want:        "quay.io/org/os:{{ .metadata.labels.version }}",
			wantChanged: true,
		},
		{
			name:  "When the value is a bare literal it should be unchanged",
			image: "quay.io/org/os:v2",
			want:  "quay.io/org/os:v2",
		},
		{
			name:        "When the guard is a compound condition it should report a blocker",
			image:       `{{ if and deviceHasImageMode (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`,
			want:        `{{ if and deviceHasImageMode (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`,
			wantBlocker: "not a recognized OS-mode guard",
		},
		{
			name:        "When the guard has an else branch it should report a blocker",
			image:       "{{ if deviceHasImageMode }}a.io/o/i:1{{ else }}b.io/o/i:1{{ end }}",
			want:        "{{ if deviceHasImageMode }}a.io/o/i:1{{ else }}b.io/o/i:1{{ end }}",
			wantBlocker: "single conditional",
		},
		{
			name:        "When an unrelated conditional wraps the value it should report a blocker",
			image:       "{{ if $.metadata.labels.tier }}quay.io/org/os:v2{{ end }}",
			want:        "{{ if $.metadata.labels.tier }}quay.io/org/os:v2{{ end }}",
			wantBlocker: "not a recognized OS-mode guard",
		},
		{
			name:        "When the guarded body is not a valid image reference it should report a blocker",
			image:       "{{ if deviceHasImageMode }}NOT AN IMAGE{{ end }}",
			want:        "{{ if deviceHasImageMode }}NOT AN IMAGE{{ end }}",
			wantBlocker: "image reference",
		},
		{
			name:        "When the guarded body is itself conditional it should report a blocker",
			image:       "{{ if deviceHasImageMode }}{{ if $.metadata.labels.tier }}a.io/o/i:1{{ end }}{{ end }}",
			want:        "{{ if deviceHasImageMode }}{{ if $.metadata.labels.tier }}a.io/o/i:1{{ end }}{{ end }}",
			wantBlocker: "single conditional",
		},
		{
			name:        "When the value does not parse it should report a blocker",
			image:       "{{ if deviceHasImageMode }}quay.io/org/os:v2",
			want:        "{{ if deviceHasImageMode }}quay.io/org/os:v2",
			wantBlocker: "cannot be parsed",
		},
		{
			// There is no guard to unwrap, but the rollback cannot report the
			// value as done either: the service the rollback prepares for
			// does not register the helper and so cannot render the call.
			name:        "When the helper is called inside the image text it should report a blocker",
			image:       "quay.io/org/os:{{ deviceHasImageMode }}",
			want:        "quay.io/org/os:{{ deviceHasImageMode }}",
			wantBlocker: "still calls deviceHasImageMode",
		},
		{
			name:        "When a plain parameterized image has no helper it should be left unchanged",
			image:       "quay.io/org/os:{{ .metadata.labels.version }}",
			want:        "quay.io/org/os:{{ .metadata.labels.version }}",
			wantBlocker: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RewriteOsGuard(tt.image, OsGuardTargetLiteral)
			require.Equal(t, tt.want, got.Image)
			require.Equal(t, tt.wantChanged, got.Changed)
			if tt.wantBlocker == "" {
				require.Empty(t, got.Blocker)
			} else {
				require.Contains(t, got.Blocker, tt.wantBlocker)
			}
		})
	}
}

// The predicate the undo path emits must select exactly the devices the helper
// selects, for every label shape a device can present.
func TestRewrittenPredicateMatchesHelper(t *testing.T) {
	const body = "quay.io/org/os:v2"
	helper := "{{ if " + domain.DeviceHasImageModeFunc + " }}" + body + "{{ end }}"
	rewritten := RewriteOsGuard(helper, OsGuardTargetPredicate)
	require.True(t, rewritten.Changed)
	require.Empty(t, rewritten.Blocker)

	labelCases := []struct {
		name   string
		labels *map[string]string
	}{
		{name: "no labels", labels: nil},
		{name: "empty labels", labels: &map[string]string{}},
		{name: "package mode", labels: &map[string]string{osModeLabelKey: string(domain.OsModePackage)}},
		{name: "image mode", labels: &map[string]string{osModeLabelKey: string(domain.OsModeImage)}},
		{name: "unrelated label", labels: &map[string]string{"tier": "edge"}},
		{name: "unknown mode", labels: &map[string]string{osModeLabelKey: "something-else"}},
	}

	for _, lc := range labelCases {
		t.Run("When the device has "+lc.name+" it should render the same as the helper", func(t *testing.T) {
			device := &domain.Device{Metadata: domain.ObjectMeta{Labels: lc.labels}}
			require.Equal(t, renderOsImage(t, helper, device), renderOsImage(t, rewritten.Image, device))
		})
	}
}

func TestClassifyOsGuardSyntax(t *testing.T) {
	tests := []struct {
		name  string
		image string
		want  OsGuardSyntax
	}{
		{name: "When there is no image it should report no image", image: "", want: OsGuardSyntaxNoImage},
		{name: "When the image is only whitespace it should report no image", image: "  ", want: OsGuardSyntaxNoImage},
		{name: "When the image is a bare literal it should report literal", image: "quay.io/org/os:v2", want: OsGuardSyntaxLiteral},
		{
			name:  "When only the tag is parameterized it should report literal",
			image: "quay.io/org/os:{{ .metadata.labels.version }}",
			want:  OsGuardSyntaxLiteral,
		},
		{
			name:  "When the whole value is a helper guard it should report helper guard",
			image: "{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}",
			want:  OsGuardSyntaxHelperGuard,
		},
		{
			name:  "When the whole value is an inline predicate guard it should report predicate guard",
			image: `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`,
			want:  OsGuardSyntaxPredicateGuard,
		},
		{
			name:  "When the value uses an unrelated conditional it should report other template",
			image: "{{ if $.metadata.labels.tier }}quay.io/org/os:v2{{ end }}",
			want:  OsGuardSyntaxOtherTemplate,
		},
		{
			name:  "When the value uses a compound helper condition it should report other template",
			image: `{{ if and deviceHasImageMode (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`,
			want:  OsGuardSyntaxOtherTemplate,
		},
		{
			name:  "When the value does not parse it should report other template",
			image: "{{ if deviceHasImageMode }}quay.io/org/os:v2",
			want:  OsGuardSyntaxOtherTemplate,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, ClassifyOsGuardSyntax(tt.image))
		})
	}
}

func TestOsGuardSyntaxSatisfiesTarget(t *testing.T) {
	tests := []struct {
		name   string
		image  string
		target OsGuardTarget
		want   bool
	}{
		{
			name:   "When a helper guard remains it should not satisfy the predicate target",
			image:  "{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}",
			target: OsGuardTargetPredicate,
			want:   false,
		},
		{
			name:   "When a compound helper condition remains it should not satisfy the predicate target",
			image:  `{{ if and deviceHasImageMode (eq $.metadata.labels.tier "edge") }}quay.io/org/os:v2{{ end }}`,
			target: OsGuardTargetPredicate,
			want:   false,
		},
		{
			name:   "When an inline predicate guard is in place it should satisfy the predicate target",
			image:  `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`,
			target: OsGuardTargetPredicate,
			want:   true,
		},
		{
			name:   "When an unrelated conditional has no helper it should satisfy the predicate target",
			image:  "{{ if $.metadata.labels.tier }}quay.io/org/os:v2{{ end }}",
			target: OsGuardTargetPredicate,
			want:   true,
		},
		{
			name:   "When an inline predicate guard remains it should not satisfy the literal target",
			image:  `{{ if (ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package") }}quay.io/org/os:v2{{ end }}`,
			target: OsGuardTargetLiteral,
			want:   false,
		},
		{
			name:   "When any whole conditional remains it should not satisfy the literal target",
			image:  "{{ if $.metadata.labels.tier }}quay.io/org/os:v2{{ end }}",
			target: OsGuardTargetLiteral,
			want:   false,
		},
		{
			name:   "When the value is a bare literal it should satisfy the literal target",
			image:  "quay.io/org/os:v2",
			target: OsGuardTargetLiteral,
			want:   true,
		},
		{
			name:   "When the value is a parameterized literal it should satisfy the literal target",
			image:  "quay.io/org/os:{{ .metadata.labels.version }}",
			target: OsGuardTargetLiteral,
			want:   true,
		},
		{
			name:   "When there is no image it should satisfy either target",
			image:  "",
			target: OsGuardTargetLiteral,
			want:   true,
		},
		{
			name:   "When a helper is hidden in an associated template it should not satisfy the predicate target",
			image:  `{{ define "h" }}{{ deviceHasImageMode }}{{ end }}{{ template "h" }}quay.io/org/os:v2`,
			target: OsGuardTargetPredicate,
			want:   false,
		},
		{
			// The literal target is what makes the value readable by a
			// service that does not register the OS-mode helper, so a call
			// surviving inside a substitution must not count as satisfied.
			name:   "When the helper is called inside the image text it should not satisfy the literal target",
			image:  "quay.io/org/os:{{ deviceHasImageMode }}",
			target: OsGuardTargetLiteral,
			want:   false,
		},
		{
			name:   "When the helper is piped inside the image text it should not satisfy the literal target",
			image:  "quay.io/org/os:{{ deviceHasImageMode | printf \"%v\" }}",
			target: OsGuardTargetLiteral,
			want:   false,
		},
		{
			name:   "When a helper is hidden in an associated template it should not satisfy the literal target",
			image:  `{{ define "h" }}{{ deviceHasImageMode }}{{ end }}{{ template "h" }}quay.io/org/os:v2`,
			target: OsGuardTargetLiteral,
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, OsGuardSyntaxSatisfiesTarget(tt.image, tt.target))
		})
	}
}

// A rewrite must round-trip: guarding a literal and then undoing to the
// predicate must still select the same devices as the original guard.
func TestRewriteOsGuardIsIdempotent(t *testing.T) {
	for _, target := range []OsGuardTarget{OsGuardTargetPredicate, OsGuardTargetLiteral} {
		t.Run("When a rewrite is applied twice it should change nothing the second time", func(t *testing.T) {
			first := RewriteOsGuard(guardedOsImage("quay.io/org/os:v2"), target)
			require.True(t, first.Changed)
			require.Empty(t, first.Blocker)

			second := RewriteOsGuard(first.Image, target)
			require.False(t, second.Changed)
			require.Empty(t, second.Blocker)
			require.Equal(t, first.Image, second.Image)
		})
	}
}

func renderOsImage(t *testing.T, tmpl string, device *domain.Device) string {
	t.Helper()
	parsed, err := parseOsImageTemplate(tmpl)
	require.NoError(t, err)
	out, err := domain.ExecuteGoTemplateOnDevice(parsed, device)
	require.NoError(t, err)
	return strings.TrimSpace(out)
}
