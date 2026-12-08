package renderercapability

import (
	"context"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/sirupsen/logrus"
)

const (
	// DefaultReportInterval is how often a renderer republishes its report.
	DefaultReportInterval = 10 * time.Second
	// reportTTLFactor turns the publishing interval into the lifetime of a
	// published report. A report outlives several missed publications so that
	// a brief stall does not read as a departed renderer, while a process that
	// has actually stopped disappears from the evidence quickly.
	reportTTLFactor = 4
)

// Store publishes and reads renderer support reports in the shared key-value
// store, which every renderer already connects to.
//
// Reports are stored with an expiry rather than deleted on shutdown, so a
// process that is killed stops counting as present without needing to have
// cleaned up after itself.
type Store struct {
	kv  kvstore.KVStore
	ttl time.Duration
}

var _ ReportReader = (*Store)(nil)

// NewStore returns a report store backed by kv, holding each report for ttl.
func NewStore(kv kvstore.KVStore, ttl time.Duration) (*Store, error) {
	if kv == nil {
		return nil, fmt.Errorf("a renderer support report store requires a key-value store")
	}
	if ttl <= 0 {
		ttl = DefaultReportInterval * reportTTLFactor
	}
	return &Store{kv: kv, ttl: ttl}, nil
}

// Publish writes one report, replacing any previous report of the same
// instance and restarting its expiry.
func (s *Store) Publish(ctx context.Context, report Report) error {
	data, err := report.Marshal()
	if err != nil {
		return err
	}
	if err := s.kv.Set(ctx, ReportKey(report.Instance), data, s.ttl); err != nil {
		return fmt.Errorf("publishing renderer support report for %s: %w", report.Instance, err)
	}
	return nil
}

// Reports returns the unexpired reports, keyed by instance.
func (s *Store) Reports(ctx context.Context) (map[string]Report, error) {
	entries, err := s.kv.ListByPrefix(ctx, reportKeyPrefix)
	if err != nil {
		return nil, fmt.Errorf("reading renderer support reports: %w", err)
	}
	reports := make(map[string]Report, len(entries))
	for key, value := range entries {
		instance, ok := instanceFromReportKey(key)
		if !ok {
			continue
		}
		report, err := UnmarshalReport(value)
		if err != nil {
			// An unreadable report is not a supporting one. Dropping it leaves
			// its instance looking silent, which keeps the capability off.
			continue
		}
		reports[instance] = report
	}
	return reports, nil
}

// Reporter republishes one process's support report until its context ends.
type Reporter struct {
	store    *Store
	report   Report
	interval time.Duration
	log      logrus.FieldLogger
}

// NewReporter returns a reporter that publishes report for one process.
func NewReporter(store *Store, report Report, interval time.Duration, log logrus.FieldLogger) (*Reporter, error) {
	if store == nil {
		return nil, fmt.Errorf("a renderer support reporter requires a report store")
	}
	if !report.Role.IsRenderer() {
		return nil, fmt.Errorf("a renderer support reporter requires a renderer role, got %q", report.Role)
	}
	if report.Instance == "" {
		return nil, fmt.Errorf("a renderer support reporter requires an instance identity")
	}
	if len(report.Capabilities) == 0 {
		return nil, fmt.Errorf("a renderer support reporter requires at least one capability to advertise")
	}
	if interval <= 0 {
		interval = DefaultReportInterval
	}
	if log == nil {
		log = logrus.New()
	}
	return &Reporter{store: store, report: report, interval: interval, log: log}, nil
}

// Run publishes the report immediately and then on every interval, returning
// when ctx ends.
//
// A failed publication is logged and retried on the next tick rather than
// ending the loop: the report expires on its own, so a renderer that cannot
// publish stops counting as supporting, which keeps gated capabilities off
// instead of letting them open on stale evidence.
func (r *Reporter) Run(ctx context.Context) {
	r.publish(ctx)

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.publish(ctx)
		}
	}
}

func (r *Reporter) publish(ctx context.Context) {
	report := r.report
	report.ReportedAt = time.Now().UTC()
	if err := r.store.Publish(ctx, report); err != nil {
		if ctx.Err() != nil {
			return
		}
		r.log.Warnf("Failed publishing renderer support report: %v", err)
	}
}
