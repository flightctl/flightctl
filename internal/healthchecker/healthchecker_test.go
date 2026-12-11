package healthchecker

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type heartbeatRecorder chan []string

func (r heartbeatRecorder) Healthcheck(ctx context.Context, _ uuid.UUID, names []string) error {
	select {
	case r <- names:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestHealthcheckerUsesItsOwnStore(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	log := logrus.New()
	orgID := uuid.New()

	for _, name := range []string{"first device", "second device"} {
		recorder := make(heartbeatRecorder, 1)
		checker, err := New(recorder, log)
		require.NoError(t, err)
		stop := checker.Start(ctx)
		t.Cleanup(stop)
		for range maxPendingNames {
			require.NoError(t, checker.Add(ctx, orgID, name))
		}
		select {
		case names := <-recorder:
			require.Len(t, names, maxPendingNames)
			for _, got := range names {
				require.Equal(t, name, got)
			}
		case <-ctx.Done():
			t.Fatal("health checker did not write to its store")
		}
		stop()
	}
}
