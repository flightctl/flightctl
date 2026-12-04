package packagemode

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

// PackageModeTemplateMigrationOption configures optional task behavior.
type PackageModeTemplateMigrationOption func(*PackageModeFleetTemplateMigrationTask)

// WithPackageModeMemberProbe makes the forward migration confirm that a fleet
// actually owns a package-mode device before it guards the fleet's template.
//
// Without it, every eligible fleet is guarded. That is correct but writes a
// fleet whose members can all apply an OS image, and each write produces a
// template version and a rollout that changes nothing those devices receive.
func WithPackageModeMemberProbe(deviceSvc deviceservice.Service) PackageModeTemplateMigrationOption {
	return func(t *PackageModeFleetTemplateMigrationTask) {
		t.deviceSvc = deviceSvc
	}
}

// hasPackageModeMember reports whether a fleet owns at least one device that
// the guard would protect.
//
// The query asks for a single device matching the fleet's owner reference and
// the server-managed OS-mode label, both of which are indexed, so its cost
// does not grow with the size of the fleet. It is scoped to orgID, so one
// organization's devices never answer another organization's question.
//
// Membership is read at the moment of the poll. A fleet whose first
// package-mode device enrolls after the migration has completed is not
// revisited, because the migration is one-shot; guarding it then requires an
// explicit rerun.
func (t *PackageModeFleetTemplateMigrationTask) hasPackageModeMember(ctx context.Context, orgID uuid.UUID, fleetName string) (bool, error) {
	devices, status := t.deviceSvc.ListDevices(ctx, orgID, domain.ListDevicesParams{
		FieldSelector: lo.ToPtr("metadata.owner=" + util.ResourceOwner(domain.FleetKind, fleetName)),
		LabelSelector: lo.ToPtr(osModeLabelKey + "=" + string(domain.OsModePackage)),
		Limit:         lo.ToPtr(int32(1)),
	}, nil)
	if status.Code >= http.StatusBadRequest {
		return false, fmt.Errorf("listing package-mode members returned %d: %s", status.Code, status.Message)
	}
	if devices == nil {
		// An answerless success cannot be read as "no package-mode member":
		// that would leave a fleet unguarded on the strength of a failure.
		return false, errors.New("listing package-mode members returned no result")
	}
	return len(devices.Items) > 0, nil
}
