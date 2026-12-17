package packagemode

import (
	"context"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/util/validation"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestOsImageEligibleForGuard(t *testing.T) {
	tests := []struct {
		name  string
		image string
		want  bool
	}{
		{name: "When the image is a plain literal it should be eligible", image: "quay.io/org/os:v2", want: true},
		{name: "When the image has no tag it should be eligible", image: "quay.io/org/os", want: true},
		{name: "When the image uses a registry port it should be eligible", image: "quay.io:5000/org/os:v2", want: true},
		{
			name:  "When the image uses a digest it should be eligible",
			image: "quay.io/org/os@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			want:  true,
		},
		{
			name:  "When only the tag is parameterized it should be eligible",
			image: "quay.io/org/os:{{ .metadata.labels.version }}",
			want:  true,
		},
		{
			name:  "When several substitutions appear it should be eligible",
			image: "{{ .metadata.labels.registry }}/org/os:{{ .metadata.labels.version }}",
			want:  true,
		},

		{name: "When the image is empty it should not be eligible", image: "", want: false},
		{name: "When the image is only whitespace it should not be eligible", image: "   ", want: false},
		{
			name:  "When the whole value is guarded by the image-mode helper it should not be eligible",
			image: "{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}",
			want:  false,
		},
		{
			name:  "When the guard uses trim markers it should not be eligible",
			image: "{{- if deviceHasImageMode -}}quay.io/org/os:v2{{- end -}}",
			want:  false,
		},
		{
			name:  "When the guard has no inner spaces it should not be eligible",
			image: "{{if deviceHasImageMode}}quay.io/org/os:v2{{end}}",
			want:  false,
		},
		{
			name:  "When the whole value is guarded by an unrelated condition it should not be eligible",
			image: "{{ if .metadata.labels.tier }}quay.io/org/os:v2{{ end }}",
			want:  false,
		},
		{
			name:  "When the whole value is guarded by a hand-written os mode expression it should not be eligible",
			image: `{{ if eq (getOrDefault .metadata.labels "feature.flightctl.io/os.mode" "image") "image" }}quay.io/org/os:v2{{ end }}`,
			want:  false,
		},
		{
			name:  "When the wrapper has an else branch it should not be eligible",
			image: "{{ if deviceHasImageMode }}quay.io/org/a:v1{{ else }}quay.io/org/b:v2{{ end }}",
			want:  false,
		},
		{
			name:  "When the wrapper has an else if branch it should not be eligible",
			image: "{{ if deviceHasImageMode }}quay.io/org/a:v1{{ else if .metadata.labels.tier }}quay.io/org/b:v2{{ end }}",
			want:  false,
		},
		{
			name:  "When conditionals are nested it should not be eligible",
			image: "{{ if .metadata.labels.tier }}{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}{{ end }}",
			want:  false,
		},
		{
			name:  "When two sibling conditionals appear it should not be eligible",
			image: "{{ if deviceHasImageMode }}quay.io/org/a:v1{{ end }}{{ if deviceHasImageMode }}quay.io/org/b:v2{{ end }}",
			want:  false,
		},
		{
			name:  "When a conditional appears only in the tag it should not be eligible",
			image: "quay.io/org/os:{{ if deviceHasImageMode }}v2{{ end }}",
			want:  false,
		},
		{
			name:  "When the value uses a with block it should not be eligible",
			image: "{{ with .metadata.labels }}quay.io/org/os:v2{{ end }}",
			want:  false,
		},
		{
			name:  "When the value does not parse it should not be eligible",
			image: "{{ if deviceHasImageMode }}quay.io/org/os:v2",
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, osImageEligibleForGuard(tt.image))
		})
	}
}

func TestClassifyFleetForMigration(t *testing.T) {
	withOwner := func(fleet domain.Fleet, owner string) domain.Fleet {
		fleet.Metadata.Owner = lo.ToPtr(owner)
		return fleet
	}
	withCatalogRef := func(fleet domain.Fleet) domain.Fleet {
		if fleet.Spec.Template.Spec.Os == nil {
			fleet.Spec.Template.Spec.Os = &domain.DeviceOsSpec{}
		}
		fleet.Spec.Template.Spec.Os.CatalogItemRef = &domain.CatalogItemRefSpec{
			Catalog: "example-catalog",
			Item:    "example-item",
			Version: "1.0.0",
		}
		return fleet
	}

	tests := []struct {
		name      string
		fleet     domain.Fleet
		want      fleetMigrationDisposition
		wantOwner string
	}{
		{
			name:  "When a fleet carries a literal image it should be transformed",
			fleet: fleetWithImage("a", "quay.io/org/os:v2"),
			want:  dispositionTransform,
		},
		{
			name:  "When a fleet has no OS section it should be skipped",
			fleet: fleetWithImage("a", ""),
			want:  dispositionSkipNoImage,
		},
		{
			name:  "When a fleet names only a catalog item it should be skipped",
			fleet: withCatalogRef(fleetWithImage("a", "")),
			want:  dispositionSkipNoImage,
		},
		{
			name:  "When a fleet carries a catalog item alongside an eligible image it should still be transformed",
			fleet: withCatalogRef(fleetWithImage("a", "quay.io/org/os:v2")),
			want:  dispositionTransform,
		},
		{
			name:  "When a fleet is already guarded it should be skipped",
			fleet: fleetWithImage("a", "{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}"),
			want:  dispositionSkipConditionalImage,
		},
		{
			name:  "When a fleet is guarded by an unrelated condition it should be skipped",
			fleet: fleetWithImage("a", "{{ if .metadata.labels.tier }}quay.io/org/os:v2{{ end }}"),
			want:  dispositionSkipConditionalImage,
		},
		{
			name:      "When a fleet is owned by a resource sync it should be deferred to that owner",
			fleet:     withOwner(fleetWithImage("a", "quay.io/org/os:v2"), "ResourceSync/from-git"),
			want:      dispositionDeferResourceSync,
			wantOwner: "ResourceSync/from-git",
		},
		{
			name:  "When a fleet is owned by another kind it should still be transformed",
			fleet: withOwner(fleetWithImage("a", "quay.io/org/os:v2"), "Fleet/parent"),
			want:  dispositionTransform,
		},
		{
			// Fail closed: an owner that cannot be parsed must not be read as
			// "unowned" and have its template rewritten.
			name:  "When the owner string has no separator it should be skipped as an unknown owner",
			fleet: withOwner(fleetWithImage("a", "quay.io/org/os:v2"), "not-an-owner"),
			want:  dispositionSkipUnknownOwner,
		},
		{
			name:  "When the owner string has too many separators it should be skipped as an unknown owner",
			fleet: withOwner(fleetWithImage("a", "quay.io/org/os:v2"), "ResourceSync/ns/from-git"),
			want:  dispositionSkipUnknownOwner,
		},
		{
			name:  "When the owner string is empty it should be skipped as an unknown owner",
			fleet: withOwner(fleetWithImage("a", "quay.io/org/os:v2"), ""),
			want:  dispositionSkipUnknownOwner,
		},
		{
			name:  "When a fleet with a malformed owner has nothing to migrate it should be skipped for the image",
			fleet: withOwner(fleetWithImage("a", ""), "not-an-owner"),
			want:  dispositionSkipNoImage,
		},
		{
			name:  "When a resource sync owns a fleet with nothing to migrate it should be skipped rather than deferred",
			fleet: withOwner(fleetWithImage("a", ""), "ResourceSync/from-git"),
			want:  dispositionSkipNoImage,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, owner := classifyFleetForMigration(&tt.fleet)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.wantOwner, owner)
		})
	}
}

// resourceSyncOwner keeps its boolean contract for callers that only attribute
// a fleet they have already decided to report. A caller whose next step is a
// write needs the error, which parseResourceSyncOwner supplies.
func TestResourceSyncOwnerContracts(t *testing.T) {
	tests := []struct {
		name      string
		owner     *string
		wantOwner string
		wantOK    bool
		wantErr   bool
	}{
		{name: "When no owner is set it should report no resource sync and no error", owner: nil},
		{
			name:      "When a resource sync owns the fleet it should report that owner",
			owner:     lo.ToPtr("ResourceSync/from-git"),
			wantOwner: "ResourceSync/from-git",
			wantOK:    true,
		},
		{name: "When another kind owns the fleet it should report no resource sync", owner: lo.ToPtr("Fleet/parent")},
		{name: "When the owner has no separator it should report an error", owner: lo.ToPtr("not-an-owner"), wantErr: true},
		{name: "When the owner has too many separators it should report an error", owner: lo.ToPtr("ResourceSync/ns/from-git"), wantErr: true},
		{name: "When the owner is empty it should report an error", owner: lo.ToPtr(""), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			fleet := fleetWithImage("a", "quay.io/org/os:v2")
			fleet.Metadata.Owner = tt.owner

			owner, err := parseResourceSyncOwner(&fleet)
			if tt.wantErr {
				require.Error(err)
			} else {
				require.NoError(err)
				require.Equal(tt.wantOwner, owner)
			}

			gotOwner, gotOK := resourceSyncOwner(&fleet)
			require.Equal(tt.wantOK, gotOK, "the boolean wrapper must stay source-compatible")
			require.Equal(tt.wantOwner, gotOwner)
		})
	}
}

// A fleet whose owner cannot be parsed must reach the skipped counter rather
// than the eligible one, because eligible is what the later write layer acts
// on. The disposition is routed by applyToFleet's existing default branch, so
// this guards against that routing being lost.
//
// Only dispositions that perform no write are exercised here, so the
// assertions stay true once a later layer gives dispositionTransform a write.
// That eligible is still reachable is covered by TestClassifyFleetForMigration.
func TestApplyToFleetCountsAnUnknownOwnerAsSkipped(t *testing.T) {
	tests := []struct {
		name         string
		owner        *string
		wantEligible int
		wantSkipped  int
		wantDeferred int
	}{
		{
			name:        "When the owner is unparseable it should be skipped and not eligible",
			owner:       lo.ToPtr("not-an-owner"),
			wantSkipped: 1,
		},
		{
			name:         "When a resource sync owns the fleet it should be deferred",
			owner:        lo.ToPtr("ResourceSync/from-git"),
			wantDeferred: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)

			task, err := NewPackageModeFleetTemplateMigrationTask(
				fleetservice.NewMockService(gomock.NewController(t)),
				newFakeCheckpoints(), migrationTestConfig(), testLogger())
			require.NoError(err)

			fleet := fleetWithImage("a", "quay.io/org/os:v2")
			fleet.Metadata.Owner = tt.owner

			run := &migrationRun{}
			task.applyToFleet(context.Background(), uuid.New(), run, &fleet)

			require.Equal(1, run.processed)
			require.Equal(tt.wantEligible, run.eligible, "eligible drives the write layer")
			require.Equal(tt.wantSkipped, run.skipped)
			require.Equal(tt.wantDeferred, run.deferred)
		})
	}
}

func TestGuardedOsImageRejection(t *testing.T) {
	// The guard wraps the image in "{{ if deviceHasImageMode }}…{{ end }}".
	guardOverhead := len(guardedOsImage(""))

	ofLength := func(total int) string {
		const prefix = "quay.io/org/"
		const suffix = ":v2"
		return prefix + strings.Repeat("a", total-len(prefix)-len(suffix)) + suffix
	}

	tests := []struct {
		name       string
		image      string
		wantReject bool
	}{
		{
			name:  "When a short image is guarded it should be accepted",
			image: "quay.io/org/os:v2",
		},
		{
			name:  "When the guarded image is exactly at the limit it should be accepted",
			image: ofLength(validation.OciImageReferenceMaxLength - guardOverhead),
		},
		{
			// The image alone is within the limit, so the fleet API accepts
			// it today; only the guarded form is too long.
			name:       "When the guard pushes the image one byte past the limit it should be rejected",
			image:      ofLength(validation.OciImageReferenceMaxLength - guardOverhead + 1),
			wantReject: true,
		},
		{
			name:       "When the image alone already fills the limit it should be rejected once guarded",
			image:      ofLength(validation.OciImageReferenceMaxLength),
			wantReject: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)

			// The unguarded image must be acceptable on its own, otherwise
			// the case is not exercising the guard's own overhead.
			require.Empty(domain.ValidateFleetTemplateOsImage(lo.ToPtr(tt.image), "spec.template.spec.os.image"),
				"the unguarded image must be valid for this case to be meaningful")

			reason := guardedOsImageRejection(tt.image)
			fleet := fleetWithImage("a", tt.image)
			disposition, detail := classifyFleetForMigration(&fleet)

			if !tt.wantReject {
				require.Empty(reason)
				require.Equal(dispositionTransform, disposition)
				return
			}

			require.NotEmpty(reason, "a guarded value the API rejects must be reported")
			require.NotContains(reason, tt.image,
				"the reason is logged, so it must not carry the operator-supplied image")
			require.Equal(dispositionSkipUnguardableImage, disposition,
				"an unguardable fleet must be skipped, not queued for a write that can only be rejected")
			require.Empty(detail, "the classification must not echo the image back")
		})
	}
}

// An unguardable fleet must be counted as skipped and never reach the eligible
// counter, in both normal and dry-run modes.
func TestApplyToFleetCountsAnUnguardableImageAsSkipped(t *testing.T) {
	guardOverhead := len(guardedOsImage(""))
	tooLong := "quay.io/org/" + strings.Repeat("a", validation.OciImageReferenceMaxLength-len("quay.io/org/")-len(":v2")-guardOverhead+1) + ":v2"

	tests := []struct {
		name   string
		dryRun bool
	}{
		{name: "When the fleet is unguardable it should be skipped"},
		{name: "When the fleet is unguardable in dry-run it should be skipped", dryRun: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)

			cfg := migrationTestConfig()
			cfg.DryRun = tt.dryRun
			task, err := NewPackageModeFleetTemplateMigrationTask(
				fleetservice.NewMockService(gomock.NewController(t)),
				newFakeCheckpoints(), cfg, testLogger())
			require.NoError(err)

			fleet := fleetWithImage("a", tooLong)
			run := &migrationRun{}
			task.applyToFleet(context.Background(), uuid.New(), run, &fleet)

			require.Equal(1, run.processed)
			require.Equal(0, run.eligible, "an unguardable fleet must not be counted as eligible")
			require.Equal(1, run.skipped, "an unguardable fleet must be counted as skipped")
			require.Equal(0, run.writes, "an unguardable fleet must not consume a write")
		})
	}
}
