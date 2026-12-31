package model

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/schema"
)

func rawJSON(value string) *JSONField[json.RawMessage] {
	return &JSONField[json.RawMessage]{Data: json.RawMessage(value)}
}

func validFederatedDevice() *FederatedDevice {
	return &FederatedDevice{
		OrgID:          uuid.New(),
		Fingerprint:    "fingerprint-1",
		Name:           "device-1",
		SourceInstance: "child-1",
		SourceOrg:      "child-org",
		IsLocal:        false,
		Labels:         JSONMap[string, string]{"site": "factory-a"},
		Status:         rawJSON(`{"summary":{"status":"Online"}}`),
		FleetRef:       rawJSON(`{"name":"fleet-1","templateVersion":"1","sourceInstance":"child-1"}`),
		CatalogRefs:    rawJSON(`[{"catalog":"default","item":"rhel-9-bootc"}]`),
		RepositoryRefs: rawJSON(`[{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git"}]`),
		LastReceivedAt: time.Now().UTC(),
		CreatedAt:      time.Now().UTC(),
		UpdatedAt:      time.Now().UTC(),
	}
}

func TestFederatedDeviceTableName(t *testing.T) {
	require.Equal(t, "all_devices", FederatedDevice{}.TableName())
}

func TestFederatedDeviceValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*FederatedDevice)
		wantErr string
	}{
		{
			name:   "When the projection is complete it should accept it",
			mutate: func(*FederatedDevice) {},
		},
		{
			name:    "When the organization is missing it should reject it",
			mutate:  func(d *FederatedDevice) { d.OrgID = uuid.Nil },
			wantErr: "org_id is required",
		},
		{
			name:    "When the fingerprint is missing it should reject it",
			mutate:  func(d *FederatedDevice) { d.Fingerprint = " " },
			wantErr: "fingerprint is required",
		},
		{
			name:    "When the name is missing it should reject it",
			mutate:  func(d *FederatedDevice) { d.Name = "" },
			wantErr: "name is required",
		},
		{
			name:    "When the source instance is missing it should reject it",
			mutate:  func(d *FederatedDevice) { d.SourceInstance = "" },
			wantErr: "source_instance is required",
		},
		{
			name:    "When the source organization is missing it should reject it",
			mutate:  func(d *FederatedDevice) { d.SourceOrg = "" },
			wantErr: "source_org is required",
		},
		{
			name:    "When the status is malformed it should reject it",
			mutate:  func(d *FederatedDevice) { d.Status = rawJSON(`{"summary":`) },
			wantErr: "status must contain valid JSON",
		},
		{
			name:    "When the fleet reference is malformed it should reject it",
			mutate:  func(d *FederatedDevice) { d.FleetRef = rawJSON(`not-json`) },
			wantErr: "fleet_ref must contain valid JSON",
		},
		{
			name:    "When the catalog references are malformed it should reject it",
			mutate:  func(d *FederatedDevice) { d.CatalogRefs = rawJSON(`[1,`) },
			wantErr: "catalog_refs must contain valid JSON",
		},
		{
			name:    "When the repository references are malformed it should reject it",
			mutate:  func(d *FederatedDevice) { d.RepositoryRefs = rawJSON(`{`) },
			wantErr: "repository_refs must contain valid JSON",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := validFederatedDevice()
			tt.mutate(device)
			err := device.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestFederatedDeviceValidateNil(t *testing.T) {
	var device *FederatedDevice
	require.ErrorContains(t, device.Validate(), "must not be nil")
}

func TestFederatedDeviceStatusValue(t *testing.T) {
	device := validFederatedDevice()
	status, err := device.StatusValue()
	require.NoError(t, err)
	require.NotNil(t, status)
	require.Equal(t, "Online", string(status.Summary.Status))

	device.Status = nil
	status, err = device.StatusValue()
	require.NoError(t, err)
	require.Nil(t, status)
}

func TestFederatedDeviceSchemaIdentityAndIndexes(t *testing.T) {
	parsed, err := schema.ParseWithSpecialTableName(&FederatedDevice{}, &schemaCache, schema.NamingStrategy{IdentifierMaxLength: 64}, "")
	require.NoError(t, err)
	require.Equal(t, "all_devices", parsed.Table)

	primary := make([]string, 0, len(parsed.PrimaryFields))
	for _, field := range parsed.PrimaryFields {
		primary = append(primary, field.DBName)
	}
	require.Equal(t, []string{"org_id", "fingerprint"}, primary)

	indexes := parsed.ParseIndexes()
	require.Contains(t, indexes, "idx_all_devices_org_source_instance")
	require.Contains(t, indexes, "idx_all_devices_org_name")

	instanceFields := indexFieldNames(indexes["idx_all_devices_org_source_instance"])
	require.Equal(t, []string{"org_id", "source_instance"}, instanceFields)
	nameFields := indexFieldNames(indexes["idx_all_devices_org_name"])
	require.Equal(t, []string{"org_id", "name"}, nameFields)
}

func indexFieldNames(index schema.Index) []string {
	names := make([]string, 0, len(index.Fields))
	for _, field := range index.Fields {
		names = append(names, field.DBName)
	}
	return names
}

var schemaCache sync.Map

func TestDeviceReportStateValidateAndDirty(t *testing.T) {
	orgID := uuid.New()
	acked := int64(1)
	state := &DeviceReportState{OrgID: orgID, Fingerprint: "fingerprint-1", CurrentToken: 2, AckedToken: &acked}
	require.NoError(t, state.Validate())
	require.True(t, state.IsDirty())

	state.AckedToken = nil
	require.True(t, state.IsDirty())
	state.AckedToken = &state.CurrentToken
	require.False(t, state.IsDirty())

	state.OrgID = uuid.Nil
	require.ErrorContains(t, state.Validate(), "org_id is required")
	state.OrgID = orgID
	state.Fingerprint = ""
	require.ErrorContains(t, state.Validate(), "fingerprint is required")
	state.Fingerprint = "fingerprint-1"
	state.CurrentToken = -1
	require.ErrorContains(t, state.Validate(), "current_token must not be negative")
}

func TestFederatedDeviceDirtyValidate(t *testing.T) {
	dirty := &FederatedDeviceDirty{OrgID: uuid.New(), Fingerprint: "fingerprint-1"}
	require.NoError(t, dirty.Validate())

	dirty.OrgID = uuid.Nil
	require.ErrorContains(t, dirty.Validate(), "org_id is required")
	dirty.OrgID = uuid.New()
	dirty.Fingerprint = ""
	require.ErrorContains(t, dirty.Validate(), "fingerprint is required")
}

func TestFederatedDeviceSelectors(t *testing.T) {
	resolver, err := selector.SelectorFieldResolver(&FederatedDevice{})
	require.NoError(t, err)

	tests := []struct {
		name      string
		fieldName string
	}{
		{name: "metadata.fingerprint", fieldName: "fingerprint"},
		{name: "metadata.name", fieldName: "name"},
		{name: "metadata.instance", fieldName: "source_instance"},
		{name: "metadata.sourceOrganization", fieldName: "source_org"},
		{name: "metadata.isLocal", fieldName: "is_local"},
		{name: "metadata.lastReceivedAt", fieldName: "last_received_at"},
		{name: "metadata.creationTimestamp", fieldName: "created_at"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fields, err := resolver.ResolveFields(selector.NewSelectorName(tt.name))
			require.NoError(t, err)
			require.Len(t, fields, 1)
			require.Equal(t, tt.fieldName, fields[0].FieldName)
		})
	}

	labels, err := resolver.ResolveFields(selector.NewHiddenSelectorName("metadata.labels"))
	require.NoError(t, err)
	require.Len(t, labels, 1)
	require.Equal(t, "labels", labels[0].FieldName)
}
