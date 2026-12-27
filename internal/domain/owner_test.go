package domain

import (
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestSetOwner(t *testing.T) {
	tests := []struct {
		name  string
		owner *OwnerRef
		want  ObjectMeta
	}{
		{
			name:  "When the owner has a UID it should write the name and the UID",
			owner: &OwnerRef{Kind: FleetKind, Name: "production", UID: "new-uid"},
			want:  ObjectMeta{Owner: lo.ToPtr("Fleet/production"), OwnerUid: lo.ToPtr("new-uid")},
		},
		{
			name:  "When the owner has no UID it should remove the UID of the previous owner",
			owner: &OwnerRef{Kind: FleetKind, Name: "production"},
			want:  ObjectMeta{Owner: lo.ToPtr("Fleet/production")},
		},
		{
			name: "When there is no owner it should clear both",
			want: ObjectMeta{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta := ObjectMeta{Owner: lo.ToPtr("Fleet/old"), OwnerUid: lo.ToPtr("old-uid")}
			SetOwner(&meta, tt.owner)
			require.Equal(t, tt.want, meta)
		})
	}
}

func TestOwnerOf(t *testing.T) {
	tests := []struct {
		name    string
		meta    ObjectMeta
		want    *OwnerRef
		wantErr bool
	}{
		{
			name: "When the resource has no owner it should return nil",
		},
		{
			name: "When the owner has a UID it should return it",
			meta: ObjectMeta{Owner: lo.ToPtr("Fleet/production"), OwnerUid: lo.ToPtr("uid")},
			want: &OwnerRef{Kind: FleetKind, Name: "production", UID: "uid"},
		},
		{
			name: "When the owner no longer exists it should return only its name",
			meta: ObjectMeta{Owner: lo.ToPtr("Fleet/production")},
			want: &OwnerRef{Kind: FleetKind, Name: "production"},
		},
		{
			name:    "When the owner is not in the kind/name format it should fail",
			meta:    ObjectMeta{Owner: lo.ToPtr("production")},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OwnerOf(&tt.meta)
			require.Equal(t, tt.wantErr, err != nil)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestSetCatalogItemOwner(t *testing.T) {
	meta := CatalogItemMeta{}
	SetCatalogItemOwner(&meta, &OwnerRef{Kind: ResourceSyncKind, Name: "config", UID: "uid"})
	require.Equal(t, CatalogItemMeta{Owner: lo.ToPtr("ResourceSync/config"), OwnerUid: lo.ToPtr("uid")}, meta)
}

func TestOwnerRefOwns(t *testing.T) {
	owner := OwnerRef{Kind: ResourceSyncKind, Name: "config", UID: "uid"}
	tests := []struct {
		name     string
		owner    *string
		ownerUID *string
		want     bool
	}{
		{"When the UID is the same it should own the resource", lo.ToPtr("ResourceSync/config"), lo.ToPtr("uid"), true},
		{"When only the name is the same it should not own the resource", lo.ToPtr("ResourceSync/config"), lo.ToPtr("other"), false},
		{"When the resource names an owner without a UID it should compare the name", lo.ToPtr("ResourceSync/config"), nil, true},
		{"When another name has no UID it should not own the resource", lo.ToPtr("ResourceSync/other"), nil, false},
		{"When the resource has no owner it should not own the resource", nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, owner.Owns(tt.owner, tt.ownerUID))
		})
	}
}
