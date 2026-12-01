package model

import (
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

type EnrollmentAdmission struct {
	Resource
	AdmissionID       uuid.UUID `gorm:"type:uuid;primaryKey;uniqueIndex"`
	Actor             string
	CertificateName   string
	PolicyName        string
	PolicyVersion     string
	EnrollmentRequest *JSONField[domain.EnrollmentRequest] `gorm:"type:jsonb"`
}

type EnrollmentEventPublication struct {
	OrgID uuid.UUID                `gorm:"type:uuid;primaryKey"`
	Name  string                   `gorm:"primaryKey"`
	Event *JSONField[domain.Event] `gorm:"type:jsonb;not null"`
}
