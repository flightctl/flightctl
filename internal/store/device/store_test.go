package device

import (
	"errors"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// TestNewDeviceStore_ReturnsNonNilStore proves the constructor builds a
// working Store without dialing the database. This also exercises the
// cross-package store.NewGenericStore[...] wiring, proving it compiles and
// runs at construction time with a nil DB handle.
func TestNewDeviceStore_ReturnsNonNilStore(t *testing.T) {
	req := require.New(t)

	s := NewDeviceStore(nil, logrus.New())

	req.NotNil(s)
}

func TestPreserveDeltaEstimatesFromSnapshot(t *testing.T) {
	storedSize := "12 KiB"
	callerSize := "99 MiB"
	storedEstimates := &model.DeviceDeltaEstimates{
		OS: &model.DeviceDeltaEstimate{DeltaSize: &storedSize},
	}
	callerEstimates := &model.DeviceDeltaEstimates{
		OS: &model.DeviceDeltaEstimate{DeltaSize: &callerSize},
	}

	tests := []struct {
		name     string
		existing *model.Device
		want     *model.DeviceDeltaEstimates
	}{
		{
			name: "When the snapshot has no service conditions it should clear caller-supplied estimates",
			want: nil,
		},
		{
			name: "When the snapshot has no estimates it should clear caller-supplied estimates",
			existing: &model.Device{
				ServiceConditions: model.MakeJSONField(model.ServiceConditions{}),
			},
			want: nil,
		},
		{
			name: "When the snapshot has estimates it should preserve them",
			existing: &model.Device{
				ServiceConditions: model.MakeJSONField(model.ServiceConditions{DeltaEstimates: storedEstimates}),
			},
			want: storedEstimates,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updated := &model.Device{
				ServiceConditions: model.MakeJSONField(model.ServiceConditions{DeltaEstimates: callerEstimates}),
			}

			preserveDeltaEstimatesFromSnapshot(updated, tt.existing)

			require.NotNil(t, updated.ServiceConditions)
			require.Equal(t, tt.want, updated.ServiceConditions.Data.DeltaEstimates)
		})
	}
}

func TestAnnotationsToWrite(t *testing.T) {
	stored := func(annotations map[string]string) *domain.Device {
		return &domain.Device{Metadata: domain.ObjectMeta{Annotations: &annotations}}
	}

	tests := []struct {
		name        string
		current     *domain.Device
		annotations map[string]string
		deleteKeys  []string
		merge       AnnotationMergeFunc
		want        map[string]string
		wantErr     bool
	}{
		{
			name:        "When there is no merge it should apply the given annotations",
			current:     stored(map[string]string{"keep": "yes", "replace": "old"}),
			annotations: map[string]string{"replace": "new"},
			deleteKeys:  []string{"keep"},
			want:        map[string]string{"replace": "new"},
		},
		{
			name:        "When a merge is given it should replace the given annotations",
			current:     stored(map[string]string{"sessions": "stored"}),
			annotations: map[string]string{"sessions": "from the caller"},
			merge: func(*domain.Device) (map[string]string, []string, error) {
				return map[string]string{"sessions": "from the merge"}, nil, nil
			},
			want: map[string]string{"sessions": "from the merge"},
		},
		{
			name:    "When a merge reads the device it should see what is stored now",
			current: stored(map[string]string{"sessions": "a", "unrelated": "untouched"}),
			merge: func(current *domain.Device) (map[string]string, []string, error) {
				// The whole point of the option: the new value is a function
				// of the value this attempt is about to overwrite, so an entry
				// another writer stored in the meantime is carried forward.
				return map[string]string{"sessions": (*current.Metadata.Annotations)["sessions"] + "b"}, nil, nil
			},
			want: map[string]string{"sessions": "ab", "unrelated": "untouched"},
		},
		{
			name:    "When a merge asks for a deletion it should remove only that key",
			current: stored(map[string]string{"sessions": "a", "unrelated": "untouched"}),
			merge: func(*domain.Device) (map[string]string, []string, error) {
				return nil, []string{"sessions"}, nil
			},
			want: map[string]string{"unrelated": "untouched"},
		},
		{
			name:    "When a merge fails it should write nothing",
			current: stored(map[string]string{"sessions": "a"}),
			merge: func(*domain.Device) (map[string]string, []string, error) {
				return nil, nil, errors.New("the stored list could not be read")
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := annotationsToWrite(tt.current, tt.annotations, tt.deleteKeys, tt.merge)
			if tt.wantErr {
				require.Error(t, err)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestStaleStatusVersion(t *testing.T) {
	version := func(v int64) *int64 { return &v }
	tests := []struct {
		name     string
		incoming *int64
		stored   *int64
		stale    bool
	}{
		{name: "When the incoming version is absent it should not be stale", stored: version(5)},
		{name: "When the stored version is absent it should accept the first version", incoming: version(1)},
		{name: "When the incoming version is higher it should accept it", incoming: version(6), stored: version(5)},
		{name: "When the incoming version equals the stored version it should be stale", incoming: version(5), stored: version(5), stale: true},
		{name: "When the incoming version is lower it should be stale", incoming: version(4), stored: version(5), stale: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.stale, staleStatusVersion(tt.incoming, tt.stored))
		})
	}
}

func TestAnnotationMergeOfReportsTheConfiguredMerge(t *testing.T) {
	require.Nil(t, AnnotationMergeOf())

	merge := func(*domain.Device) (map[string]string, []string, error) { return nil, nil, nil }
	require.NotNil(t, AnnotationMergeOf(WithAnnotationMerge(merge)))
}

func TestStoredStatusVersion(t *testing.T) {
	version := int64(7)
	require.Nil(t, storedStatusVersion(nil))
	require.Nil(t, storedStatusVersion(&domain.Device{}))
	require.Nil(t, storedStatusVersion(&domain.Device{Status: &domain.DeviceStatus{}}))
	require.Equal(t, &version, storedStatusVersion(&domain.Device{Status: &domain.DeviceStatus{AgentStatusVersion: &version}}))
}

func TestMergeInternalServiceConditions(t *testing.T) {
	summary := &domain.DeviceApplicationsSummaryStatus{Status: domain.ApplicationsSummaryStatusHealthy}
	version := int64(7)
	device := &model.Device{}
	device.ServiceConditions = model.MakeJSONField(model.ServiceConditions{})

	mergeInternalServiceConditions(device, &model.ServiceConditions{
		ApplicationSummary:        summary,
		ApplicationSummaryVersion: &version,
	})
	require.Equal(t, summary, device.ServiceConditions.Data.ApplicationSummary)
	require.Equal(t, &version, device.ServiceConditions.Data.ApplicationSummaryVersion)

	mergeInternalServiceConditions(device, nil)
	require.Equal(t, summary, device.ServiceConditions.Data.ApplicationSummary)
	require.Equal(t, &version, device.ServiceConditions.Data.ApplicationSummaryVersion)
}

func TestDeviceMutationApplicationSummaryStash(t *testing.T) {
	summary := &domain.DeviceApplicationsSummaryStatus{Status: domain.ApplicationsSummaryStatusHealthy}
	version := int64(7)

	mutation := &DeviceMutation{ServiceConditions: &model.ServiceConditions{
		ApplicationSummary:        summary,
		ApplicationSummaryVersion: &version,
	}}
	stash := mutation.ApplicationSummaryStash()
	require.Equal(t, summary, stash.Summary)
	require.Equal(t, &version, stash.Version)

	mutation.ClearApplicationSummaryStash()
	require.Nil(t, mutation.ServiceConditions.ApplicationSummary)
	require.Nil(t, mutation.ServiceConditions.ApplicationSummaryVersion)

	mutation.SetApplicationSummaryStash(&domain.ApplicationSummaryStash{Summary: summary, Version: &version})
	require.Equal(t, summary, mutation.ServiceConditions.ApplicationSummary)
	require.Equal(t, &version, mutation.ServiceConditions.ApplicationSummaryVersion)
}
