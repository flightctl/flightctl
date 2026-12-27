package model

import (
	"time"

	"github.com/google/uuid"
)

const InstanceIdentityRowID = 1

type InstanceIdentity struct {
	ID          int       `gorm:"primaryKey"`
	InstanceID  uuid.UUID `gorm:"type:uuid;not null"`
	PrivateKey  string    `gorm:"not null"`
	CSR         []byte    `gorm:"not null"`
	Certificate []byte
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (InstanceIdentity) TableName() string {
	return "instance_identity"
}
