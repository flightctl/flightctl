package model

import "github.com/google/uuid"

// FleetRepository says that the template of a fleet refers to a repository. It
// has no foreign key to the repository.
type FleetRepository struct {
	RepositoryOrgID uuid.UUID `gorm:"type:uuid;primaryKey"`
	RepositoryName  string    `gorm:"primaryKey"`
	FleetOrgID      uuid.UUID `gorm:"type:uuid;primaryKey"`
	FleetName       string    `gorm:"primaryKey"`
	Fleet           Fleet     `gorm:"foreignKey:FleetOrgID,FleetName;references:OrgID,Name;constraint:OnDelete:CASCADE"`
}

func (FleetRepository) TableName() string { return "fleet_repos" }

// DeviceRepository says that the spec of a device without an owner refers to a
// repository. It has no foreign key to the repository.
type DeviceRepository struct {
	RepositoryOrgID uuid.UUID `gorm:"type:uuid;primaryKey"`
	RepositoryName  string    `gorm:"primaryKey"`
	DeviceOrgID     uuid.UUID `gorm:"type:uuid;primaryKey"`
	DeviceName      string    `gorm:"primaryKey"`
	Device          Device    `gorm:"foreignKey:DeviceOrgID,DeviceName;references:OrgID,Name;constraint:OnDelete:CASCADE"`
}

func (DeviceRepository) TableName() string { return "device_repos" }
