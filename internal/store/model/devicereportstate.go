package model

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// DeviceReportState is the per-device, per-parent report state kept by a
// child. A row is dirty when AckedToken is nil or different from CurrentToken.
type DeviceReportState struct {
	OrgID       uuid.UUID `gorm:"type:uuid;primaryKey"`
	Fingerprint string    `gorm:"primaryKey"`

	// CurrentToken is advanced by the all_devices trigger on every change.
	CurrentToken int64 `gorm:"not null"`

	// AckedToken is the last token acknowledged by the parent.
	AckedToken *int64

	// Deleted marks a tombstone until the parent acknowledges the delete.
	Deleted bool `gorm:"not null"`
}

func (DeviceReportState) TableName() string {
	return "device_report_state"
}

// IsDirty reports whether the current state still has to be sent upstream.
func (s *DeviceReportState) IsDirty() bool {
	if s == nil {
		return false
	}
	return s.AckedToken == nil || *s.AckedToken != s.CurrentToken
}

// Validate checks the identity and token invariants of report state.
func (s *DeviceReportState) Validate() error {
	if s == nil {
		return fmt.Errorf("device report state must not be nil")
	}
	if s.OrgID == uuid.Nil {
		return fmt.Errorf("org_id is required")
	}
	if strings.TrimSpace(s.Fingerprint) == "" {
		return fmt.Errorf("fingerprint is required")
	}
	if s.CurrentToken < 0 {
		return fmt.Errorf("current_token must not be negative")
	}
	if s.AckedToken != nil && *s.AckedToken < 0 {
		return fmt.Errorf("acked_token must not be negative")
	}
	return nil
}
