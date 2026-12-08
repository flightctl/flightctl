package renderercapability

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultCacheTTL is how long an assessment is reused.
//
// It is short because it bounds how long the control plane keeps acting on a
// renderer population that has already changed: how long a capability stays
// off after the last older renderer leaves, and how long it stays on after a
// renderer that does not support it appears. The cache never stands in for
// evidence. It expires on its own, and a restarted process starts with an
// empty cache and so starts closed.
const DefaultCacheTTL = 10 * time.Second

// Assessment is the outcome of deciding one capability.
//
// Reason explains an off capability in operator-facing terms and is safe to
// return to an API client: it names deployment roles and the evidence that is
// missing, and carries no internal detail.
type Assessment struct {
	Enabled bool
	Reason  string
}

// Gate reports whether the control plane may use a gated capability.
type Gate interface {
	// Assess decides capability, explaining an off result.
	Assess(ctx context.Context, capability string) Assessment
	// Enabled reports whether capability may be used.
	Enabled(ctx context.Context, capability string) bool
}

// ClosedGate keeps every capability off, explaining why.
//
// It is the default wherever a real gate has not been wired, so that a code
// path that was never given a way to establish renderer support refuses the
// capability instead of assuming it.
type ClosedGate struct {
	Reason string
}

var _ Gate = ClosedGate{}

// Assess always reports the capability as off.
func (g ClosedGate) Assess(context.Context, string) Assessment {
	reason := g.Reason
	if reason == "" {
		reason = "renderer support has not been established"
	}
	return Assessment{Enabled: false, Reason: reason}
}

// Enabled always reports false.
func (g ClosedGate) Enabled(context.Context, string) bool {
	return false
}

// ReportReader reads the published support reports.
type ReportReader interface {
	// Reports returns the current reports by instance. An entry that has
	// expired is simply absent, which is what makes a report short-lived
	// evidence of liveness rather than a durable claim.
	Reports(ctx context.Context) (map[string]Report, error)
}

// Options configure a gate.
type Options struct {
	// ForceDisabled is the planned-downgrade control. It only ever forces a
	// capability off. It is not an enablement step and has no form that turns
	// a capability on, so it can be set ahead of a downgrade without ever
	// being the thing that permits a feature during a deploy or upgrade.
	ForceDisabled bool
	// CacheTTL overrides DefaultCacheTTL.
	CacheTTL time.Duration
	// Now overrides the clock, for tests.
	Now func() time.Time
}

type cachedAssessment struct {
	assessment Assessment
	expiresAt  time.Time
}

type gate struct {
	membership MembershipSource
	reports    ReportReader
	ttl        time.Duration
	now        func() time.Time

	forceDisabled bool

	mu     sync.Mutex
	cached map[string]cachedAssessment
}

var _ Gate = (*gate)(nil)

// New returns a gate that decides a capability from the deployment's renderer
// inventory and the support reports those renderers publish.
func New(membership MembershipSource, reports ReportReader, opts Options) (Gate, error) {
	if membership == nil {
		return nil, fmt.Errorf("a renderer capability gate requires a membership source")
	}
	if reports == nil {
		return nil, fmt.Errorf("a renderer capability gate requires a report reader")
	}
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &gate{
		membership:    membership,
		reports:       reports,
		ttl:           ttl,
		now:           now,
		forceDisabled: opts.ForceDisabled,
		cached:        map[string]cachedAssessment{},
	}, nil
}

// Enabled reports whether capability may be used.
func (g *gate) Enabled(ctx context.Context, capability string) bool {
	return g.Assess(ctx, capability).Enabled
}

// Assess decides capability, reusing a recent decision when one is available.
func (g *gate) Assess(ctx context.Context, capability string) Assessment {
	// The downgrade control is checked before the cache so that setting it
	// takes effect immediately, including over a cached positive assessment.
	if g.forceDisabled {
		return Assessment{
			Enabled: false,
			Reason:  "a planned downgrade has turned this capability off in the service configuration",
		}
	}
	if cached, ok := g.cachedAssessment(capability); ok {
		return cached
	}
	assessment := g.assess(ctx, capability)
	g.storeAssessment(capability, assessment)
	return assessment
}

func (g *gate) cachedAssessment(capability string) (Assessment, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.cached[capability]
	if !ok || !g.now().Before(entry.expiresAt) {
		return Assessment{}, false
	}
	return entry.assessment, true
}

func (g *gate) storeAssessment(capability string, assessment Assessment) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cached[capability] = cachedAssessment{
		assessment: assessment,
		expiresAt:  g.now().Add(g.ttl),
	}
}

func (g *gate) assess(ctx context.Context, capability string) Assessment {
	members, err := g.membership.Members(ctx)
	if err != nil {
		return Assessment{
			Enabled: false,
			Reason:  fmt.Sprintf("the set of running renderers could not be established, so renderer support for %q is unknown: %v", capability, err),
		}
	}
	if len(members) == 0 {
		// No renderer at all means no evidence, not universal support.
		return Assessment{
			Enabled: false,
			Reason:  fmt.Sprintf("no running renderer was found in %s, so renderer support for %q is unknown", g.membership.Describe(), capability),
		}
	}

	reports, err := g.reports.Reports(ctx)
	if err != nil {
		return Assessment{
			Enabled: false,
			Reason:  fmt.Sprintf("the renderer support reports could not be read, so renderer support for %q is unknown: %v", capability, err),
		}
	}

	var silent, unsupported []string
	for _, member := range members {
		report, ok := reports[member.Instance]
		if !ok {
			// A renderer the deployment has but that publishes nothing. This
			// is how a build older than the reporting code appears, and it is
			// the case the inventory exists to catch.
			silent = append(silent, member.describe())
			continue
		}
		if !report.Supports(capability) {
			unsupported = append(unsupported, member.describe())
		}
	}

	if len(silent) == 0 && len(unsupported) == 0 {
		return Assessment{Enabled: true}
	}
	return Assessment{
		Enabled: false,
		Reason:  blockedReason(capability, silent, unsupported),
	}
}

func (m Member) describe() string {
	if m.Instance == "" || m.Instance == string(m.Role) {
		return string(m.Role)
	}
	return fmt.Sprintf("%s (%s)", m.Role, m.Instance)
}

func blockedReason(capability string, silent, unsupported []string) string {
	sort.Strings(silent)
	sort.Strings(unsupported)
	var parts []string
	if len(silent) > 0 {
		parts = append(parts, fmt.Sprintf("%s did not report renderer support, which is how a service older than this capability appears", strings.Join(silent, ", ")))
	}
	if len(unsupported) > 0 {
		parts = append(parts, fmt.Sprintf("%s reported that it does not support it", strings.Join(unsupported, ", ")))
	}
	return fmt.Sprintf("not every running renderer supports %q: %s", capability, strings.Join(parts, "; "))
}
