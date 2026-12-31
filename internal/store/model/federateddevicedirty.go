package model

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// FederatedDeviceDirty is a local device key waiting to be projected into
// all_devices. The local projection worker deletes the row after a successful
// projection.
type FederatedDeviceDirty struct {
	OrgID       uuid.UUID `gorm:"type:uuid;primaryKey"`
	Fingerprint string    `gorm:"primaryKey"`

	// Deleted is set by the delete trigger.
	Deleted bool `gorm:"not null"`
}

func (FederatedDeviceDirty) TableName() string {
	return "federated_device_dirty"
}

// Validate checks the dirty key.
func (d *FederatedDeviceDirty) Validate() error {
	if d == nil {
		return fmt.Errorf("federated device dirty key must not be nil")
	}
	if d.OrgID == uuid.Nil {
		return fmt.Errorf("org_id is required")
	}
	if strings.TrimSpace(d.Fingerprint) == "" {
		return fmt.Errorf("fingerprint is required")
	}
	return nil
}
