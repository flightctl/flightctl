package domain

import (
	"github.com/flightctl/flightctl/internal/util"
	"github.com/samber/lo"
)

// OwnerRef identifies the owner of a resource.
type OwnerRef struct {
	Kind string
	Name string
	UID  string // empty if the owner no longer exists
}

// SetOwner writes the name and the UID of the owner together. A nil owner clears both.
func SetOwner(meta *ObjectMeta, owner *OwnerRef) {
	meta.Owner, meta.OwnerUid = nil, nil
	if owner != nil {
		meta.Owner = util.SetResourceOwner(owner.Kind, owner.Name)
		meta.OwnerUid = lo.EmptyableToPtr(owner.UID)
	}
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
