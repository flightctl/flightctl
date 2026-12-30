package auxiliary

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestApplyRemapOnce(t *testing.T) {
	errRemap := errors.New("no deployment")

	tests := []struct {
		name       string
		withMarker bool
		reused     bool
		results    []error
		wantErrs   []bool
		wantCalls  int
	}{
		{
			name:       "When a reused registry was already remapped in this run it should not remap again",
			withMarker: true,
			reused:     true,
			results:    []error{nil, nil},
			wantErrs:   []bool{false, false},
			wantCalls:  1,
		},
		{
			name:       "When the remap failed it should try again on the next start",
			withMarker: true,
			reused:     true,
			results:    []error{errRemap, nil},
			wantErrs:   []bool{true, false},
			wantCalls:  2,
		},
		{
			name:       "When the registry is new it should remap even though the run has a marker",
			withMarker: true,
			results:    []error{nil, nil},
			wantErrs:   []bool{false, false},
			wantCalls:  2,
		},
		{
			name:      "When the run has no marker path it should remap on every start",
			reused:    true,
			results:   []error{nil, nil},
			wantErrs:  []bool{false, false},
			wantCalls: 2,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			marker := ""
			if test.withMarker {
				marker = filepath.Join(t.TempDir(), "seeded")
			}
			t.Setenv(seedMarkerEnv, marker)

			calls := 0
			previous := ApplyDeltaWorkerRegistryRemap
			t.Cleanup(func() { ApplyDeltaWorkerRegistryRemap = previous })
			ApplyDeltaWorkerRegistryRemap = func(context.Context, string) error {
				calls++
				return test.results[calls-1]
			}

			registry := &Registry{URL: "192.0.2.1:5000", Reused: test.reused}
			for _, wantErr := range test.wantErrs {
				err := registry.applyRemapOnce(context.Background())
				require.Equal(t, wantErr, err != nil, "error: %v", err)
			}
			require.Equal(t, test.wantCalls, calls)
		})
	}
}
