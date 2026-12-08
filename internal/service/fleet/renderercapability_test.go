package fleet

import (
	"context"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/renderercapability"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// stubGate is a renderer capability gate whose answer the test fixes.
type stubGate struct {
	enabled bool
	asked   int
}

func (g *stubGate) Assess(context.Context, string) renderercapability.Assessment {
	g.asked++
	if g.enabled {
		return renderercapability.Assessment{Enabled: true}
	}
	return renderercapability.Assessment{
		Enabled: false,
		Reason:  "flightctl-worker (flightctl-worker-old) did not report renderer support",
	}
}

func (g *stubGate) Enabled(ctx context.Context, capability string) bool {
	return g.Assess(ctx, capability).Enabled
}

const (
	guardedImage        = "{{ if deviceHasImageMode }}quay.io/org/img:1{{ end }}"
	otherGuardedImage   = "{{ if deviceHasImageMode }}quay.io/org/img:2{{ end }}"
	predicateGuardImage = `{{ if ne (getOrDefault $.metadata.labels "feature.flightctl.io/os.mode" "") "package" }}quay.io/org/img:1{{ end }}`
	plainImage          = "quay.io/org/img:1"
)

func newGatedHandler(enabled bool) (*ServiceHandler, *fakeFleetStore, *stubGate) {
	fakeStore := newFakeFleetStore()
	gate := &stubGate{enabled: enabled}
	handler := NewServiceHandler(fakeStore, nil, &fakeEventsService{}, logrus.New(),
		WithRendererCapabilityGate(gate))
	return handler, fakeStore, gate
}

func gatedFleet(name, image string) domain.Fleet {
	fleet := createTestFleet(name, nil)
	fleet.Spec.Template.Spec.Os = &domain.DeviceOsSpec{Image: image}
	return fleet
}

// TestCreateFleetIsGatedOnRendererSupport covers the hard rejection and the
// message the submitter sees.
func TestCreateFleetIsGatedOnRendererSupport(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()

	t.Run("When no running renderer supports the function it should reject the create", func(t *testing.T) {
		handler, _, gate := newGatedHandler(false)

		_, status := handler.CreateFleet(ctx, orgID, gatedFleet("f", guardedImage))

		require.Equal(t, statusBadRequestCode, status.Code)
		require.Contains(t, status.Message, "deviceHasImageMode")
		require.Contains(t, status.Message, "spec.template.spec.os.image")
		require.Contains(t, status.Message, "did not report renderer support")
		require.Contains(t, status.Message, "no configuration change is needed")
		require.Equal(t, 1, gate.asked)
	})

	t.Run("When every running renderer supports the function it should accept the create", func(t *testing.T) {
		handler, _, _ := newGatedHandler(true)

		_, status := handler.CreateFleet(ctx, orgID, gatedFleet("f", guardedImage))

		require.Equal(t, statusCreatedCode, status.Code)
	})
}

// TestUngatedTemplatesAreUnaffectedByAClosedGate covers the requirement that
// ordinary fleet work keeps running while the capability is off, including
// the rollback's inline predicate form, which needs no gated function.
func TestUngatedTemplatesAreUnaffectedByAClosedGate(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()

	for name, image := range map[string]string{
		"a plain image":             plainImage,
		"the inline predicate form": predicateGuardImage,
	} {
		t.Run("When the template is "+name+" it should be accepted while the gate is closed", func(t *testing.T) {
			handler, _, gate := newGatedHandler(false)

			_, status := handler.CreateFleet(ctx, orgID, gatedFleet("f", image))

			require.Equal(t, statusCreatedCode, status.Code)
			require.Zero(t, gate.asked, "a template calling nothing gated never consults the gate")
		})
	}
}

// TestStoredGuardedFleetsAreNotStranded covers the exemption: a fleet that
// already carries the call must stay editable and reversible while the gate
// is closed, without that exemption letting a new call in.
func TestStoredGuardedFleetsAreNotStranded(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()

	// Store a guarded fleet while the gate is open, as the forward migration
	// would have done before the deployment was rolled back.
	seed := func(t *testing.T) (*ServiceHandler, *fakeFleetStore, *stubGate) {
		t.Helper()
		handler, store, gate := newGatedHandler(true)
		_, status := handler.CreateFleet(ctx, orgID, gatedFleet("f", guardedImage))
		require.Equal(t, statusCreatedCode, status.Code)
		gate.enabled = false
		gate.asked = 0
		return handler, store, gate
	}

	t.Run("When an unrelated field changes and the guarded field does not it should be accepted", func(t *testing.T) {
		handler, _, _ := seed(t)

		update := gatedFleet("f", guardedImage)
		update.Metadata.Labels = &map[string]string{"team": "edge"}

		_, status := handler.ReplaceFleet(ctx, orgID, "f", update, false)
		require.Equal(t, statusSuccessCode, status.Code)
	})

	t.Run("When the call is rewritten into the inline predicate it should be accepted", func(t *testing.T) {
		handler, _, _ := seed(t)

		_, status := handler.ReplaceFleet(ctx, orgID, "f", gatedFleet("f", predicateGuardImage), false)
		require.Equal(t, statusSuccessCode, status.Code, "the rollback must stay possible while the gate is closed")
	})

	t.Run("When the call is removed entirely it should be accepted", func(t *testing.T) {
		handler, _, _ := seed(t)

		_, status := handler.ReplaceFleet(ctx, orgID, "f", gatedFleet("f", plainImage), false)
		require.Equal(t, statusSuccessCode, status.Code)
	})

	t.Run("When the guarded value is edited it should be rejected", func(t *testing.T) {
		handler, _, _ := seed(t)

		_, status := handler.ReplaceFleet(ctx, orgID, "f", gatedFleet("f", otherGuardedImage), false)
		require.Equal(t, statusBadRequestCode, status.Code)
	})

	t.Run("When the call is duplicated into another field it should be rejected", func(t *testing.T) {
		handler, _, _ := seed(t)

		update := gatedFleet("f", guardedImage)
		update.Spec.Template.Spec.Systemd = &struct {
			MatchPatterns *[]string `json:"matchPatterns,omitempty"`
		}{MatchPatterns: lo.ToPtr([]string{guardedImage})}

		_, status := handler.ReplaceFleet(ctx, orgID, "f", update, false)
		require.Equal(t, statusBadRequestCode, status.Code)
	})

	t.Run("When the call moves to another field it should be rejected", func(t *testing.T) {
		handler, _, _ := seed(t)

		update := gatedFleet("f", plainImage)
		update.Spec.Template.Spec.Systemd = &struct {
			MatchPatterns *[]string `json:"matchPatterns,omitempty"`
		}{MatchPatterns: lo.ToPtr([]string{guardedImage})}

		_, status := handler.ReplaceFleet(ctx, orgID, "f", update, false)
		require.Equal(t, statusBadRequestCode, status.Code)
	})
}

// TestReplaceFleetRequireExistingIsGated covers the chokepoint the migration
// tasks write through, which is the last check before a write lands.
func TestReplaceFleetRequireExistingIsGated(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()

	handler, _, gate := newGatedHandler(true)
	_, status := handler.CreateFleet(ctx, orgID, gatedFleet("f", plainImage))
	require.Equal(t, statusCreatedCode, status.Code)

	gate.enabled = false
	_, status = handler.ReplaceFleetRequireExisting(ctx, orgID, "f", gatedFleet("f", guardedImage))
	require.Equal(t, statusBadRequestCode, status.Code,
		"a write that introduces the call is refused however it arrives")

	gate.enabled = true
	_, status = handler.ReplaceFleetRequireExisting(ctx, orgID, "f", gatedFleet("f", guardedImage))
	require.Equal(t, statusSuccessCode, status.Code)
}

func TestPatchFleetIsGated(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()

	handler, _, gate := newGatedHandler(true)
	_, status := handler.CreateFleet(ctx, orgID, gatedFleet("f", plainImage))
	require.Equal(t, statusCreatedCode, status.Code)
	gate.enabled = false

	patch := domain.PatchRequest{{
		Op:    "replace",
		Path:  "/spec/template/spec/os/image",
		Value: lo.ToPtr(any(guardedImage)),
	}}
	_, status = handler.PatchFleet(ctx, orgID, "f", patch, false)
	require.Equal(t, statusBadRequestCode, status.Code)
	require.Contains(t, status.Message, "deviceHasImageMode")
}

// TestHandlerWithoutAGateRefusesGatedCalls covers the fail-closed default: a
// handler that was never given a way to establish renderer support does not
// assume support.
func TestHandlerWithoutAGateRefusesGatedCalls(t *testing.T) {
	handler, _, _ := newTestHandler()

	_, status := handler.CreateFleet(context.Background(), uuid.New(), gatedFleet("f", guardedImage))

	require.Equal(t, statusBadRequestCode, status.Code)
	require.Contains(t, status.Message, "not given a way to establish")
}

// TestResourceSyncPathIsGated covers the writer that does not come through
// HTTP. ResourceSync applies fleet documents from git with ReplaceFleet,
// setting an owner and not enforcing ownership, so it must meet the same
// refusal as a user submission rather than slipping past it.
func TestResourceSyncPathIsGated(t *testing.T) {
	ctx := context.Background()
	orgID := uuid.New()
	owner := "ResourceSync/from-git"

	handler, _, gate := newGatedHandler(false)

	fromGit := gatedFleet("f", guardedImage)
	SanitizeFleet(&fromGit)
	fromGit.Metadata.Owner = &owner

	_, status := handler.ReplaceFleet(ctx, orgID, "f", fromGit, false)
	require.Equal(t, statusBadRequestCode, status.Code)
	require.Contains(t, status.Message, "deviceHasImageMode")
	require.NotZero(t, gate.asked)

	// Once every renderer supports it, the same document is accepted.
	gate.enabled = true
	_, status = handler.ReplaceFleet(ctx, orgID, "f", fromGit, false)
	require.Equal(t, statusCreatedCode, status.Code)
}

// TestGatedAdmissionDoesNotWidenTheAcceptedFields confirms the gate only ever
// refuses: a template that the validator rejects on its own is still
// rejected, and for its own reason, when the capability is on.
func TestGatedAdmissionDoesNotWidenTheAcceptedFields(t *testing.T) {
	handler, _, _ := newGatedHandler(true)

	_, status := handler.CreateFleet(context.Background(), uuid.New(),
		gatedFleet("f", "{{ if bogusFunc }}quay.io/org/img:1{{ end }}"))

	require.Equal(t, statusBadRequestCode, status.Code)
	require.NotContains(t, status.Message, "not every running renderer")
}
