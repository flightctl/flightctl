package healthchecker

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

type savedHeartbeats struct {
	orgID uuid.UUID
	names int
	after time.Duration
}

type fakeDevices struct {
	start time.Time
	err   error
	saved []savedHeartbeats
}

func (f *fakeDevices) HealthcheckDevices(_ context.Context, orgID uuid.UUID, names []string) error {
	f.saved = append(f.saved, savedHeartbeats{orgID: orgID, names: len(names), after: time.Since(f.start)})
	return f.err
}

func TestHealthcheckerSavesPendingHeartbeats(t *testing.T) {
	orgA := uuid.New()
	orgB := uuid.New()

	testCases := []struct {
		name       string
		heartbeats map[uuid.UUID]int
		saveErr    error
		runFor     time.Duration
		want       []savedHeartbeats
	}{
		{
			name:       "When the save interval has not passed it should keep the heartbeats pending",
			heartbeats: map[uuid.UUID]int{orgA: 2},
			runFor:     saveInterval - time.Second,
		},
		{
			name:       "When the save interval passes it should save the heartbeats of each organization once",
			heartbeats: map[uuid.UUID]int{orgA: 2, orgB: 1},
			runFor:     3 * saveInterval,
			want: []savedHeartbeats{
				{orgID: orgA, names: 2, after: saveInterval},
				{orgID: orgB, names: 1, after: saveInterval},
			},
		},
		{
			name:       "When an organization reaches the batch size it should save without waiting for the interval",
			heartbeats: map[uuid.UUID]int{orgA: maxPendingNames},
			runFor:     time.Second,
			want:       []savedHeartbeats{{orgID: orgA, names: maxPendingNames}},
		},
		{
			name:       "When saving fails it should drop the batch and keep running",
			heartbeats: map[uuid.UUID]int{orgA: maxPendingNames + 1},
			saveErr:    errors.New("database is down"),
			runFor:     3 * saveInterval,
			want: []savedHeartbeats{
				{orgID: orgA, names: maxPendingNames},
				{orgID: orgA, names: 1, after: saveInterval},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require := require.New(t)
				log, _ := test.NewNullLogger()
				devices := &fakeDevices{start: time.Now(), err: tc.saveErr}

				var checks HealthChecksType
				checks.Initialize(t.Context(), devices, log)
				for orgID, count := range tc.heartbeats {
					for range count {
						require.NoError(checks.Instance().Add(t.Context(), orgID, "device"))
					}
				}

				time.Sleep(tc.runFor)
				synctest.Wait()
				require.ElementsMatch(tc.want, devices.saved)
			})
		})
	}
}
