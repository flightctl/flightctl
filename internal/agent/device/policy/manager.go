package policy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/robfig/cron/v3"
	"github.com/samber/lo"
)

type manager struct {
	download *schedule
	update   *schedule

	nowFn func() time.Time
	log   *log.PrefixLogger
}

// ManagerOption configures a policy manager.
type ManagerOption func(*manager)

// WithClock overrides the clock used to evaluate schedules (default time.Now).
// This allows tests to open an update window without waiting for it.
func WithClock(nowFn func() time.Time) ManagerOption {
	return func(m *manager) {
		m.nowFn = nowFn
	}
}

// NewManager returns a new device policy manager.
// Note: This manager is designed for sequential operations only and is not
// thread-safe.
func NewManager(log *log.PrefixLogger, opts ...ManagerOption) Manager {
	m := &manager{
		nowFn: time.Now,
		log:   log,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

func (m *manager) Sync(ctx context.Context, desired *v1beta1.DeviceSpec) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.log.Debug("Syncing policy")
	defer m.log.Debug("Finished syncing policy")

	if desired.UpdatePolicy == nil {
		m.log.Debugf("No update policy defined")
		m.update = nil
		m.download = nil
		return nil
	}
	var syncErr error
	if desired.UpdatePolicy.DownloadSchedule != nil {
		schedule := newSchedule(Download)
		schedule.nowFn = m.nowFn
		if err := schedule.Parse(m.log, desired.UpdatePolicy.DownloadSchedule); err != nil {
			syncErr = errors.Join(syncErr, fmt.Errorf("failed to parse download schedule: %w", err))
		}
		m.download = schedule
	} else {
		m.download = nil
	}

	if desired.UpdatePolicy.UpdateSchedule != nil {
		schedule := newSchedule(Update)
		schedule.nowFn = m.nowFn
		if err := schedule.Parse(m.log, desired.UpdatePolicy.UpdateSchedule); err != nil {
			syncErr = errors.Join(syncErr, fmt.Errorf("failed to parse update schedule: %w", err))
		}
		m.update = schedule
	} else {
		m.update = nil
	}

	return syncErr
}

func (m *manager) IsReady(ctx context.Context, policyType Type) bool {
	if ctx.Err() != nil {
		return false
	}

	if policyType == Download {
		if m.download == nil {
			return true
		}
		return m.download.IsReady(m.log)
	}

	if policyType == Update {
		if m.update == nil {
			return true
		}
		return m.update.IsReady(m.log)
	}

	return false
}

type schedule struct {
	policyType         Type
	location           *time.Location
	cron               cron.Schedule
	startGraceDuration time.Duration
	oneTimeWindows     []oneTimeWindow
	valid              bool

	// this is used for testing to override time.Now
	nowFn func() time.Time
}

type oneTimeWindow struct {
	start         time.Time
	graceDuration time.Duration
}

func newSchedule(policyType Type) *schedule {
	return &schedule{
		policyType: policyType,
		nowFn:      time.Now,
	}
}

func (s *schedule) Parse(log *log.PrefixLogger, updateSchedule *v1beta1.UpdateSchedule) error {
	if updateSchedule == nil {
		return fmt.Errorf("schedule is nil")
	}

	s.location = nil
	s.cron = nil
	s.startGraceDuration = 0
	s.oneTimeWindows = nil
	s.valid = false

	hasAt := updateSchedule.At != ""
	hasGraceDuration := updateSchedule.StartGraceDuration != ""
	if hasAt != hasGraceDuration {
		return fmt.Errorf("at and start grace duration must be provided together")
	}
	if !hasAt && updateSchedule.OneTimeWindows == nil {
		return fmt.Errorf("at and start grace duration or one-time windows are required")
	}

	// Parse the schedule time zone for recurring evaluation and as the
	// inherited time zone for one-time windows without an override.
	location, err := locationForTimeZone(updateSchedule.TimeZone)
	if err != nil {
		return fmt.Errorf("invalid time zone: %w", err)
	}
	s.location = location

	if hasAt {
		// parse cron expression
		parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
		cronExpr, err := parser.Parse(updateSchedule.At)
		if err != nil {
			return fmt.Errorf("invalid cron expression: %w", err)
		}
		s.cron = cronExpr
		log.Debugf("Parsed cron expression: %s", s.cron)

		// parse grace duration
		duration, err := time.ParseDuration(updateSchedule.StartGraceDuration)
		if err != nil {
			return fmt.Errorf("invalid start grace duration: %w", err)
		}
		if duration <= 0 {
			return fmt.Errorf("invalid start grace duration: must be positive")
		}
		s.startGraceDuration = duration
	}

	if updateSchedule.OneTimeWindows != nil {
		if len(*updateSchedule.OneTimeWindows) == 0 {
			return fmt.Errorf("one-time windows must not be empty")
		}
		for i, window := range *updateSchedule.OneTimeWindows {
			parsedWindow, err := parseOneTimeWindow(window, s.location)
			if err != nil {
				return fmt.Errorf("invalid one-time window at index %d: %w", i, err)
			}
			s.oneTimeWindows = append(s.oneTimeWindows, parsedWindow)
		}
	}

	s.valid = true
	return nil
}

func locationForTimeZone(timeZone *v1beta1.TimeZone) (*time.Location, error) {
	if timeZone == nil || strings.EqualFold(lo.FromPtr(timeZone), "local") {
		return time.Local, nil
	}
	return time.LoadLocation(lo.FromPtr(timeZone))
}

func resolveOneTimeWindowLocation(window v1beta1.OneTimeWindow, scheduleLocation *time.Location) (*time.Location, error) {
	if window.TimeZone == nil {
		return scheduleLocation, nil
	}
	return locationForTimeZone(window.TimeZone)
}

func parseOneTimeWindow(window v1beta1.OneTimeWindow, scheduleLocation *time.Location) (oneTimeWindow, error) {
	location, err := resolveOneTimeWindowLocation(window, scheduleLocation)
	if err != nil {
		return oneTimeWindow{}, fmt.Errorf("invalid time zone: %w", err)
	}

	localDateTime := window.Date + " " + window.StartTime
	start, err := time.ParseInLocation("2006-01-02 15:04", localDateTime, location)
	if err != nil {
		return oneTimeWindow{}, fmt.Errorf("invalid date/time: %w", err)
	}
	if start.Format("2006-01-02 15:04") != localDateTime {
		return oneTimeWindow{}, fmt.Errorf("date/time %q does not exist in time zone %s", localDateTime, location)
	}

	graceDuration, err := time.ParseDuration(window.StartGraceDuration)
	if err != nil {
		return oneTimeWindow{}, fmt.Errorf("invalid start grace duration: %w", err)
	}
	if graceDuration <= 0 {
		return oneTimeWindow{}, fmt.Errorf("start grace duration must be positive")
	}

	return oneTimeWindow{start: start, graceDuration: graceDuration}, nil
}

// IsReady returns true if an activation falls within a current grace window.
func (s *schedule) IsReady(log *log.PrefixLogger) bool {
	if !s.valid {
		log.Debugf("Policy %s schedule is invalid", s.policyType)
		return false
	}
	now := s.nowFn()
	if s.cron != nil {
		cronNow := now.In(s.location)
		windowStart := cronNow.Add(-s.startGraceDuration)
		// Next is strictly after its input; include an activation exactly at windowStart.
		activation := s.cron.Next(windowStart.Add(-time.Nanosecond))
		log.Debugf("Policy %s current time: %s, window start: %s, candidate activation: %s", s.policyType, cronNow, windowStart, activation)

		if !activation.IsZero() && !activation.After(cronNow) {
			log.Infof("Policy %s schedule is ready", s.policyType)
			return true
		}
	}

	for _, window := range s.oneTimeWindows {
		graceEnd := window.start.Add(window.graceDuration)
		if (now.Equal(window.start) || now.After(window.start)) && !now.After(graceEnd) {
			log.Infof("Policy %s one-time schedule is ready", s.policyType)
			return true
		}
	}

	log.Debugf("Policy %s schedule is not ready", s.policyType)
	return false
}
