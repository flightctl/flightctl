package model

import (
	"time"

	"github.com/google/uuid"
)

type Organization struct {
	ID uuid.UUID `gorm:"type:uuid;primary_key" selector:"metadata.name"`

	// Display name of the organization.
	DisplayName string `json:"display_name"`

	// External identifier of the organization in the configured IdP.
	ExternalID string `json:"external_id"`

	OCIRepositoryRevision int64 `gorm:"not null;default:0" json:"-"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}
