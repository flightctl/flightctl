package packagemode

import (
	"context"

	"github.com/flightctl/flightctl/internal/renderercapability"
)

// WithRendererCapabilityGate makes the forward migration wait until every
// running renderer can evaluate the OS-mode helper it writes into fleet
// templates.
//
// The gate is consulted at the top of every poll, before the run reads a
// checkpoint, lists a fleet or writes anything, so a paused run leaves no
// trace and resumes exactly where it stopped once the gate opens.
//
// This is not the only thing standing between a closed gate and a guarded
// fleet. Every write the run makes goes through the fleet service, which
// refuses a template that introduces a call to a gated function whatever the
// caller is. That check is the one that enforces the rule; this one keeps the
// run from doing work whose writes would only be refused, and keeps it from
// churning a checkpoint while it waits.
//
// Only the forward direction is gated. A reverse run removes calls to the
// helper, which is precisely what a deployment that cannot evaluate it needs,
// so it must stay available while the gate is closed.
func WithRendererCapabilityGate(gate renderercapability.Gate) PackageModeTemplateMigrationOption {
	return func(t *PackageModeFleetTemplateMigrationTask) {
		t.rendererCapabilities = gate
	}
}

// rendererSupportsGuard reports whether the guard this run writes can be
// evaluated by every running renderer.
//
// A run with no gate wired is not held back here, because the fleet service
// still refuses every write that would introduce a call the renderers cannot
// evaluate.
func (t *PackageModeFleetTemplateMigrationTask) rendererSupportsGuard(ctx context.Context) (bool, string) {
	if t.config.Reverse || t.rendererCapabilities == nil {
		return true, ""
	}
	assessment := t.rendererCapabilities.Assess(ctx, renderercapability.CapabilityDeviceHasImageMode)
	return assessment.Enabled, assessment.Reason
}
