package logs

import (
	"context"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/stretchr/testify/require"
)

// errSequenceContext returns a different Err result on each call, so a test can
// place a cancellation between two context checks without depending on timing.
type errSequenceContext struct {
	context.Context
	errs []error
}

func (c *errSequenceContext) Err() error {
	err := c.errs[0]
	if len(c.errs) > 1 {
		c.errs = c.errs[1:]
	}
	return err
}

func TestScanAliveErrorPrecedence(t *testing.T) {
	testCases := []struct {
		name    string
		ctx     *errSequenceContext
		scanCtx *errSequenceContext
		wantErr error
	}{
		{
			name:    "When the caller cancels before the scan state is read it should return the caller's error",
			ctx:     &errSequenceContext{Context: context.Background(), errs: []error{nil, context.Canceled}},
			wantErr: context.Canceled,
		},
		{
			name:    "When the caller cancels after the scan state is read it should return the caller's error",
			ctx:     &errSequenceContext{Context: context.Background(), errs: []error{nil, nil, context.Canceled}},
			wantErr: context.Canceled,
		},
		{
			name:    "When the scan deadline expires it should report an incomplete scan",
			ctx:     &errSequenceContext{Context: context.Background(), errs: []error{nil}},
			scanCtx: &errSequenceContext{Context: context.Background(), errs: []error{context.DeadlineExceeded}},
			wantErr: errors.ErrLogScanIncomplete,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			scanCtx := tc.scanCtx
			if scanCtx == nil {
				scanCtx = tc.ctx
			}
			err := scanAlive(tc.ctx, scanCtx, time.Minute)
			require.ErrorIs(err, tc.wantErr)
			if tc.wantErr == context.Canceled {
				require.NotErrorIs(err, errors.ErrLogScanIncomplete)
			}
		})
	}
}
