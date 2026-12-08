package renderercapability

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// fakeKV is an in-memory key-value store that honours expiry against a clock
// the test controls, so report lifetime can be exercised without sleeping.
type fakeKV struct {
	kvstore.KVStore
	// mu guards every field: a reporter publishes from its own goroutine
	// while the test reads, which is exactly how the real store is used.
	mu      sync.Mutex
	now     time.Time
	entries map[string]fakeKVEntry
	setErr  error
	listErr error
}

type fakeKVEntry struct {
	value     []byte
	expiresAt time.Time
}

func newFakeKV() *fakeKV {
	return &fakeKV{now: time.Unix(1700000000, 0), entries: map[string]fakeKVEntry{}}
}

func (f *fakeKV) Set(_ context.Context, key string, value []byte, expiration time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return f.setErr
	}
	entry := fakeKVEntry{value: value}
	if expiration > 0 {
		entry.expiresAt = f.now.Add(expiration)
	}
	f.entries[key] = entry
	return nil
}

func (f *fakeKV) ListByPrefix(_ context.Context, prefix string) (map[string][]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := map[string][]byte{}
	for key, entry := range f.entries {
		if len(key) < len(prefix) || key[:len(prefix)] != prefix {
			continue
		}
		if !entry.expiresAt.IsZero() && !f.now.Before(entry.expiresAt) {
			continue
		}
		out[key] = entry.value
	}
	return out, nil
}

func (f *fakeKV) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// at reads the fake's clock under the lock, for tests that drive a gate clock
// from it.
func (f *fakeKV) at() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func TestStorePublishAndRead(t *testing.T) {
	kv := newFakeKV()
	store, err := NewStore(kv, time.Minute)
	require.NoError(t, err)

	require.NoError(t, store.Publish(context.Background(), supporting(RoleWorker, "flightctl-worker-1")))

	reports, err := store.Reports(context.Background())
	require.NoError(t, err)
	require.Len(t, reports, 1)
	require.True(t, reports["flightctl-worker-1"].Supports(CapabilityDeviceHasImageMode))
}

// TestStoreDropsExpiredReports is the liveness property: a report is evidence
// only while it is fresh, so a process that stopped republishing disappears.
func TestStoreDropsExpiredReports(t *testing.T) {
	kv := newFakeKV()
	store, err := NewStore(kv, time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Publish(context.Background(), supporting(RoleWorker, "w1")))

	kv.advance(2 * time.Minute)

	reports, err := store.Reports(context.Background())
	require.NoError(t, err)
	require.Empty(t, reports, "a stale report is not evidence of a running renderer")
}

func TestStoreTreatsAnUnreadableReportAsAbsent(t *testing.T) {
	kv := newFakeKV()
	store, err := NewStore(kv, time.Minute)
	require.NoError(t, err)
	require.NoError(t, kv.Set(context.Background(), ReportKey("w1"), []byte("not json"), time.Minute))

	reports, err := store.Reports(context.Background())
	require.NoError(t, err)
	require.Empty(t, reports, "an undecodable report leaves its instance looking silent")
}

func TestStoreSurfacesAReadFailure(t *testing.T) {
	kv := newFakeKV()
	kv.listErr = errors.New("unreachable")
	store, err := NewStore(kv, time.Minute)
	require.NoError(t, err)

	_, err = store.Reports(context.Background())
	require.Error(t, err, "a failed read must not look like an empty report set")
}

func TestStoreIgnoresKeysOutsideItsOwnSpace(t *testing.T) {
	kv := newFakeKV()
	store, err := NewStore(kv, time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Publish(context.Background(), supporting(RoleWorker, "w1")))
	require.NoError(t, kv.Set(context.Background(), "v1/some/other/key", []byte("{}"), time.Minute))

	reports, err := store.Reports(context.Background())
	require.NoError(t, err)
	require.Len(t, reports, 1)
}

func TestNewStoreRequiresAKeyValueStore(t *testing.T) {
	_, err := NewStore(nil, time.Minute)
	require.Error(t, err)
}

func TestReporterPublishesImmediately(t *testing.T) {
	kv := newFakeKV()
	store, err := NewStore(kv, time.Minute)
	require.NoError(t, err)
	reporter, err := NewReporter(store, Report{
		Role:         RoleAPI,
		Instance:     "flightctl-api-1",
		Capabilities: AdvertisedCapabilities(),
	}, time.Hour, logrus.New())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		reporter.Run(ctx)
		close(done)
	}()

	require.Eventually(t, func() bool {
		reports, err := store.Reports(context.Background())
		return err == nil && reports["flightctl-api-1"].Supports(CapabilityDeviceHasImageMode)
	}, 2*time.Second, 10*time.Millisecond, "the first report is published without waiting for a tick")

	cancel()
	<-done
}

func TestNewReporterValidatesItsReport(t *testing.T) {
	kv := newFakeKV()
	store, err := NewStore(kv, time.Minute)
	require.NoError(t, err)

	_, err = NewReporter(nil, Report{}, time.Second, nil)
	require.Error(t, err)

	_, err = NewReporter(store, Report{Role: "flightctl-ui", Instance: "x", Capabilities: []string{"a"}}, time.Second, nil)
	require.Error(t, err, "only a renderer role may report")

	_, err = NewReporter(store, Report{Role: RoleAPI, Capabilities: []string{"a"}}, time.Second, nil)
	require.Error(t, err, "a report needs an identity the inventory can match")

	_, err = NewReporter(store, Report{Role: RoleAPI, Instance: "x"}, time.Second, nil)
	require.Error(t, err, "a report with no capabilities is not worth publishing")
}

func TestAdvertisedCapabilitiesIncludeTheOsModeHelper(t *testing.T) {
	require.Contains(t, AdvertisedCapabilities(), CapabilityDeviceHasImageMode)
}

// TestSingleHostReportOutlivesAReplacementOnlyForItsLifetime pins the one
// window this design cannot close on a single host, and its bound.
//
// There, a role reports under its own name because the container runtime
// keeps one container of that name per host. If the container is replaced by
// a build that does not report at all, which is what a downgrade does, the
// report it wrote survives until it expires. The replacement is therefore
// masked for at most the report lifetime, and never longer. That is why a
// downgrade is preceded by the planned-downgrade setting, which forces the
// capability off regardless of any report.
func TestSingleHostReportOutlivesAReplacementOnlyForItsLifetime(t *testing.T) {
	kv := newFakeKV()
	ttl := time.Minute
	store, err := NewStore(kv, ttl)
	require.NoError(t, err)

	instance := SingleHostInstance(RoleWorker)
	require.NoError(t, store.Publish(context.Background(), Report{
		Role: RoleWorker, Instance: instance, Capabilities: AdvertisedCapabilities(),
	}))

	membership, err := NewSingleHostSource([]Role{RoleWorker})
	require.NoError(t, err)
	clock := &fakeClock{current: kv.at()}
	gate, err := New(membership, store, Options{CacheTTL: time.Nanosecond, Now: clock.Now})
	require.NoError(t, err)

	require.True(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode))

	// The container is replaced by one that reports nothing. Within the
	// report lifetime the old report still answers for it.
	kv.advance(ttl / 2)
	clock.Advance(ttl / 2)
	require.True(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode),
		"this is the bounded window the planned-downgrade setting covers")

	// Past the lifetime the role is silent and the capability closes with no
	// operator action.
	kv.advance(ttl)
	clock.Advance(ttl)
	require.False(t, gate.Enabled(context.Background(), CapabilityDeviceHasImageMode),
		"the window is bounded by the report lifetime")
}

// TestPlannedDowngradeBeatsAStillValidReport confirms the control that covers
// the window above takes precedence over a live, supporting report.
func TestPlannedDowngradeBeatsAStillValidReport(t *testing.T) {
	kv := newFakeKV()
	store, err := NewStore(kv, time.Minute)
	require.NoError(t, err)
	instance := SingleHostInstance(RoleWorker)
	require.NoError(t, store.Publish(context.Background(), Report{
		Role: RoleWorker, Instance: instance, Capabilities: AdvertisedCapabilities(),
	}))

	membership, err := NewSingleHostSource([]Role{RoleWorker})
	require.NoError(t, err)
	gate, err := New(membership, store, Options{ForceDisabled: true})
	require.NoError(t, err)

	assessment := gate.Assess(context.Background(), CapabilityDeviceHasImageMode)
	require.False(t, assessment.Enabled)
	require.Contains(t, assessment.Reason, "planned downgrade")
}

// TestSingleHostStoppedRoleKeepsTheCapabilityOff records the conservative
// choice for a role that is installed but not running: it is indistinguishable
// from a role running a build that cannot report, so it is treated as one.
func TestSingleHostStoppedRoleKeepsTheCapabilityOff(t *testing.T) {
	kv := newFakeKV()
	store, err := NewStore(kv, time.Minute)
	require.NoError(t, err)
	require.NoError(t, store.Publish(context.Background(), Report{
		Role: RoleWorker, Instance: SingleHostInstance(RoleWorker), Capabilities: AdvertisedCapabilities(),
	}))

	membership, err := NewSingleHostSource([]Role{RoleWorker, RoleDeltaWorker})
	require.NoError(t, err)
	gate, err := New(membership, store, Options{})
	require.NoError(t, err)

	assessment := gate.Assess(context.Background(), CapabilityDeviceHasImageMode)
	require.False(t, assessment.Enabled)
	require.Contains(t, assessment.Reason, string(RoleDeltaWorker))
}
