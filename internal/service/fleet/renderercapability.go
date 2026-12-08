package fleet

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/renderercapability"
)

// admitGatedTemplateFuncs refuses a fleet template that introduces a call to a
// template function the running renderers cannot all evaluate.
//
// current is the template already stored, or nil when the fleet is being
// created. Callers pass the version the write is actually replacing, so the
// comparison is made against the same state the mutation commits against and
// a concurrent change is still caught by the usual resource version check.
//
// A template that calls nothing gated is admitted without consulting the gate
// at all, so ordinary fleet operations are unaffected by a closed gate. A
// template whose gated calls are already stored, unchanged and in the same
// fields, is also admitted: the fleets that already carry a call must stay
// editable, and must stay removable, while the gate is closed.
func (h *ServiceHandler) admitGatedTemplateFuncs(ctx context.Context, current, incoming *domain.DeviceSpec) domain.Status {
	submitted, err := domain.FindGatedFuncUses(incoming)
	if err != nil {
		return domain.StatusBadRequest(err.Error())
	}
	if len(submitted) == 0 {
		return domain.StatusOK()
	}

	stored, err := domain.FindGatedFuncUses(current)
	if err != nil {
		return domain.StatusBadRequest(err.Error())
	}

	added := domain.NewGatedFuncUses(stored, submitted)
	if len(added) == 0 {
		return domain.StatusOK()
	}

	for _, name := range distinctFuncs(added) {
		capability, gated := renderercapability.CapabilityForTemplateFunc(name)
		if !gated {
			continue
		}
		assessment := h.rendererCapabilities.Assess(ctx, capability)
		if assessment.Enabled {
			continue
		}
		return domain.StatusBadRequest(gatedFuncRejection(name, added, assessment.Reason))
	}
	return domain.StatusOK()
}

func distinctFuncs(uses []domain.GatedFuncUse) []string {
	seen := map[string]struct{}{}
	var names []string
	for _, use := range uses {
		if _, ok := seen[use.Func]; ok {
			continue
		}
		seen[use.Func] = struct{}{}
		names = append(names, use.Func)
	}
	sort.Strings(names)
	return names
}

// gatedFuncRejection explains the refusal and what makes it go away.
//
// It names the fields that carry the new call so the submitter can find them,
// states the evidence that is missing, and says that no action is needed
// beyond completing the rollout, so nobody goes looking for a switch to flip.
func gatedFuncRejection(name string, added []domain.GatedFuncUse, reason string) string {
	var paths []string
	for _, use := range added {
		if use.Func == name {
			paths = append(paths, "spec.template.spec."+use.Path)
		}
	}
	sort.Strings(paths)
	return fmt.Sprintf(
		"the fleet template introduces a call to the %q template function at %s, which not every running service can evaluate yet: %s. "+
			"This clears itself once every service has been upgraded; no configuration change is needed. "+
			"Until then, submit the template without that function, or edit the fleet without changing the fields that already use it.",
		name, strings.Join(paths, ", "), reason)
}
