package model

import (
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestReferencesKeepTheirUID(t *testing.T) {
	uid := "11111111-1111-1111-1111-111111111111"
	tests := []struct {
		name      string
		roundTrip func(domain.ObjectMeta) (domain.ObjectMeta, error)
		owner     string
	}{
		{"When a device has an owner it should keep its name and UID", func(meta domain.ObjectMeta) (domain.ObjectMeta, error) {
			m, err := NewDeviceFromApiResource(&domain.Device{Metadata: meta})
			if err != nil {
				return domain.ObjectMeta{}, err
			}
			r, err := m.ToApiResource()
			return r.Metadata, err
		}, "Fleet/production"},
		{"When a fleet has an owner it should keep its name and UID", func(meta domain.ObjectMeta) (domain.ObjectMeta, error) {
			m, err := NewFleetFromApiResource(&domain.Fleet{Metadata: meta})
			if err != nil {
				return domain.ObjectMeta{}, err
			}
			r, err := m.ToApiResource()
			return r.Metadata, err
		}, "ResourceSync/config"},
		{"When a catalog has an owner it should keep its name and UID", func(meta domain.ObjectMeta) (domain.ObjectMeta, error) {
			m, err := NewCatalogFromApiResource(&domain.Catalog{Metadata: meta})
			if err != nil {
				return domain.ObjectMeta{}, err
			}
			r, err := m.ToApiResource()
			return r.Metadata, err
		}, "ResourceSync/config"},
		{"When a catalog item has an owner it should keep its name and UID", func(meta domain.ObjectMeta) (domain.ObjectMeta, error) {
			m, err := NewCatalogItemFromApiResource(uuid.New(), "default", &domain.CatalogItem{
				Metadata: domain.CatalogItemMeta{Name: meta.Name, Owner: meta.Owner, OwnerUid: meta.OwnerUid},
			})
			if err != nil {
				return domain.ObjectMeta{}, err
			}
			item := m.ToApiResource().Metadata
			return domain.ObjectMeta{Owner: item.Owner, OwnerUid: item.OwnerUid}, nil
		}, "ResourceSync/config"},
		{"When a certificate signing request has an owner it should keep its name and UID", func(meta domain.ObjectMeta) (domain.ObjectMeta, error) {
			m, err := NewCertificateSigningRequestFromApiResource(&domain.CertificateSigningRequest{Metadata: meta})
			if err != nil {
				return domain.ObjectMeta{}, err
			}
			r, err := m.ToApiResource()
			return r.Metadata, err
		}, "Device/edge"},
		{"When a template version belongs to a fleet it should keep the name and UID of the fleet", func(meta domain.ObjectMeta) (domain.ObjectMeta, error) {
			m, err := NewTemplateVersionFromApiResource(&domain.TemplateVersion{Metadata: meta})
			if err != nil {
				return domain.ObjectMeta{}, err
			}
			r, err := m.ToApiResource()
			return r.Metadata, err
		}, "Fleet/production"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta := domain.ObjectMeta{Name: lo.ToPtr("object"), Owner: &tt.owner, OwnerUid: &uid}
			got, err := tt.roundTrip(meta)
			require.NoError(t, err)
			require.Equal(t, tt.owner, lo.FromPtr(got.Owner))
			require.Equal(t, uid, lo.FromPtr(got.OwnerUid))

			meta.OwnerUid = nil
			got, err = tt.roundTrip(meta)
			require.NoError(t, err)
			require.Equal(t, tt.owner, lo.FromPtr(got.Owner), "an owner that no longer exists keeps its name")
			require.Nil(t, got.OwnerUid)

			meta.OwnerUid = lo.ToPtr("invalid")
			_, err = tt.roundTrip(meta)
			require.Error(t, err)
		})
	}
}

func TestCatalogItemReturnsUIDOfCatalog(t *testing.T) {
	uid := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	item := (&CatalogItem{CatalogName: "default", CatalogUID: &uid}).ToApiResource()
	require.Equal(t, uid.String(), lo.FromPtr(item.Metadata.CatalogUid))
}
