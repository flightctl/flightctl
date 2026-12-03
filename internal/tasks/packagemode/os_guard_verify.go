package packagemode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"

	"github.com/flightctl/flightctl/internal/domain"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

// OsGuardBlocker is one fleet that does not have the OS image form a target
// asks for, with the owner that has to act when the fleet is not ours to edit.
type OsGuardBlocker struct {
	Name   string
	Syntax OsGuardSyntax
	Owner  string
	Reason string
}

// OsGuardVerifyReport is the result of a read-only scan of one organization's
// fleet templates.
//
// It is produced by reading the fleets themselves, never by reading what a
// previous run recorded, so it reports the state of the world rather than the
// state of a run.
type OsGuardVerifyReport struct {
	Target   OsGuardTarget
	Scanned  int
	Counts   map[OsGuardSyntax]int
	Blockers []OsGuardBlocker
	// Incomplete is true when the scan did not reach the end of the listing.
	Incomplete bool
	Err        error
}

// Clean reports whether the organization is fully at the target.
//
// A scan that could not be finished is never clean, and neither is one that
// named any fleet, including a fleet left to its repository: in both cases
// fleets that are not at the target may still exist.
func (r OsGuardVerifyReport) Clean() bool {
	return !r.Incomplete && r.Err == nil && len(r.Blockers) == 0
}

// VerifyOsGuards scans every fleet in one organization and reports whether
// their OS images already have the form target asks for.
func VerifyOsGuards(ctx context.Context, fleetSvc fleetservice.Service, orgID uuid.UUID, target OsGuardTarget, pageSize int32) OsGuardVerifyReport {
	report := OsGuardVerifyReport{Target: target, Counts: map[OsGuardSyntax]int{}}
	if pageSize < 1 {
		pageSize = 1
	}

	var cursor *string
	for {
		if err := ctx.Err(); err != nil {
			report.Incomplete = true
			report.Err = err
			return report
		}

		fleets, status := fleetSvc.ListFleets(ctx, orgID, domain.ListFleetsParams{
			Limit:    lo.ToPtr(pageSize),
			Continue: cloneString(cursor),
		})
		if status.Code >= http.StatusBadRequest {
			report.Incomplete = true
			report.Err = fmt.Errorf("fleet listing returned %d: %s", status.Code, status.Message)
			return report
		}

		for i := range fleets.Items {
			fleet := &fleets.Items[i]
			if fleet.Metadata.Name == nil {
				continue
			}
			report.Scanned++
			report.record(fleet, target)
		}

		next := fleets.Metadata.Continue
		if next == nil {
			break
		}
		if cursor != nil && *next == *cursor {
			report.Incomplete = true
			report.Err = errors.New("fleet listing did not advance its cursor")
			return report
		}
		cursor = cloneString(next)
	}

	sort.Slice(report.Blockers, func(i, j int) bool { return report.Blockers[i].Name < report.Blockers[j].Name })
	return report
}

func (r *OsGuardVerifyReport) record(fleet *domain.Fleet, target OsGuardTarget) {
	var image string
	if os := fleet.Spec.Template.Spec.Os; os != nil {
		image = os.Image
	}
	syntax := ClassifyOsGuardSyntax(image)
	r.Counts[syntax]++
	if OsGuardSyntaxSatisfiesTarget(image, target) {
		return
	}

	blocker := OsGuardBlocker{Name: *fleet.Metadata.Name, Syntax: syntax}
	if owner, ok := resourceSyncOwner(fleet); ok {
		blocker.Owner = owner
	}
	if rewrite := RewriteOsGuard(image, target); rewrite.Blocker != "" {
		blocker.Reason = rewrite.Blocker
	} else {
		blocker.Reason = fmt.Sprintf("the OS image is %s, which does not satisfy the %s target", syntax, target)
	}
	r.Blockers = append(r.Blockers, blocker)
}
