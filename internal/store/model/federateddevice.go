package model

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

// FederatedDevice is the flattened, self-contained projection of a device in
// the all_devices inventory. It deliberately has no foreign keys: a row must
// survive independently of local devices, fleets, catalogs, repositories, and
// organizations so that a parent can keep showing a child device even when the
// referenced objects do not exist locally.
//
// The primary key is (org_id, fingerprint). Within one organization a device
// reported by several instances has exactly one row.
type FederatedDevice struct {
	OrgID uuid.UUID `gorm:"type:uuid;primaryKey;index:,composite:org_source_instance,priority:1;index:,composite:org_name,priority:1" selector:"metadata.orgid,hidden,private"`

	// Fingerprint is the device identity derived from its public key.
	Fingerprint string `gorm:"primaryKey" selector:"metadata.fingerprint"`

	// Name is the device name on the source instance. It equals the
	// fingerprint for a default agent identity.
	Name string `gorm:"index:,composite:org_name,priority:2" selector:"metadata.name"`

	// SourceInstance is the identity of the instance that owns the device.
	SourceInstance string `gorm:"index:,composite:org_source_instance,priority:2" selector:"metadata.instance"`

	// SourceOrg is the organization of the device on the source instance.
	SourceOrg string `selector:"metadata.sourceOrganization"`

	// IsLocal is true for devices of this instance.
	IsLocal bool `selector:"metadata.isLocal"`

	// Labels are the device labels.
	Labels JSONMap[string, string] `gorm:"type:jsonb" selector:"metadata.labels,hidden,private"`

	// Status is the last reported device status, stored as received.
	Status *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// FleetRef is the flattened fleet association, stored as received.
	FleetRef *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// CatalogRefs is the array of flattened catalog item display records.
	CatalogRefs *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// RepositoryRefs is the array of sanitized repository display records.
	RepositoryRefs *JSONField[json.RawMessage] `gorm:"type:jsonb"`

	// LastReceivedAt is when the parent last received this device from its
	// source.
	LastReceivedAt time.Time `selector:"metadata.lastReceivedAt"`

	CreatedAt time.Time `selector:"metadata.creationTimestamp"`
	UpdatedAt time.Time
}

// TableName keeps the federated inventory physically separate from the local
// devices table.
func (FederatedDevice) TableName() string {
	return "all_devices"
}

// Validate checks the identity and required projection fields of a federated
// device. It intentionally does not resolve references.
func (d *FederatedDevice) Validate() error {
	if d == nil {
		return fmt.Errorf("federated device must not be nil")
	}
	if d.OrgID == uuid.Nil {
		return fmt.Errorf("org_id is required")
	}
	if strings.TrimSpace(d.Fingerprint) == "" {
		return fmt.Errorf("fingerprint is required")
	}
	if strings.TrimSpace(d.Name) == "" {
		return fmt.Errorf("name is required")
	}
	if strings.TrimSpace(d.SourceInstance) == "" {
		return fmt.Errorf("source_instance is required")
	}
	if strings.TrimSpace(d.SourceOrg) == "" {
		return fmt.Errorf("source_org is required")
	}
	if err := validateRawJSON("status", d.Status); err != nil {
		return err
	}
	if err := validateRawJSON("fleet_ref", d.FleetRef); err != nil {
		return err
	}
	if err := validateRawJSON("catalog_refs", d.CatalogRefs); err != nil {
		return err
	}
	if err := validateRawJSON("repository_refs", d.RepositoryRefs); err != nil {
		return err
	}
	return nil
}

func validateRawJSON(field string, value *JSONField[json.RawMessage]) error {
	if value == nil || len(value.Data) == 0 {
		return nil
	}
	if !json.Valid(value.Data) {
		return fmt.Errorf("%s must contain valid JSON", field)
	}
	return nil
}

// StatusValue decodes the stored status using the public device status shape.
// It returns nil when the projection has no status.
func (d *FederatedDevice) StatusValue() (*domain.DeviceStatus, error) {
	if d == nil || d.Status == nil || len(d.Status.Data) == 0 {
		return nil, nil
	}
	var status domain.DeviceStatus
	if err := json.Unmarshal(d.Status.Data, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// FederatedFleetRef is the flattened fleet association stored in fleet_ref.
type FederatedFleetRef struct {
	Name            string `json:"name"`
	TemplateVersion string `json:"templateVersion"`
	SourceInstance  string `json:"sourceInstance"`
}

// FederatedCatalogItemRef is the allowlisted catalog item display record
// stored in catalog_refs.
type FederatedCatalogItemRef struct {
	Catalog          string `json:"catalog"`
	Item             string `json:"item"`
	Version          string `json:"version"`
	Channel          string `json:"channel"`
	DisplayName      string `json:"displayName"`
	ShortDescription string `json:"shortDescription"`
	Icon             string `json:"icon"`
	Provider         string `json:"provider"`
	Category         string `json:"category"`
	Type             string `json:"type"`
	ResolvedImage    string `json:"resolvedImage"`
	Deprecated       bool   `json:"deprecated"`
}

// FederatedRepositoryRef is the sanitized repository display record stored in
// repository_refs.
type FederatedRepositoryRef struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	DisplayURL string `json:"displayUrl"`
}

// AllDevice is an alias that makes the all_devices purpose explicit at call
// sites that prefer it.
type AllDevice = FederatedDevice
