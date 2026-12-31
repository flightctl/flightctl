package projection

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func testDevice() *model.Device {
	status := domain.NewDeviceStatus()
	status.Summary.Status = domain.DeviceSummaryStatusOnline
	return &model.Device{
		Resource: model.Resource{
			OrgID:  uuid.MustParse("11111111-1111-1111-1111-111111111111"),
			Name:   "device-fingerprint",
			Labels: model.MakeJSONMap(map[string]string{"site": "factory-a"}),
		},
		Status: model.MakeJSONField(status),
	}
}

func TestBuildDeviceBaseProjection(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	builder := NewBuilder(WithClock(func() time.Time { return now }))
	device := testDevice()

	got, err := builder.BuildDevice(device, Source{
		Instance:     LocalInstance,
		Organization: device.OrgID.String(),
		IsLocal:      true,
	})
	require.NoError(t, err)

	require.Equal(t, device.OrgID, got.OrgID)
	require.Equal(t, "device-fingerprint", got.Fingerprint)
	require.Equal(t, "device-fingerprint", got.Name)
	require.Equal(t, LocalInstance, got.SourceInstance)
	require.Equal(t, device.OrgID.String(), got.SourceOrg)
	require.True(t, got.IsLocal)
	require.Equal(t, map[string]string{"site": "factory-a"}, map[string]string(got.Labels))
	require.Equal(t, now, got.LastReceivedAt)
	require.NotNil(t, got.Status)

	var status domain.DeviceStatus
	require.NoError(t, json.Unmarshal(got.Status.Data, &status))
	require.Equal(t, domain.DeviceSummaryStatusOnline, status.Summary.Status)

	// EDM-7248 leaves reference records to EDM-7249.
	require.Nil(t, got.FleetRef)
	require.Nil(t, got.CatalogRefs)
	require.Nil(t, got.RepositoryRefs)
}

func TestBuildCopiesLabels(t *testing.T) {
	builder := NewBuilder()
	device := testDevice()

	got, err := builder.BuildDevice(device, Source{Instance: "parent", Organization: "org"})
	require.NoError(t, err)

	got.Labels["site"] = "changed"
	require.Equal(t, "factory-a", device.Labels["site"], "projection labels must not alias the device labels")
}

func TestBuildUsesExplicitFingerprint(t *testing.T) {
	builder := NewBuilder()
	got, err := builder.Build(Input{
		OrgID:       uuid.New(),
		Fingerprint: "fingerprint-1",
		Name:        "friendly-name",
	}, Source{Instance: "child-1", Organization: "child-org", IsLocal: false})
	require.NoError(t, err)
	require.Equal(t, "fingerprint-1", got.Fingerprint)
	require.Equal(t, "friendly-name", got.Name)
	require.False(t, got.IsLocal)
}

func TestBuildDefaultsMissingIdentityParts(t *testing.T) {
	builder := NewBuilder()
	orgID := uuid.New()

	fromName, err := builder.Build(Input{OrgID: orgID, Name: "name-only"}, Source{Instance: "local", Organization: "org"})
	require.NoError(t, err)
	require.Equal(t, "name-only", fromName.Fingerprint)

	fromFingerprint, err := builder.Build(Input{OrgID: orgID, Fingerprint: "fingerprint-only"}, Source{Instance: "local", Organization: "org"})
	require.NoError(t, err)
	require.Equal(t, "fingerprint-only", fromFingerprint.Name)
}

func TestBuildRejectsInvalidInput(t *testing.T) {
	builder := NewBuilder()
	orgID := uuid.New()
	validSource := Source{Instance: "local", Organization: "org"}

	tests := []struct {
		name   string
		input  Input
		source Source
		want   string
	}{
		{
			name:   "When the organization is missing it should reject the projection",
			input:  Input{Name: "device"},
			source: validSource,
			want:   "org_id is required",
		},
		{
			name:   "When the source instance is missing it should reject the projection",
			input:  Input{OrgID: orgID, Name: "device"},
			source: Source{Organization: "org"},
			want:   "source instance is required",
		},
		{
			name:   "When the source organization is missing it should reject the projection",
			input:  Input{OrgID: orgID, Name: "device"},
			source: Source{Instance: "local"},
			want:   "source organization is required",
		},
		{
			name:   "When both name and fingerprint are missing it should reject the projection",
			input:  Input{OrgID: orgID},
			source: validSource,
			want:   "device name or fingerprint is required",
		},
		{
			name:   "When the status is malformed it should reject the projection",
			input:  Input{OrgID: orgID, Name: "device", Status: json.RawMessage(`{`)},
			source: validSource,
			want:   "device status must contain valid JSON",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := builder.Build(tt.input, tt.source)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestBuildDeviceRejectsNilDevice(t *testing.T) {
	_, err := NewBuilder().BuildDevice(nil, Source{Instance: "local", Organization: "org"})
	require.ErrorContains(t, err, "device must not be nil")
}
