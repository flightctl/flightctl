package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestNormalizeFederatedDeviceSortColumns(t *testing.T) {
	tests := []struct {
		name    string
		columns []SortColumn
		want    []SortColumn
		wantErr string
	}{
		{
			name: "When no sort is requested it should default to name with a stable tie-breaker",
			want: []SortColumn{SortByName, SortByFingerprint},
		},
		{
			name:    "When the instance sort is requested it should map to the source instance column",
			columns: []SortColumn{SortByInstance},
			want:    []SortColumn{SortByInstance, SortByFingerprint},
		},
		{
			name:    "When the public last received name is requested it should map to its database column",
			columns: []SortColumn{SortColumn("lastReceivedAt")},
			want:    []SortColumn{SortByLastReceivedAt, SortByFingerprint},
		},
		{
			name:    "When the public instance name is requested it should map to its database column",
			columns: []SortColumn{SortColumn("instance")},
			want:    []SortColumn{SortByInstance, SortByFingerprint},
		},
		{
			name:    "When fingerprint is requested it should not be appended twice",
			columns: []SortColumn{SortByFingerprint},
			want:    []SortColumn{SortByFingerprint},
		},
		{
			name:    "When several sorts are requested it should preserve them and append the tie-breaker",
			columns: []SortColumn{SortByInstance, SortByName},
			want:    []SortColumn{SortByInstance, SortByName, SortByFingerprint},
		},
		{
			name:    "When a sort is repeated it should remove the duplicate",
			columns: []SortColumn{SortByName, SortByName},
			want:    []SortColumn{SortByName, SortByFingerprint},
		},
		{
			name:    "When a sort column is not allowlisted it should reject it",
			columns: []SortColumn{SortColumn("name; DROP TABLE all_devices")},
			wantErr: "unsupported federated device sort column",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeFederatedDeviceSortColumns(tt.columns)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestFederatedDeviceListQueryConstruction(t *testing.T) {
	db := newDryRunDB(t)
	deviceStore := NewFederatedDeviceStore(db, logrus.New())
	orgID := uuid.New()
	instance := "child-1"
	labelSelector := selector.NewLabelSelectorOrDie("site=factory-a")
	fieldSelector := selector.NewFieldSelectorOrDie("metadata.name=device-1")
	order := SortDesc

	query, columns, err := deviceStore.buildFilteredQuery(context.Background(), orgID, FederatedDeviceListParams{
		ListParams: ListParams{
			FieldSelector: fieldSelector,
			LabelSelector: labelSelector,
			SortColumns:   []SortColumn{SortByInstance},
			SortOrder:     &order,
		},
		Instance: &instance,
	})
	require.NoError(t, err)
	require.Equal(t, []SortColumn{SortByInstance, SortByFingerprint}, columns)

	var devices []model.FederatedDevice
	tx := applyFederatedDeviceSort(query, columns, &order).Find(&devices)
	require.NoError(t, tx.Error)
	sql := tx.Statement.SQL.String()
	require.Contains(t, sql, "org_id")
	require.Contains(t, sql, "source_instance")
	require.Contains(t, sql, "labels")
	require.Contains(t, sql, "ORDER BY source_instance desc, fingerprint desc")
	require.NotContains(t, strings.ToLower(sql), "devices ")
}

func TestFederatedDeviceSortValue(t *testing.T) {
	instant := time.Date(2026, 12, 31, 10, 11, 12, 123456789, time.FixedZone("offset", 2*60*60))
	device := model.FederatedDevice{
		Fingerprint:    "fingerprint-1",
		Name:           "device-1",
		SourceInstance: "child-1",
		LastReceivedAt: instant,
		CreatedAt:      instant,
	}

	value, err := federatedDeviceSortValue(device, SortByName)
	require.NoError(t, err)
	require.Equal(t, "device-1", value)
	value, err = federatedDeviceSortValue(device, SortByInstance)
	require.NoError(t, err)
	require.Equal(t, "child-1", value)
	value, err = federatedDeviceSortValue(device, SortByFingerprint)
	require.NoError(t, err)
	require.Equal(t, "fingerprint-1", value)
	value, err = federatedDeviceSortValue(device, SortByLastReceivedAt)
	require.NoError(t, err)
	require.Equal(t, "2026-12-31T08:11:12.123456789Z", value)
	value, err = federatedDeviceSortValue(device, SortByCreatedAt)
	require.NoError(t, err)
	require.Equal(t, "2026-12-31T08:11:12.123456789Z", value)
	_, err = federatedDeviceSortValue(device, SortColumn("unsupported"))
	require.ErrorContains(t, err, "unsupported federated device sort column")
}

func newDryRunDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open("host=localhost user=test dbname=test sslmode=disable"), &gorm.Config{
		DryRun:               true,
		DisableAutomaticPing: true,
	})
	require.NoError(t, err)
	return db
}
