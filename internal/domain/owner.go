package domain

import (
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

// UIDOf returns the UID of a stored resource. The zero UID, which no resource
// has, stands for a missing one.
func UIDOf(meta *ObjectMeta) uuid.UUID {
	uid, err := uuid.Parse(lo.FromPtr(meta.Uid))
	if err != nil {
		return uuid.Nil
	}
	return uid
}

// OwnerRef identifies the owner of a resource.
type OwnerRef struct {
	Kind string
	Name string
	UID  string // empty if the owner no longer exists
}

// SetOwner writes the name and the UID of the owner together. A nil owner clears both.
func SetOwner(meta *ObjectMeta, owner *OwnerRef) {
	meta.Owner, meta.OwnerUid = owner.fields()
}

// SetCatalogItemOwner is SetOwner for the metadata of a catalog item.
func SetCatalogItemOwner(meta *CatalogItemMeta, owner *OwnerRef) {
	meta.Owner, meta.OwnerUid = owner.fields()
}

func (o *OwnerRef) fields() (owner, ownerUID *string) {
	if o == nil {
		return nil, nil
	}
	return util.SetResourceOwner(o.Kind, o.Name), lo.EmptyableToPtr(o.UID)
}

// Owns reports whether o is the owner in the metadata of a resource. It compares
// the names only if the resource has no owner UID.
func (o OwnerRef) Owns(owner, ownerUID *string) bool {
	if ownerUID != nil {
		return *ownerUID == o.UID
	}
	return owner != nil && *owner == util.ResourceOwner(o.Kind, o.Name)
}

// OwnerOf returns the owner of a resource, or nil if it has none.
func OwnerOf(meta *ObjectMeta) (*OwnerRef, error) {
	if meta.Owner == nil {
		return nil, nil
	}
	kind, name, err := util.GetResourceOwner(meta.Owner)
	if err != nil {
		return nil, err
	}
	return &OwnerRef{Kind: kind, Name: name, UID: lo.FromPtr(meta.OwnerUid)}, nil
}
