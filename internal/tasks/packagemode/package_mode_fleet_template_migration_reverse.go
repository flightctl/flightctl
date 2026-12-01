package packagemode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	checkpointservice "github.com/flightctl/flightctl/internal/service/checkpoint"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// reverseModeName is the checkpoint mode for one reverse target and run kind.
//
// Every combination of organization, direction, target and live-versus-dry gets
// its own durable key, so a preview cannot be mistaken for progress and a
// rollback to one target cannot suppress a rollback to the other.
func reverseModeName(target OsGuardTarget, dryRun bool) string {
	mode := "reverse-" + string(target)
	if dryRun {
		mode += "-dry"
	}
	return mode
}

// blockedFleet records a fleet whose OS image the reverse rewrite did not
// understand well enough to change, with the reason an operator needs.
type blockedFleet struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// applyReverseToFleet rewrites one fleet's OS image towards the reverse target.
//
// A fleet that already satisfies the target is left alone, so a repeated run
// writes nothing and produces no rollout. A shape the rewrite does not
// understand is recorded as a blocker rather than being guessed at.
func (t *PackageModeFleetTemplateMigrationTask) applyReverseToFleet(ctx context.Context, orgID uuid.UUID, run *migrationRun, fleet *domain.Fleet) {
	name := *fleet.Metadata.Name
	os := fleet.Spec.Template.Spec.Os
	if os == nil || strings.TrimSpace(os.Image) == "" {
		run.skipped++
		return
	}
	if OsGuardSyntaxSatisfiesTarget(os.Image, t.config.ReverseTarget) {
		run.skipped++
		return
	}

	rewrite := RewriteOsGuard(os.Image, t.config.ReverseTarget)
	if rewrite.Blocker != "" {
		run.blocked++
		t.rememberBlocked(run, name, rewrite.Blocker)
		t.log.WithFields(logrus.Fields{
			"org_id": orgID.String(), "fleet": name, "reason": rewrite.Blocker,
		}).Info("Leaving fleet template OS image unchanged")
		return
	}
	if !rewrite.Changed {
		run.skipped++
		return
	}

	// A repository is the source of truth for its fleets, so the edit has to be
	// made there. This is checked only once an edit is known to be needed, so a
	// repository-backed fleet that is already at the target is not reported.
	if owner, ok := resourceSyncOwner(fleet); ok {
		run.deferred++
		t.rememberDeferred(run, name, owner)
		return
	}

	run.eligible++
	if t.config.DryRun {
		t.log.WithFields(logrus.Fields{"org_id": orgID.String(), "fleet": name}).
			Info("Would rewrite fleet template OS image")
		run.skipped++
		return
	}

	// Change only the OS image of the locked row, the way the forward pass
	// does, instead of replacing the whole fleet with the copy taken from the
	// listing. That copy carries a spec, labels, annotations and owner read
	// before the lock, and writing it back would overwrite anything changed
	// since — including everything about a fleet that was deleted and
	// recreated under the same name, which restarts at the same resource
	// version and so passes a version check.
	//
	// Every decision is therefore taken again from the locked row: a fleet
	// that now satisfies the target, is now repository-owned, or whose shape
	// the rewrite no longer understands is left alone rather than rewritten
	// from a stale read. The listing-time decision above only selects
	// candidates.
	//
	// Count the attempt, not the success, so a fleet that keeps conflicting
	// cannot consume the whole poll.
	run.writes++
	var locked lockedReverseOutcome
	result, status := t.fleetSvc.MutateFleetOsImage(ctx, orgID, name,
		func(current *domain.Fleet) (string, bool) {
			// Reset first: the store may invoke the callback again on an
			// optimistic retry, and only the last decision describes the row
			// that was actually written.
			locked = lockedReverseOutcome{}

			currentOs := current.Spec.Template.Spec.Os
			if currentOs == nil || strings.TrimSpace(currentOs.Image) == "" {
				return "", false
			}
			if OsGuardSyntaxSatisfiesTarget(currentOs.Image, t.config.ReverseTarget) {
				return "", false
			}
			// Use the error-aware helper here, as the forward classification
			// does: owner metadata that does not parse is not the same as no
			// owner, and a row whose owner cannot be established must not be
			// rewritten on a guess.
			owner, ownerErr := parseResourceSyncOwner(current)
			if ownerErr != nil {
				locked.blocker = "the fleet owner metadata could not be parsed, so ownership of this template could not be established"
				return "", false
			}
			if owner != "" {
				locked.deferTo = owner
				return "", false
			}
			lockedRewrite := RewriteOsGuard(currentOs.Image, t.config.ReverseTarget)
			if lockedRewrite.Blocker != "" {
				locked.blocker = lockedRewrite.Blocker
				return "", false
			}
			if !lockedRewrite.Changed {
				return "", false
			}
			return lockedRewrite.Image, true
		},
	)
	if status.Code == http.StatusNotFound {
		t.log.WithFields(logrus.Fields{
			"org_id": orgID.String(), "fleet": name,
		}).Debug("Fleet deleted between read and write, skipping rewrite")
		return
	}
	if status.Code >= http.StatusBadRequest {
		run.failed = true
		t.rememberRetry(run, name)
		t.log.WithFields(logrus.Fields{
			"org_id": orgID.String(), "fleet": name, "code": status.Code,
		}).Info("Deferring fleet template rewrite to the next poll")
		return
	}
	if result != nil {
		run.checkpoint.Transformed++
		return
	}
	// Nothing was written. The locked row may simply not have needed the
	// rewrite, but it may also have turned out to belong to a repository or
	// to have a shape this operation cannot change. Those two outcomes have
	// to reach the durable blocker and deferred records: completion clears
	// the forward migration's progress only while both are empty, so losing
	// them here would reset the forward state while a guard is still in
	// place. They are projected only now, once the response confirms the
	// callback ran against a row that was neither missing nor rejected.
	t.recordLockedReverseOutcome(run, orgID, name, locked)
}

// lockedReverseOutcome is what the locked row turned out to be when the
// rewrite declined to write. It carries no fleet state, only the decision.
type lockedReverseOutcome struct {
	// deferTo names the repository that owns the fleet, when one does.
	deferTo string
	// blocker says why the shape of the locked row cannot be changed.
	blocker string
}

// recordLockedReverseOutcome projects a declined locked mutation onto the same
// durable state the listing pass uses, so a fleet that still carries a guard
// is reported rather than silently dropped.
func (t *PackageModeFleetTemplateMigrationTask) recordLockedReverseOutcome(
	run *migrationRun, orgID uuid.UUID, name string, locked lockedReverseOutcome,
) {
	switch {
	case locked.deferTo != "":
		run.deferred++
		t.rememberDeferred(run, name, locked.deferTo)
		t.log.WithFields(logrus.Fields{
			"org_id": orgID.String(), "fleet": name, "owner": locked.deferTo,
		}).Info("Fleet became repository-owned before the rewrite, deferring to its owner")
	case locked.blocker != "":
		run.blocked++
		t.rememberBlocked(run, name, locked.blocker)
		t.log.WithFields(logrus.Fields{
			"org_id": orgID.String(), "fleet": name, "reason": locked.blocker,
		}).Info("Leaving fleet template OS image unchanged")
	default:
		// Nothing to record. Either the locked row needed no change — it has
		// no image, is already at the target, or the rewrite leaves it as it
		// is — or the store itself declined the write because the derived
		// image matched the stored one. None of those leaves a guard behind,
		// so none of them holds completion back.
		run.skipped++
	}
}

// rememberBlocked records a fleet the reverse rewrite will not change, with the
// reason, so the reason survives the poll that found it.
func (t *PackageModeFleetTemplateMigrationTask) rememberBlocked(run *migrationRun, name, reason string) {
	for _, existing := range run.checkpoint.Blocked {
		if existing.Name == name {
			return
		}
	}
	if len(run.checkpoint.Blocked) >= maxPackageModeTemplateMigrationRetries {
		return
	}
	run.checkpoint.Blocked = append(run.checkpoint.Blocked, blockedFleet{Name: name, Reason: reason})
}

// shouldResetForwardState reports whether a finished reverse run should clear
// the forward migration's progress for this organization.
//
// Only a live rollback all the way to the literal image does so, and only when
// nothing was left blocked or deferred. Such a fleet still has a conditional
// OS image, whether or not that conditional is an OS-mode guard, so the
// organization is not back to the shape it had before guards existed. Clearing
// the forward state lets a later, deliberate roll forward reapply guards from
// the start. An undo and a dry run never clear it.
func (t *PackageModeFleetTemplateMigrationTask) shouldResetForwardState(run *migrationRun) bool {
	return t.config.Reverse &&
		t.config.ReverseTarget == OsGuardTargetLiteral &&
		!t.config.DryRun &&
		len(run.checkpoint.Blocked) == 0 &&
		len(run.checkpoint.Deferred) == 0
}

// resetForwardCheckpoint returns the forward migration for one organization to
// its unstarted state.
func (t *PackageModeFleetTemplateMigrationTask) resetForwardCheckpoint(ctx context.Context, orgID uuid.UUID) error {
	writeCtx, writeCancel := context.WithTimeout(context.WithoutCancel(ctx), packageModeTemplateMigrationPersistTimeout)
	defer writeCancel()
	return ResetForwardOsGuardScan(writeCtx, t.checkpoints, orgID)
}

// ResetForwardOsGuardScan returns one organization's forward migration to its
// unstarted state, so the next run scans every fleet again.
//
// It writes a single checkpoint and is idempotent: running it twice leaves the
// same state as running it once. It touches only the live forward state of
// orgID, so a preview, a rollback, and every other organization are unaffected.
//
// Nothing is quiesced by this call. Reset while the migration is running and
// the run in progress will write its own progress over the reset.
func ResetForwardOsGuardScan(ctx context.Context, checkpoints checkpointservice.Service, orgID uuid.UUID) error {
	fresh := packageModeMigrationCheckpoint{
		Version: packageModeTemplateMigrationVersion,
		Phase:   packageModeMigrationPending,
	}
	encoded, err := json.Marshal(fresh)
	if err != nil {
		return err
	}
	key := packageModeMigrationCheckpointKey(orgID, packageModeMigrationModeLive)
	if status := checkpoints.SetCheckpoint(ctx, packageModeTemplateMigrationConsumer, key, encoded); status.Code >= http.StatusBadRequest {
		return fmt.Errorf("resetting the forward migration checkpoint returned %d: %s", status.Code, status.Message)
	}
	return nil
}

// defaultOsGuardMaxPolls bounds a run driven to completion, so a fleet that
// never settles cannot loop forever.
const defaultOsGuardMaxPolls = 1000

// OsGuardRunSummary is what one run driven to completion did.
type OsGuardRunSummary struct {
	Polls       int
	Transformed int
	Complete    bool
	Blocked     []OsGuardBlocker
	Deferred    []OsGuardBlocker
	Retrying    []string
}

// RunToCompletion polls until the run completes, stops making progress, or
// runs out of polls.
//
// Each poll is bounded exactly as a periodic poll is, so a run started from a
// command line applies the same batch size and time budget as the scheduled
// one and resumes from the same durable checkpoint.
func (t *PackageModeFleetTemplateMigrationTask) RunToCompletion(ctx context.Context, orgID uuid.UUID, maxPolls int) (OsGuardRunSummary, error) {
	if maxPolls < 1 {
		maxPolls = defaultOsGuardMaxPolls
	}
	var summary OsGuardRunSummary
	// The last two fingerprints. Stopping needs both of them to match the
	// current one, see the comparison below.
	var previous, beforePrevious string

	for summary.Polls < maxPolls {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		summary.Polls++
		if err := t.poll(ctx, orgID); err != nil {
			return summary, err
		}
		checkpoint, err := t.loadCheckpoint(ctx, orgID)
		if err != nil {
			return summary, err
		}
		summary.absorb(checkpoint)
		if checkpoint.Phase == packageModeMigrationComplete {
			summary.Complete = true
			return summary, nil
		}
		encoded, err := json.Marshal(progressFingerprint(checkpoint))
		if err != nil {
			return summary, err
		}
		// A poll whose write budget is spent by retries never reaches its scan
		// phase, so it can leave the durable state exactly as the previous
		// poll left it while fleets are still pending. Because ScanFirst
		// alternates, one repeat only shows that a single phase order
		// achieved nothing. Requiring the state to repeat across a full
		// scan-and-retry alternation stops a run that genuinely cannot
		// progress without ending one that a scan-first poll would advance.
		current := string(encoded)
		if current == previous && current == beforePrevious {
			return summary, fmt.Errorf("the run stopped making progress after %d polls", summary.Polls)
		}
		beforePrevious, previous = previous, current
	}
	return summary, fmt.Errorf("the run did not finish within %d polls", maxPolls)
}

// progressFingerprint is the durable state with the fairness flag removed.
//
// That flag alternates on every poll so that scanning and retrying take turns.
// Comparing it would make two consecutive polls differ even when neither
// achieved anything, which would stop a stalled run from ever being noticed.
func progressFingerprint(checkpoint packageModeMigrationCheckpoint) packageModeMigrationCheckpoint {
	checkpoint.ScanFirst = false
	return checkpoint
}

func (s *OsGuardRunSummary) absorb(checkpoint packageModeMigrationCheckpoint) {
	s.Transformed = checkpoint.Transformed
	s.Retrying = checkpoint.Retry

	s.Blocked = nil
	for _, blocked := range checkpoint.Blocked {
		s.Blocked = append(s.Blocked, OsGuardBlocker{Name: blocked.Name, Reason: blocked.Reason})
	}
	s.Deferred = nil
	for _, deferred := range checkpoint.Deferred {
		s.Deferred = append(s.Deferred, OsGuardBlocker{Name: deferred.Name, Owner: deferred.Owner})
	}
}
