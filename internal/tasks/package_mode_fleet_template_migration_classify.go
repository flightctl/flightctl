package tasks

import (
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/internal/util/validation"
)

// fleetMigrationDisposition is what the migration will do with one fleet.
type fleetMigrationDisposition int

const (
	// dispositionTransform means the fleet's OS image should be guarded.
	dispositionTransform fleetMigrationDisposition = iota
	// dispositionSkipNoImage means the fleet names no OS image to guard. A fleet
	// that selects its OS through a catalog item reference lands here, because
	// the image string is what the guard wraps.
	dispositionSkipNoImage
	// dispositionSkipConditionalImage means the image is already conditional, so
	// wrapping it again would change nothing an operator wants and would nest a
	// conditional the API does not accept.
	dispositionSkipConditionalImage
	// dispositionSkipUnguardableImage means the image itself could be guarded,
	// but the guarded value the migration would write is not one the fleet API
	// accepts, so the write could only ever be rejected.
	dispositionSkipUnguardableImage
	// dispositionDeferResourceSync means a repository is the source of truth for
	// this fleet, so the change has to be made there instead.
	dispositionDeferResourceSync
	// dispositionSkipUnknownOwner means the fleet carries owner metadata that
	// does not parse, so who owns the fleet cannot be established. Rewriting
	// the template of a fleet whose owner is unknown risks overwriting a value
	// another controller is the source of truth for, so the fleet is left
	// alone. Like the other skip dispositions it is counted as skipped by the
	// caller's default branch.
	dispositionSkipUnknownOwner
)

// classifyFleetForMigration decides what to do with one fleet, returning the
// owning resource's identity when the fleet is deferred.
//
// The image predicates run before the ownership check so that a repository-
// backed fleet with nothing to migrate is not reported to its owner as work.
func classifyFleetForMigration(fleet *domain.Fleet) (fleetMigrationDisposition, string) {
	os := fleet.Spec.Template.Spec.Os
	if os == nil || strings.TrimSpace(os.Image) == "" {
		return dispositionSkipNoImage, ""
	}
	if !osImageEligibleForGuard(os.Image) {
		return dispositionSkipConditionalImage, ""
	}
	if guardedOsImageRejection(os.Image) != "" {
		return dispositionSkipUnguardableImage, ""
	}
	if owner, ok := resourceSyncOwner(fleet); ok {
		return dispositionDeferResourceSync, owner
	}
	if _, err := parseResourceSyncOwner(fleet); err != nil {
		// Fail closed. An owner that cannot be parsed is not the same as no
		// owner: rewriting the template of a fleet whose owner cannot be
		// established risks overwriting a value another controller is the
		// source of truth for. The owner string is deliberately not returned,
		// because it is unvalidated input and the fleet name already
		// identifies the row an operator has to look at.
		return dispositionSkipUnknownOwner, ""
	}
	return dispositionTransform, ""
}

// resourceSyncOwner reports whether a fleet is owned by a resource sync, and by
// which one. Ownership is the "kind/name" owner string the sync reconciler
// writes, which is this repository's ownership model.
//
// Owner metadata that does not parse is reported as "not owned by a resource
// sync", which is the right answer for a caller that only wants to attribute a
// fleet it has already decided to report. A caller whose next step is a write
// must also consult parseResourceSyncOwner and refuse to write when it errors.
func resourceSyncOwner(fleet *domain.Fleet) (string, bool) {
	owner, err := parseResourceSyncOwner(fleet)
	if err != nil || owner == "" {
		return "", false
	}
	return owner, true
}

// parseResourceSyncOwner returns the identity of the resource sync that owns a
// fleet, an empty string when no resource sync owns it, or an error when the
// owner metadata cannot be parsed at all.
//
// The distinction matters for callers that write: "no resource sync owns this"
// and "who owns this cannot be determined" must not lead to the same decision.
func parseResourceSyncOwner(fleet *domain.Fleet) (string, error) {
	if fleet.Metadata.Owner == nil {
		return "", nil
	}
	kind, name, err := util.GetResourceOwner(fleet.Metadata.Owner)
	if err != nil {
		return "", err
	}
	if kind != domain.ResourceSyncKind {
		return "", nil
	}
	return domain.ResourceSyncKind + "/" + name, nil
}

// osImageEligibleForGuard reports whether a fleet template OS image can be
// wrapped in a conditional.
//
// Only a value made of literal text and simple substitutions can be wrapped. A
// value that already contains template control flow is left alone, whether the
// condition has anything to do with OS mode or not: wrapping it would nest one
// conditional inside another, which the fleet API rejects, and an operator who
// wrote a condition already decided which devices get the image. A value that
// does not parse is left alone for the same reason — nothing can be concluded
// about it, and wrapping it could only make it worse.
//
// Substitutions themselves stay eligible, so a parameterized tag is still
// guarded.
func osImageEligibleForGuard(image string) bool {
	if strings.TrimSpace(image) == "" {
		return false
	}
	parsed, err := template.New("osimage").Option("missingkey=zero").Funcs(domain.GetGoTemplateFuncMap()).Parse(image)
	if err != nil {
		return false
	}
	if parsed.Root == nil {
		return false
	}
	for _, node := range parsed.Root.Nodes {
		switch node.(type) {
		case *parse.TextNode, *parse.ActionNode:
			// Literal text and a substitution are both safe to wrap.
		default:
			// Anything else is control flow: an if with or without an else, a
			// range, a with, or a nested template.
			return false
		}
	}
	return true
}

// guardedOsImageRejection reports a short reason why the fleet API would
// reject the guarded form of an image, or an empty string when it would accept
// it.
//
// The guard adds a fixed wrapper around the image, so a value the API accepts
// on its own can exceed the maximum reference length once wrapped. Without
// this check the migration writes the wrapped value, the API answers 400, the
// fleet is queued for retry, and the next poll recomputes and submits exactly
// the same rejected value. The fleet is never guarded, the retry never ends,
// and because the run is marked failed the organization's pass can never
// complete. Checking first lets the fleet be skipped and reported, so the rest
// of the organization still finishes.
//
// The guarded value is run through the validator the write path itself
// applies, so the pre-check and the write cannot disagree, but only a fixed
// phrase is returned. The validator embeds the rejected value in its message,
// and that value is operator-supplied template text that does not belong in a
// log line.
func guardedOsImageRejection(image string) string {
	guarded := guardedOsImage(image)
	if len(guarded) > validation.OciImageReferenceMaxLength {
		return "the guarded OS image is longer than an OS image reference may be"
	}
	if errs := domain.ValidateFleetTemplateOsImage(&guarded, "spec.template.spec.os.image"); len(errs) > 0 {
		return "the guarded OS image is not a value the fleet API accepts"
	}
	return ""
}

// guardedOsImage wraps a fleet template OS image so that it renders only for a
// device that can apply an OS image, and renders empty otherwise.
//
// The original value is preserved byte for byte inside the guard, so an
// existing substitution keeps working and nothing but the wrapper is added.
// guardedOsImageRejection reports a short reason why the fleet API would
// reject the guarded form of an image, or an empty string when it would accept
// it.
//
// The guard adds a fixed wrapper around the image, so a value the API accepts
// on its own can exceed the maximum reference length once wrapped. Without
// this check the migration writes the wrapped value, the API answers 400, the
// fleet is queued for retry, and the next poll recomputes and submits exactly
// the same rejected value. The fleet is never guarded, the retry never ends,
// and because the run is marked failed the organization's pass can never
// complete. Checking first lets the fleet be skipped and reported, so the rest
// of the organization still finishes.
//
// The guarded value is run through the validator the write path itself
// applies, so the pre-check and the write cannot disagree, but only a fixed
// phrase is returned. The validator embeds the rejected value in its message,
// and that value is operator-supplied template text that does not belong in a
// log line.
func guardedOsImageRejection(image string) string {
	guarded := guardedOsImage(image)
	if len(guarded) > validation.OciImageReferenceMaxLength {
		return "the guarded OS image is longer than an OS image reference may be"
	}
	if errs := domain.ValidateFleetTemplateOsImage(&guarded, "spec.template.spec.os.image"); len(errs) > 0 {
		return "the guarded OS image is not a value the fleet API accepts"
	}
	return ""
}

func guardedOsImage(image string) string {
	return "{{ if " + domain.DeviceHasImageModeFunc + " }}" + image + "{{ end }}"
}
