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

func TestFederatedDeviceRejectsCredentialMaterial(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*FederatedDevice)
		want   string
	}{
		{
			name: "When the fleet reference contains a password it should reject the projection",
			mutate: func(d *FederatedDevice) {
				d.FleetRef = rawJSON(`{"name":"fleet-1","templateVersion":"1","sourceInstance":"child-1","password":"secret-value"}`)
			},
			want: "forbidden field",
		},
		{
			name: "When a catalog record contains a token it should reject the projection",
			mutate: func(d *FederatedDevice) {
				d.CatalogRefs = rawJSON(`[{"catalog":"default","item":"rhel-9-bootc","token":"secret-value"}]`)
			},
			want: "forbidden field",
		},
		{
			name: "When a repository record contains a password it should reject the projection",
			mutate: func(d *FederatedDevice) {
				d.RepositoryRefs = rawJSON(`[{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git","password":"secret-value"}]`)
			},
			want: "forbidden field",
		},
		{
			name: "When a repository display URL contains userinfo it should reject the projection",
			mutate: func(d *FederatedDevice) {
				d.RepositoryRefs = rawJSON(`[{"name":"app-config","type":"git","displayUrl":"https://user:secret-value@git.example.com/org/repo.git"}]`)
			},
			want: "unsanitized URL",
		},
		{
			name: "When a repository display URL contains a token query parameter it should reject the projection",
			mutate: func(d *FederatedDevice) {
				d.RepositoryRefs = rawJSON(`[{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git?access_token=secret-value"}]`)
			},
			want: "unsanitized URL",
		},
		{
			name: "When a catalog record embeds a TLS key it should reject the projection",
			mutate: func(d *FederatedDevice) {
				d.CatalogRefs = rawJSON(`[{"catalog":"default","item":"rhel-9-bootc","tls.key":"secret-value"}]`)
			},
			want: "forbidden field",
		},
		{
			name: "When a catalog record contains rendered configuration it should reject the projection",
			mutate: func(d *FederatedDevice) {
				d.CatalogRefs = rawJSON(`[{"catalog":"default","item":"rhel-9-bootc","renderedConfig":"secret-value"}]`)
			},
			want: "forbidden field",
		},
		{
			name: "When status contains a password it should reject the projection",
			mutate: func(d *FederatedDevice) {
				d.Status = rawJSON(`{"summary":{"status":"Online"},"password":"secret-value"}`)
			},
			want: "forbidden field",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := validFederatedDevice()
			tt.mutate(device)
			err := device.Validate()
			require.ErrorContains(t, err, tt.want)
			require.NotContains(t, err.Error(), "secret-value")
		})
	}
}

func TestFederatedDeviceAllowsUnknownNonSensitiveReferenceFields(t *testing.T) {
	device := validFederatedDevice()
	device.FleetRef = rawJSON(`{"name":"fleet-1","templateVersion":"1","sourceInstance":"child-1","futureDisplayHint":"future"}`)
	device.CatalogRefs = rawJSON(`[{"catalog":"default","item":"rhel-9-bootc","futureDisplayHint":{"nested":"value"}}]`)
	device.RepositoryRefs = rawJSON(`[{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git","futureDisplayHint":"future"}]`)
	require.NoError(t, device.Validate())
}

func TestFederatedDeviceAllowsFreeFormSystemInfo(t *testing.T) {
	device := validFederatedDevice()
	device.Status = rawJSON(`{"summary":{"status":"Online"},"systemInfo":{"customInfo":{"token":"custom-value"}}}`)
	require.NoError(t, device.Validate())
}

func TestSanitizeRepositoryURL(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr string
	}{
		{
			name:  "When an HTTPS URL has a username and password it should remove userinfo",
			input: "https://user:secret-value@git.example.com/org/repo.git",
			want:  "https://git.example.com/org/repo.git",
		},
		{
			name:  "When an HTTPS URL uses a token as username it should remove userinfo",
			input: "https://token-value@git.example.com/org/repo.git",
			want:  "https://git.example.com/org/repo.git",
		},
		{
			name:  "When the URL has no credentials it should keep it unchanged",
			input: "https://git.example.com/org/repo.git",
			want:  "https://git.example.com/org/repo.git",
		},
		{
			name:  "When an SSH URL has a user it should remove it",
			input: "ssh://git@git.example.com/org/repo.git",
			want:  "ssh://git.example.com/org/repo.git",
		},
		{
			name:  "When an scp-like git URL has a user it should remove it",
			input: "git@github.com:org/repo.git",
			want:  "github.com:org/repo.git",
		},
		{
			name:  "When the URL has credential query parameters it should remove them",
			input: "https://user:secret-value@git.example.com/org/repo.git?access_token=secret-value",
			want:  "https://git.example.com/org/repo.git",
		},
		{
			name:  "When the URL has a credential fragment it should remove it",
			input: "https://git.example.com/org/repo.git#access_token=secret-value",
			want:  "https://git.example.com/org/repo.git",
		},
		{
			name:  "When the URL has benign query parameters and a fragment it should keep them",
			input: "https://git.example.com/org/repo.git?version=1#readme",
			want:  "https://git.example.com/org/repo.git?version=1#readme",
		},
		{
			name:  "When the URL is empty it should return empty",
			input: "",
			want:  "",
		},
		{
			name:    "When the URL has userinfo but no host it should refuse it",
			input:   "https://user:secret-value@",
			wantErr: "invalid repository URL",
		},
		{
			name:    "When the URL is malformed it should refuse it",
			input:   "://bad-url",
			wantErr: "invalid repository URL",
		},
		{
			name:    "When the URL has an invalid escape it should refuse it",
			input:   "https://user:%zz@git.example.com/repo.git",
			wantErr: "invalid repository URL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := SanitizeRepositoryURL(tt.input)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.NotContains(t, err.Error(), "secret-value")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
			require.False(t, URLContainsCredentials(got))
		})
	}
}

func TestURLContainsCredentials(t *testing.T) {
	tests := []struct {
		url  string
		want bool
	}{
		{url: "https://user:secret-value@git.example.com/org/repo.git", want: true},
		{url: "https://token@git.example.com/org/repo.git", want: true},
		{url: "git@github.com:org/repo.git", want: true},
		{url: "https://git.example.com/org/repo.git?access_token=secret-value", want: true},
		{url: "://bad-url", want: true},
		{url: "https://git.example.com/org/repo.git", want: false},
		{url: "https://git.example.com/org/repo.git?version=1", want: false},
		{url: "github.com:org/repo.git", want: false},
		{url: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			require.Equal(t, tt.want, URLContainsCredentials(tt.url))
		})
	}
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
