package model

import (
	"context"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"gorm.io/gorm"
)

type Resource struct {
	// Identifies the object for its whole life. Assigned by the server. Immutable.
	UID uuid.UUID `gorm:"column:uid;type:uuid;primaryKey;default:gen_random_uuid()" selector:"metadata.uid"`

	// Uniquely identifies the organization the resource belongs to.
	// Assigned by IAM. Immutable.
	OrgID        uuid.UUID    `gorm:"type:uuid;not null;uniqueIndex:,composite:org_name_uq,priority:1"`
	Organization Organization `gorm:"foreignKey:OrgID"`

	// Uniquely identifies the resource within an organization and schema.
	// Depending on the schema (kind), assigned by the device management system or the crypto identity of the device (public key). Immutable.
	// This may become a URN later, so it's important API users treat this as an opaque handle.
	Name string `gorm:"not null;uniqueIndex:,composite:org_name_uq,priority:2" selector:"metadata.name"`

	// User-defined name, if non-null used in the UI as a more human-friendly alias to the resource ID.
	// DisplayName string

	// The "kind/name" of the resource owner of this resource.
	Owner *string `gorm:"index:owner_idx" selector:"metadata.owner"`

	// The UID of the owner. Empty if the owner no longer exists.
	OwnerUID *uuid.UUID `gorm:"type:uuid" selector:"metadata.ownerUid"`

	// Labels associated with the resource, used for selecting and querying objects.
	// Labels are stored as a JSONB object, supporting flexible indexing and querying capabilities.
	Labels JSONMap[string, string] `gorm:"type:jsonb" selector:"metadata.labels,hidden,private"`

	// Annotations associated with the resource, used for storing additional metadata.
	// Similar to labels, annotations are stored as a JSONB object to support flexible indexing and querying.
	Annotations JSONMap[string, string] `gorm:"type:jsonb" selector:"metadata.annotations,hidden,private"`

	Generation      *int64
	ResourceVersion *int64
	CreatedAt       time.Time `selector:"metadata.creationTimestamp"`
	UpdatedAt       time.Time
	DeletedAt       gorm.DeletedAt `gorm:"index"`
}

// clonePtr copies the pointed-to value into a new allocation instead of
// aliasing the caller's pointer. Model<->API conversions (NewXFromApiResource,
// ToApiResource) must use this for Generation/Owner: GORM's map-based Updates()
// writes new column values back into the model struct's fields in place, so an
// aliased pointer would let that write silently mutate the caller's object too
// (e.g. corrupting a pre-mutation "before" snapshot used for event diffing).
func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// UIDToAPI returns nil for an object that has no UID yet.
func UIDToAPI(uid uuid.UUID) *string {
	if uid == uuid.Nil {
		return nil
	}
	value := uid.String()
	return &value
}

// UIDFromAPI returns the zero UID if value is nil.
func UIDFromAPI(value *string) (uuid.UUID, error) {
	if value == nil {
		return uuid.Nil, nil
	}
	return uuid.Parse(*value)
}

// optionalUIDFromAPI returns nil if value is nil.
func optionalUIDFromAPI(value *string) (*uuid.UUID, error) {
	uid, err := UIDFromAPI(value)
	return lo.EmptyableToPtr(uid), err
}

func (r *Resource) BeforeCreate(tx *gorm.DB) error {
	if r.UID == uuid.Nil {
		r.UID = uuid.New()
	}
	if len(r.Name) == 0 {
		r.Name = uuid.New().String()
	}
	return nil
}

type APIResourceOption func(*apiResourceOptions)

type apiResourceOptions struct {
	devicesSummary       *domain.DevicesSummary // Used by Fleet
	isRendered           bool                   // Used by Device
	knownRenderedVersion *string
	ctx                  context.Context
}

func WithRendered(ctx context.Context, knownRenderedVersion *string) APIResourceOption {
	return func(o *apiResourceOptions) {
		o.isRendered = true
		o.knownRenderedVersion = knownRenderedVersion
		o.ctx = ctx
	}
}

func WithDevicesSummary(devicesSummary *domain.DevicesSummary) APIResourceOption {
	return func(o *apiResourceOptions) {
		o.devicesSummary = devicesSummary
	}
}

func (r *Resource) GetUID() uuid.UUID {
	return r.UID
}

func (r *Resource) SetUID(uid uuid.UUID) {
	r.UID = uid
}

func (r *Resource) GetName() string {
	return r.Name
}

func (r *Resource) GetOrgID() uuid.UUID {
	return r.OrgID
}

func (r *Resource) SetOrgID(orgId uuid.UUID) {
	r.OrgID = orgId
}

func (r *Resource) GetResourceVersion() *int64 {
	return r.ResourceVersion
}

func (r *Resource) SetResourceVersion(version *int64) {
	r.ResourceVersion = version
}

func (r *Resource) GetGeneration() *int64 {
	return r.Generation
}

func (r *Resource) SetGeneration(generation *int64) {
	r.Generation = generation
}

func (r *Resource) GetOwner() *string {
	return r.Owner
}

func (r *Resource) SetOwner(owner *string) {
	r.Owner = owner
}

func (r *Resource) GetOwnerUID() *uuid.UUID {
	return r.OwnerUID
}

func (r *Resource) SetOwnerUID(uid *uuid.UUID) {
	r.OwnerUID = uid
}

func (r *Resource) GetLabels() JSONMap[string, string] {
	return r.Labels
}

func (r *Resource) SetLabels(labels JSONMap[string, string]) {
	r.Labels = labels
}

func (r *Resource) GetAnnotations() JSONMap[string, string] {
	return r.Annotations
}

func (r *Resource) SetAnnotations(annotations JSONMap[string, string]) {
	r.Annotations = annotations
}

func (r *Resource) GetNonNilFieldsFromResource() []string {
	ret := []string{}
	if r.GetGeneration() != nil {
		ret = append(ret, "generation")
	}
	if r.GetLabels() != nil {
		ret = append(ret, "labels")
	}
	if r.GetOwner() != nil {
		ret = append(ret, "owner", "owner_uid")
	}
	if r.GetAnnotations() != nil {
		ret = append(ret, "annotations")
	}
	if r.GetResourceVersion() != nil {
		ret = append(ret, "resource_version")
	}
	return ret
}

func (r *Resource) GetTimestamp() time.Time {
	return r.CreatedAt
}

type ResourceInterface interface {
	GetKind() string
	GetUID() uuid.UUID
	SetUID(uuid.UUID)
	GetName() string
	GetOrgID() uuid.UUID
	SetOrgID(uuid.UUID)
	GetResourceVersion() *int64
	SetResourceVersion(*int64)
	GetGeneration() *int64
	SetGeneration(*int64)
	GetOwner() *string
	SetOwner(*string)
	GetOwnerUID() *uuid.UUID
	SetOwnerUID(*uuid.UUID)
	GetLabels() JSONMap[string, string]
	SetLabels(JSONMap[string, string])
	GetAnnotations() JSONMap[string, string]
	SetAnnotations(JSONMap[string, string])
	GetNonNilFieldsFromResource() []string
	HasNilSpec() bool
	HasSameSpecAs(any) bool
	GetStatusAsJson() ([]byte, error)
	GetTimestamp() time.Time
}

var _ ResourceInterface = (*Device)(nil)
var _ ResourceInterface = (*Fleet)(nil)
var _ ResourceInterface = (*Catalog)(nil)
var _ ResourceInterface = (*CertificateSigningRequest)(nil)
var _ ResourceInterface = (*EnrollmentRequest)(nil)
var _ ResourceInterface = (*Repository)(nil)
var _ ResourceInterface = (*ResourceSync)(nil)
var _ ResourceInterface = (*TemplateVersion)(nil)
var _ ResourceInterface = (*Event)(nil)
var _ ResourceInterface = (*AuthProvider)(nil)
