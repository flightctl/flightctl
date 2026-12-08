package renderercapability

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeMembership is a membership source whose answer the test controls.
type fakeMembership struct {
	members []Member
	err     error
	calls   int
}

func (f *fakeMembership) Members(context.Context) ([]Member, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.members, nil
}

func (f *fakeMembership) Describe() string { return "the test deployment" }

// fakeReports is a report reader whose answer the test controls.
type fakeReports struct {
	reports map[string]Report
	err     error
}

func (f *fakeReports) Reports(context.Context) (map[string]Report, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.reports, nil
}

func pod(role Role, instance string) Member {
	return Member{Role: role, Instance: instance}
}

func supporting(role Role, instance string) Report {
	return Report{Role: role, Instance: instance, Capabilities: []string{CapabilityDeviceHasImageMode}}
}

// fakeClock lets a test move the cache past its expiry without sleeping.
type fakeClock struct{ current time.Time }

func (c *fakeClock) Now() time.Time          { return c.current }
func (c *fakeClock) Advance(d time.Duration) { c.current = c.current.Add(d) }

func newTestGate(t *testing.T, membership MembershipSource, reports ReportReader, opts Options) Gate {
	t.Helper()
	gate, err := New(membership, reports, opts)
	require.NoError(t, err)
	return gate
}

func TestGateAssess(t *testing.T) {
	everyRole := []Member{
		pod(RoleAPI, "flightctl-api-aaa"),
		pod(RoleWorker, "flightctl-worker-bbb"),
		pod(RolePeriodic, "flightctl-periodic-ccc"),
		pod(RoleDeltaWorker, "flightctl-delta-worker-ddd"),
	}
	allReporting := map[string]Report{
		"flightctl-api-aaa":          supporting(RoleAPI, "flightctl-api-aaa"),
		"flightctl-worker-bbb":       supporting(RoleWorker, "flightctl-worker-bbb"),
		"flightctl-periodic-ccc":     supporting(RolePeriodic, "flightctl-periodic-ccc"),
		"flightctl-delta-worker-ddd": supporting(RoleDeltaWorker, "flightctl-delta-worker-ddd"),
	}

	tests := []struct {
		name        string
		members     []Member
		membersErr  error
		reports     map[string]Report
		reportsErr  error
		wantEnabled bool
		wantReason  string
	}{
		{
			name:        "When every running renderer reports support it should enable the capability",
			members:     everyRole,
			reports:     allReporting,
			wantEnabled: true,
		},
		{
			name:    "When a second replica of a reporting role is silent it should not enable the capability",
			members: append(append([]Member{}, everyRole...), pod(RoleWorker, "flightctl-worker-old")),
			// The old replica shares a role with a reporting one, so role
			// coverage alone would wrongly look complete.
			reports:     allReporting,
			wantEnabled: false,
			wantReason:  "flightctl-worker (flightctl-worker-old) did not report",
		},
		{
			name:        "When a renderer reports without the capability it should not enable the capability",
			members:     everyRole,
			reports:     withReport(allReporting, "flightctl-periodic-ccc", Report{Role: RolePeriodic, Instance: "flightctl-periodic-ccc", Capabilities: []string{"something-else"}}),
			wantEnabled: false,
			wantReason:  "reported that it does not support it",
		},
		{
			name:        "When a renderer has no report at all it should not enable the capability",
			members:     everyRole,
			reports:     withoutReport(allReporting, "flightctl-delta-worker-ddd"),
			wantEnabled: false,
			wantReason:  "flightctl-delta-worker (flightctl-delta-worker-ddd) did not report",
		},
		{
			name:        "When the inventory cannot be read it should not enable the capability",
			membersErr:  fmt.Errorf("%w: the API server refused the request", ErrInventoryUnavailable),
			reports:     allReporting,
			wantEnabled: false,
			wantReason:  "could not be established",
		},
		{
			name:        "When the inventory is empty it should not enable the capability",
			members:     nil,
			reports:     allReporting,
			wantEnabled: false,
			wantReason:  "no running renderer was found",
		},
		{
			name:        "When the reports cannot be read it should not enable the capability",
			members:     everyRole,
			reportsErr:  errors.New("the key-value store is unreachable"),
			wantEnabled: false,
			wantReason:  "could not be read",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gate := newTestGate(t,
				&fakeMembership{members: tt.members, err: tt.membersErr},
				&fakeReports{reports: tt.reports, err: tt.reportsErr},
				Options{})

			assessment := gate.Assess(context.Background(), CapabilityDeviceHasImageMode)
			require.Equal(t, tt.wantEnabled, assessment.Enabled)
			if tt.wantReason != "" {
				require.Contains(t, assessment.Reason, tt.wantReason)
			}
			if tt.wantEnabled {
				require.Empty(t, assessment.Reason)
			}
		})
	}
}

// TestGateOpensOnceTheSilentRendererIsGone is the first-upgrade case: an older
// replica that cannot report holds the capability off, and nothing but its
// departure is needed to turn the capability on.
func TestGateOpensOnceTheSilentRendererIsGone(t *testing.T) {
	membership := &fakeMembership{members: []Member{
		pod(RoleWorker, "flightctl-worker-new"),
		pod(RoleWorker, "flightctl-worker-old"),
	}}
	reports := &fakeReports{reports: map[string]Report{
		"flightctl-worker-new": supporting(RoleWorker, "flightctl-worker-new"),
	}}
	clock := &fakeClock{current: time.Unix(1700000000, 0)}
	gate := newTestGate(t, membership, reports, Options{CacheTTL: time.Second, Now: clock.Now})

	require.False(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode),
		"the older replica is in the inventory and reports nothing")

	// The rollout finishes and the old replica is gone.
	membership.members = []Member{pod(RoleWorker, "flightctl-worker-new")}

	// The decision is still cached, so nothing changes yet.
	require.False(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode))

	clock.Advance(2 * time.Second)
	require.True(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode),
		"the capability turns itself on with no operator action once the evidence is complete")
}

func TestGateCachesWithinItsLifetimeAndRederivesAfterIt(t *testing.T) {
	membership := &fakeMembership{members: []Member{pod(RoleWorker, "w1")}}
	reports := &fakeReports{reports: map[string]Report{"w1": supporting(RoleWorker, "w1")}}
	clock := &fakeClock{current: time.Unix(1700000000, 0)}
	gate := newTestGate(t, membership, reports, Options{CacheTTL: 10 * time.Second, Now: clock.Now})

	require.True(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode))
	require.True(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode))
	require.Equal(t, 1, membership.calls, "a decision inside the cache lifetime is reused")

	clock.Advance(11 * time.Second)
	require.True(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode))
	require.Equal(t, 2, membership.calls, "an expired decision is derived again")
}

// TestGateStartsClosedAfterRestart covers the restart case: a fresh process
// has no cache, so it must establish the evidence before it allows anything.
func TestGateStartsClosedAfterRestart(t *testing.T) {
	membership := &fakeMembership{err: fmt.Errorf("%w: no inventory yet", ErrInventoryUnavailable)}
	reports := &fakeReports{}
	gate := newTestGate(t, membership, reports, Options{})

	require.False(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode))
	require.Equal(t, 1, membership.calls, "a restarted process derives rather than assuming")
}

// TestPlannedDowngradeOnlyEverForcesFalse covers the downgrade control: it
// overrides positive liveness and a warm positive cache, and has no form that
// turns a capability on.
func TestPlannedDowngradeOnlyEverForcesFalse(t *testing.T) {
	membership := &fakeMembership{members: []Member{pod(RoleWorker, "w1")}}
	reports := &fakeReports{reports: map[string]Report{"w1": supporting(RoleWorker, "w1")}}

	open := newTestGate(t, membership, reports, Options{})
	require.True(t, open.Enabled(context.Background(), CapabilityDeviceHasImageMode),
		"liveness alone opens the gate")

	downgrading := newTestGate(t, membership, reports, Options{ForceDisabled: true})
	// Warm a positive cache first, to show the override is not merely losing
	// a race with the cache.
	require.False(t, downgrading.Enabled(context.Background(), CapabilityDeviceHasImageMode))
	assessment := downgrading.Assess(context.Background(), CapabilityDeviceHasImageMode)
	require.False(t, assessment.Enabled)
	require.Contains(t, assessment.Reason, "planned downgrade")
}

func TestClosedGateNeverEnables(t *testing.T) {
	gate := ClosedGate{}
	require.False(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode))
	require.Contains(t, gate.Assess(context.Background(), CapabilityDeviceHasImageMode).Reason,
		"renderer support has not been established")

	explained := ClosedGate{Reason: "because of a reason"}
	require.Equal(t, "because of a reason", explained.Assess(context.Background(), "anything").Reason)
}

func TestNewGateRequiresItsSources(t *testing.T) {
	_, err := New(nil, &fakeReports{}, Options{})
	require.Error(t, err)
	_, err = New(&fakeMembership{}, nil, Options{})
	require.Error(t, err)
}

func TestReportSupports(t *testing.T) {
	report := Report{Capabilities: []string{"a", CapabilityDeviceHasImageMode}}
	require.True(t, report.Supports(CapabilityDeviceHasImageMode))
	require.False(t, report.Supports("b"))
	require.False(t, Report{}.Supports(CapabilityDeviceHasImageMode))
}

func TestReportRoundTrip(t *testing.T) {
	original := supporting(RoleWorker, "w1")
	data, err := original.Marshal()
	require.NoError(t, err)
	decoded, err := UnmarshalReport(data)
	require.NoError(t, err)
	require.Equal(t, original.Role, decoded.Role)
	require.Equal(t, original.Instance, decoded.Instance)
	require.Equal(t, original.Capabilities, decoded.Capabilities)

	_, err = UnmarshalReport([]byte("not json"))
	require.Error(t, err)
}

func withReport(base map[string]Report, instance string, report Report) map[string]Report {
	out := map[string]Report{}
	for k, v := range base {
		out[k] = v
	}
	out[instance] = report
	return out
}

func withoutReport(base map[string]Report, instance string) map[string]Report {
	out := map[string]Report{}
	for k, v := range base {
		if k == instance {
			continue
		}
		out[k] = v
	}
	return out
}
