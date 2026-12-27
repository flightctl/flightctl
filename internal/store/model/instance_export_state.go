package model

import (
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

const InstanceExportStateRowID = 1

type InstanceExportState struct {
	ID                        int                          `gorm:"primaryKey"`
	Configured                bool                         `gorm:"not null"`
	State                     domain.ParentConnectionState `gorm:"not null"`
	InstanceID                uuid.UUID                    `gorm:"type:uuid"`
	DisplayName               string
	ParentURL                 string
	ReportIntervalSeconds     int `gorm:"not null"`
	LastReportTime            *time.Time
	LastErrorTime             *time.Time
	LastErrorReason           string
	LastErrorMessage          string
	CertificateExpirationTime *time.Time
	Organizations             JSONField[[]domain.ParentConnectionOrganization] `gorm:"type:jsonb"`
	RefusedItemCount          int
	RefusedItems              JSONField[[]domain.ParentConnectionRefusedItem] `gorm:"type:jsonb"`
	UpdatedAt                 time.Time
}

func (InstanceExportState) TableName() string {
	return "instance_export_state"
}
