package model

import (
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
)

const (
	DeltaGenerationPending    = "pending"
	DeltaGenerationInProgress = "in_progress"
	DeltaGenerationSucceeded  = "succeeded"
	DeltaGenerationFailed     = "failed"
	DeltaGenerationRejected   = "rejected"

	DeltaPrepareWaiting  = "waiting"
	DeltaPrepareFailing  = "failing"
	DeltaPrepareComplete = "complete"
	DeltaPrepareFailed   = "failed"
)

type DeltaGeneration struct {
	OrgID           uuid.UUID `gorm:"type:uuid;primaryKey"`
	ImageRepository string    `gorm:"type:text;primaryKey"`
	SourceDigest    string    `gorm:"type:text;primaryKey"`
	TargetDigest    string    `gorm:"type:text;primaryKey"`

	DeltaRef        *string
	SizeBytes       *int64
	Status          string `gorm:"type:text"`
	LastVerifiedAt  *time.Time
	GeneratedAt     *time.Time
	ResourceVersion int64
	Phase           *string
	UpdatedAt       time.Time
}

func (DeltaGeneration) TableName() string {
	return "delta_generations"
}

type DeltaPrepare struct {
	ID                      uuid.UUID  `gorm:"type:uuid;primaryKey"`
	OrgID                   uuid.UUID  `gorm:"type:uuid;index"`
	Kind                    string     `gorm:"type:text"`
	Name                    string     `gorm:"type:text"`
	ObjectUID               *uuid.UUID `gorm:"type:uuid"` // nil if the fleet or device no longer exists
	TemplateVersion         *string    `gorm:"type:text"`
	Generation              *int64
	SourceResourceVersion   int64
	Deadline                *time.Time
	CreatedAt               time.Time
	PendingGenerationsCount int    `gorm:"not null;default:0"`
	Status                  string `gorm:"type:text"`
	ResourceVersion         int64
}

func (DeltaPrepare) TableName() string {
	return "delta_prepares"
}

// Object returns the fleet or device that the prepare belongs to.
func (p *DeltaPrepare) Object() domain.ObjectReference {
	object := domain.ObjectReference{Kind: p.Kind, Name: p.Name}
	if p.ObjectUID != nil {
		uid := p.ObjectUID.String()
		object.Uid = &uid
	}
	return object
}

// MatchesTarget compares the desired fleet template or standalone device generation.
// SourceResourceVersion is checked separately when ordering prepare events.
func (p *DeltaPrepare) MatchesTarget(templateVersion *string, generation *int64) bool {
	return equalPointer(p.TemplateVersion, templateVersion) && equalPointer(p.Generation, generation)
}

func equalPointer[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// DeltaPrepareGeneration is the join row that attaches a DeltaPrepare to the
// DeltaGeneration keys it is waiting on. Completed prevents a redelivered
// terminal-generation notification from decrementing the prepare again.
type DeltaPrepareGeneration struct {
	PrepareID       uuid.UUID `gorm:"type:uuid;primaryKey"`
	OrgID           uuid.UUID `gorm:"type:uuid;primaryKey"`
	ImageRepository string    `gorm:"type:text;primaryKey"`
	SourceDigest    string    `gorm:"type:text;primaryKey"`
	TargetDigest    string    `gorm:"type:text;primaryKey"`
	Completed       bool      `gorm:"not null;default:false"`
}

func (DeltaPrepareGeneration) TableName() string {
	return "delta_prepare_generations"
}
