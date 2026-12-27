package model

import (
	"time"

	"github.com/google/uuid"
	"github.com/samber/lo"
	"gorm.io/gorm"
)

// NamedResource is a Resource in a table whose rows have no column uid, so that
// the organization and the name identify them. Its fields are the same as those
// of Resource.
type NamedResource struct {
	UID             uuid.UUID               `gorm:"-" json:"-"`
	OrgID           uuid.UUID               `gorm:"type:uuid;primaryKey;index:,composite:org_name,priority:1"`
	Organization    Organization            `gorm:"foreignKey:OrgID"`
	Name            string                  `gorm:"primaryKey;index:,composite:org_name,priority:2" selector:"metadata.name"`
	Owner           *string                 `gorm:"index:owner_idx" selector:"metadata.owner"`
	OwnerUID        *uuid.UUID              `gorm:"-" json:"-"`
	Labels          JSONMap[string, string] `gorm:"type:jsonb" selector:"metadata.labels,hidden,private"`
	Annotations     JSONMap[string, string] `gorm:"type:jsonb" selector:"metadata.annotations,hidden,private"`
	Generation      *int64
	ResourceVersion *int64
	CreatedAt       time.Time `selector:"metadata.creationTimestamp"`
	UpdatedAt       time.Time
	DeletedAt       gorm.DeletedAt `gorm:"index"`
}

func (r *NamedResource) BeforeCreate(_ *gorm.DB) error {
	if len(r.Name) == 0 {
		r.Name = uuid.New().String()
	}
	return nil
}

func (r *NamedResource) resource() *Resource { return (*Resource)(r) }

// GetUID returns the zero UID, because the table has no column for it.
func (r *NamedResource) GetUID() uuid.UUID { return uuid.Nil }

func (r *NamedResource) SetUID(uuid.UUID) {}

func (r *NamedResource) GetName() string                          { return r.Name }
func (r *NamedResource) GetOrgID() uuid.UUID                      { return r.OrgID }
func (r *NamedResource) SetOrgID(orgID uuid.UUID)                 { r.OrgID = orgID }
func (r *NamedResource) GetResourceVersion() *int64               { return r.ResourceVersion }
func (r *NamedResource) SetResourceVersion(version *int64)        { r.ResourceVersion = version }
func (r *NamedResource) GetGeneration() *int64                    { return r.Generation }
func (r *NamedResource) SetGeneration(generation *int64)          { r.Generation = generation }
func (r *NamedResource) GetOwner() *string                        { return r.Owner }
func (r *NamedResource) SetOwner(owner *string)                   { r.Owner = owner }
func (r *NamedResource) GetOwnerUID() *uuid.UUID                  { return nil }
func (r *NamedResource) SetOwnerUID(*uuid.UUID)                   {}
func (r *NamedResource) GetLabels() JSONMap[string, string]       { return r.Labels }
func (r *NamedResource) SetLabels(labels JSONMap[string, string]) { r.Labels = labels }
func (r *NamedResource) GetAnnotations() JSONMap[string, string]  { return r.Annotations }
func (r *NamedResource) SetAnnotations(a JSONMap[string, string]) { r.Annotations = a }
func (r *NamedResource) GetTimestamp() time.Time                  { return r.CreatedAt }
func (r *NamedResource) GetNonNilFieldsFromResource() []string {
	return lo.Without(r.resource().GetNonNilFieldsFromResource(), "owner_uid")
}
