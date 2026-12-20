package packagemode

import (
	"fmt"
	"sort"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/util/validation"
)

// OsGuardTarget is the form a fleet template OS image is rewritten into.
type OsGuardTarget string

const (
	// OsGuardTargetPredicate replaces calls to the OS-mode helper function with
	// an inline expression that selects the same devices, so a renderer that
	// does not register the helper can still evaluate the template.
	OsGuardTargetPredicate OsGuardTarget = "predicate"
	// OsGuardTargetLiteral removes a recognized OS-mode guard entirely, so the
	// image is emitted for every device as it was before the guard was added.
	OsGuardTargetLiteral OsGuardTarget = "literal"
)

// ParseOsGuardTarget resolves a target name, rejecting anything else so a
// mistyped value cannot silently select a different rewrite.
func ParseOsGuardTarget(s string) (OsGuardTarget, error) {
	switch OsGuardTarget(s) {
	case OsGuardTargetPredicate:
		return OsGuardTargetPredicate, nil
	case OsGuardTargetLiteral:
		return OsGuardTargetLiteral, nil
	default:
		return "", fmt.Errorf("unknown OS guard target %q, expected %q or %q",
			s, OsGuardTargetPredicate, OsGuardTargetLiteral)
	}
}

// OsGuardSyntax is the shape of a fleet template OS image, as far as OS-mode
// guarding is concerned.
type OsGuardSyntax int

const (
	// OsGuardSyntaxNoImage means the template names no OS image.
	OsGuardSyntaxNoImage OsGuardSyntax = iota
	// OsGuardSyntaxLiteral means the image is text and substitutions only, the
	// shape accepted before whole-value conditionals existed.
	OsGuardSyntaxLiteral
	// OsGuardSyntaxHelperGuard means the whole image is wrapped in the helper
	// form of the OS-mode guard.
	OsGuardSyntaxHelperGuard
	// OsGuardSyntaxPredicateGuard means the whole image is wrapped in the
	// inline-predicate form of the OS-mode guard.
	OsGuardSyntaxPredicateGuard
	// OsGuardSyntaxOtherTemplate means the image uses control flow that is not
	// a recognized OS-mode guard, or does not parse at all.
	OsGuardSyntaxOtherTemplate
)

// String renders a syntax class for operator-facing counts.
func (s OsGuardSyntax) String() string {
	switch s {
	case OsGuardSyntaxNoImage:
		return "no-image"
	case OsGuardSyntaxLiteral:
		return "literal"
	case OsGuardSyntaxHelperGuard:
		return "helper-guard"
	case OsGuardSyntaxPredicateGuard:
		return "predicate-guard"
	default:
		return "other-template"
	}
}

// osModeLabelKey is the device label the inline predicate reads.
const osModeLabelKey = domain.DeviceLabelOsMode

// osModePredicate is the guard expression that selects the same devices as the
// OS-mode helper function without calling it.
//
// The device root is addressed through $ rather than the current dot so the
// expression keeps its meaning if it is ever nested inside a with or range
// body, where dot no longer refers to the device. The default is the empty
// string, which differs from the package-mode value, so a device that carries
// no labels or no mode label is selected exactly as the helper selects it.
var osModePredicate = fmt.Sprintf(`ne (getOrDefault $.metadata.labels %q %q) %q`,
	osModeLabelKey, "", string(domain.OsModePackage))

// osModePredicateExpr is the predicate as it is substituted for a helper call.
// It is parenthesized so that it remains a single operand wherever the call
// appeared, including as an argument to not, and, or or a pipeline stage.
var osModePredicateExpr = "(" + osModePredicate + ")"

// recognizedOsModeGuards maps the guard expressions a whole-value OS-mode guard
// may use to the syntax class they represent. Recognition is exact so that a
// hand-written condition is never mistaken for one this code emitted.
var recognizedOsModeGuards = map[string]OsGuardSyntax{
	canonicalGuardExpr(domain.DeviceHasImageModeFunc): OsGuardSyntaxHelperGuard,
	canonicalGuardExpr(osModePredicate):               OsGuardSyntaxPredicateGuard,
	canonicalGuardExpr(osModePredicateExpr):           OsGuardSyntaxPredicateGuard,
}

// OsGuardRewrite is the outcome of rewriting one OS image value.
//
// A rewrite either produces a new image, leaves the value alone because it
// already satisfies the target, or reports a blocker. A blocker means the value
// was not understood well enough to rewrite safely; Image is then the input,
// unchanged, and the caller must not write it back.
type OsGuardRewrite struct {
	Image   string
	Changed bool
	Blocker string
}

// RewriteOsGuard rewrites one fleet template OS image towards target.
func RewriteOsGuard(image string, target OsGuardTarget) OsGuardRewrite {
	switch target {
	case OsGuardTargetPredicate:
		return rewriteOsGuardToPredicate(image)
	case OsGuardTargetLiteral:
		return rewriteOsGuardToLiteral(image)
	default:
		return OsGuardRewrite{Image: image, Blocker: fmt.Sprintf("unknown OS guard target %q", target)}
	}
}

// rewriteOsGuardToPredicate substitutes the inline predicate for every parsed
// call to the OS-mode helper, leaving every other byte of the value in place.
//
// Only calls the template parser recognized are substituted, so the helper name
// appearing as image text or inside a quoted string is not touched, and the
// condition the operator wrote around the call, however compound or inverted,
// is preserved.
func rewriteOsGuardToPredicate(image string) OsGuardRewrite {
	unchanged := OsGuardRewrite{Image: image}
	if strings.TrimSpace(image) == "" {
		return unchanged
	}
	parsed, err := parseOsImageTemplate(image)
	if err != nil {
		return OsGuardRewrite{Image: image, Blocker: fmt.Sprintf("the OS image cannot be parsed as a template: %v", err)}
	}
	if extra := associatedTemplateNames(parsed); len(extra) > 0 {
		return OsGuardRewrite{Image: image, Blocker: fmt.Sprintf("the OS image defines nested templates (%s)", strings.Join(extra, ", "))}
	}

	sites, blocker := helperCallSites(parsed.Root)
	if blocker != "" {
		return OsGuardRewrite{Image: image, Blocker: blocker}
	}
	if len(sites) == 0 {
		return unchanged
	}

	rewritten, spliced := spliceAt(image, sites, len(domain.DeviceHasImageModeFunc), osModePredicateExpr)
	if !spliced {
		return OsGuardRewrite{Image: image, Blocker: "the OS-mode helper calls could not be located in the OS image text"}
	}
	if _, err := parseOsImageTemplate(rewritten); err != nil {
		return OsGuardRewrite{Image: image, Blocker: fmt.Sprintf("rewriting the OS-mode helper would produce a template that does not parse: %v", err)}
	}
	return OsGuardRewrite{Image: rewritten, Changed: true}
}

// rewriteOsGuardToLiteral removes a whole-value OS-mode guard, restoring the
// image the guard was wrapped around.
//
// Only a single conditional covering the entire value, whose condition is
// exactly one of the recognized OS-mode guards and whose body is a value the
// pre-conditional validator accepts, is unwrapped. Anything else is reported as
// a blocker and left untouched, because the body of an unrecognized conditional
// is not necessarily the image every device should receive.
func rewriteOsGuardToLiteral(image string) OsGuardRewrite {
	unchanged := OsGuardRewrite{Image: image}
	if strings.TrimSpace(image) == "" {
		return unchanged
	}

	guard, body, ok := validation.SplitOuterConditional(image)
	if !ok {
		if _, err := parseOsImageTemplate(image); err != nil {
			return OsGuardRewrite{Image: image, Blocker: fmt.Sprintf("the OS image cannot be parsed as a template: %v", err)}
		}
		if osImageEligibleForGuard(image) {
			// Eligible for guarding means literal text and substitutions, but
			// one of those substitutions can still call the OS-mode helper.
			// Reporting that as already literal would let a rollback verify
			// cleanly while a call the target service cannot resolve remains.
			if containsOsModeHelperCall(image) {
				return OsGuardRewrite{
					Image:   image,
					Blocker: fmt.Sprintf("the OS image still calls %s outside a guard, so it has to be edited by hand", domain.DeviceHasImageModeFunc),
				}
			}
			return unchanged
		}
		return OsGuardRewrite{Image: image, Blocker: "the OS image is not a single conditional wrapping the whole value, so no guard can be removed from it"}
	}

	if recognizedOsModeGuards[canonicalGuardExpr(guard)] == OsGuardSyntaxNoImage {
		return OsGuardRewrite{Image: image, Blocker: fmt.Sprintf("the condition %q is not a recognized OS-mode guard", strings.TrimSpace(guard))}
	}
	if err := checkPreConditionalImage(body); err != nil {
		return OsGuardRewrite{Image: image, Blocker: fmt.Sprintf("the guarded value is not usable as an unguarded OS image: %v", err)}
	}
	return OsGuardRewrite{Image: body, Changed: true}
}

// ClassifyOsGuardSyntax reports the shape of one fleet template OS image.
func ClassifyOsGuardSyntax(image string) OsGuardSyntax {
	if strings.TrimSpace(image) == "" {
		return OsGuardSyntaxNoImage
	}
	if guard, _, ok := validation.SplitOuterConditional(image); ok {
		if syntax, found := recognizedOsModeGuards[canonicalGuardExpr(guard)]; found {
			return syntax
		}
		return OsGuardSyntaxOtherTemplate
	}
	if osImageEligibleForGuard(image) {
		return OsGuardSyntaxLiteral
	}
	return OsGuardSyntaxOtherTemplate
}

// OsGuardSyntaxSatisfiesTarget reports whether an OS image already has the form
// target asks for, so that nothing further has to be done to it.
//
// A value that cannot be parsed never satisfies a target: nothing can be
// concluded about it, and reporting it as done would hide it from an operator
// who has to look at it.
func OsGuardSyntaxSatisfiesTarget(image string, target OsGuardTarget) bool {
	if strings.TrimSpace(image) == "" {
		return true
	}
	switch target {
	case OsGuardTargetPredicate:
		parsed, err := parseOsImageTemplate(image)
		if err != nil {
			return false
		}
		// A template that defines associated (nested) templates may hide
		// helper calls in those defines, out of reach of Root. This matches
		// the guard in rewriteOsGuardToPredicate that rejects such values.
		if len(associatedTemplateNames(parsed)) > 0 {
			return false
		}
		sites, blocker := helperCallSites(parsed.Root)
		return blocker == "" && len(sites) == 0
	case OsGuardTargetLiteral:
		switch ClassifyOsGuardSyntax(image) {
		case OsGuardSyntaxNoImage, OsGuardSyntaxLiteral:
			// A value that is literal in shape can still call the OS-mode
			// helper from inside a substitution, as in
			// "quay.io/org/os:{{ deviceHasImageMode }}". The literal target
			// exists so the value can be read by a service that does not
			// register that helper, which cannot render a call to it, so a
			// surviving call does not satisfy the target.
			return !containsOsModeHelperCall(image)
		default:
			return false
		}
	default:
		return false
	}
}

// containsOsModeHelperCall reports whether an OS image still calls the OS-mode
// helper anywhere, including inside an associated template definition. A value
// that cannot be parsed is reported as still containing one, because nothing
// can be concluded about it and reporting it as clean would hide it.
func containsOsModeHelperCall(image string) bool {
	parsed, err := parseOsImageTemplate(image)
	if err != nil {
		return true
	}
	if len(associatedTemplateNames(parsed)) > 0 {
		return true
	}
	sites, blocker := helperCallSites(parsed.Root)
	return blocker != "" || len(sites) > 0
}

func parseOsImageTemplate(image string) (*template.Template, error) {
	return template.New("osimage").
		Option("missingkey=zero").
		Funcs(domain.GetGoTemplateFuncMap()).
		Parse(image)
}

// associatedTemplateNames returns the names of templates the value defined
// besides the value itself.
func associatedTemplateNames(t *template.Template) []string {
	var names []string
	for _, associated := range t.Templates() {
		if associated.Name() != t.Name() {
			names = append(names, associated.Name())
		}
	}
	sort.Strings(names)
	return names
}

// helperCallSites returns the byte offsets of every parsed call to the OS-mode
// helper, or a blocker describing a call shape that cannot be rewritten.
func helperCallSites(root *parse.ListNode) ([]int, string) {
	var sites []int
	var blocker string
	var walk func(parse.Node)

	record := func(node *parse.IdentifierNode) {
		sites = append(sites, int(node.Pos))
	}

	walk = func(node parse.Node) {
		if node == nil || blocker != "" {
			return
		}
		switch n := node.(type) {
		case *parse.ListNode:
			if n == nil {
				return
			}
			for _, child := range n.Nodes {
				walk(child)
			}
		case *parse.ActionNode:
			walk(n.Pipe)
		case *parse.IfNode:
			walkBranch(&n.BranchNode, walk)
		case *parse.RangeNode:
			walkBranch(&n.BranchNode, walk)
		case *parse.WithNode:
			walkBranch(&n.BranchNode, walk)
		case *parse.TemplateNode:
			walk(n.Pipe)
		case *parse.PipeNode:
			if n == nil {
				return
			}
			for _, cmd := range n.Cmds {
				walk(cmd)
			}
		case *parse.CommandNode:
			for i, arg := range n.Args {
				id, isHelper := arg.(*parse.IdentifierNode)
				if isHelper && id.Ident == domain.DeviceHasImageModeFunc {
					if i == 0 && len(n.Args) > 1 {
						blocker = fmt.Sprintf("the OS-mode helper is called with arguments, which this rewrite does not understand: %s", n.String())
						return
					}
					record(id)
					continue
				}
				walk(arg)
			}
		}
	}

	walk(root)
	if blocker != "" {
		return nil, blocker
	}
	return sites, ""
}

func walkBranch(branch *parse.BranchNode, walk func(parse.Node)) {
	walk(branch.Pipe)
	if branch.List != nil {
		walk(branch.List)
	}
	if branch.ElseList != nil {
		walk(branch.ElseList)
	}
}

// spliceAt replaces width bytes at each offset with replacement, working from
// the end so earlier offsets stay valid.
//
// It reports false rather than splicing part of the way if any offset does not
// address width bytes of s, because a partly rewritten template would still
// parse and would silently keep a call the caller believes it replaced.
func spliceAt(s string, offsets []int, width int, replacement string) (string, bool) {
	ordered := append([]int(nil), offsets...)
	sort.Sort(sort.Reverse(sort.IntSlice(ordered)))
	out := s
	for _, at := range ordered {
		if at < 0 || at+width > len(out) {
			return s, false
		}
		out = out[:at] + replacement + out[at+width:]
	}
	return out, true
}

// canonicalGuardExpr normalizes a guard expression for exact comparison, so
// that spacing inside the condition does not change whether it is recognized.
func canonicalGuardExpr(guard string) string {
	return strings.Join(strings.Fields(guard), " ")
}

// checkPreConditionalImage reports whether a value is acceptable as an OS image
// without a surrounding conditional: text and substitutions only, satisfying
// the OCI reference grammar. This is what the validator accepted before a fleet
// template could wrap its image in a conditional.
func checkPreConditionalImage(image string) error {
	if strings.TrimSpace(image) == "" {
		return fmt.Errorf("the value is empty")
	}
	if !osImageEligibleForGuard(image) {
		return fmt.Errorf("the value is not plain text and substitutions")
	}
	var errs []error
	if strings.Contains(image, "{{") {
		errs = validation.ValidateOciImageReferenceWithTemplates(&image, "spec.template.spec.os.image")
	} else {
		errs = validation.ValidateOciImageReference(&image, "spec.template.spec.os.image")
	}
	if len(errs) > 0 {
		return fmt.Errorf("the value is not a valid image reference: %v", errs[0])
	}
	return nil
}
