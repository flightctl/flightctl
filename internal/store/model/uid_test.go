package model

import (
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestToApiResourceReturnsUID(t *testing.T) {
	uid := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	resource := Resource{UID: uid, Name: "object"}

	tests := []struct {
		name string
		meta func() (domain.ObjectMeta, error)
		want string
	}{
		{"When a device is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&Device{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When a fleet is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&Fleet{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When a template version is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&TemplateVersion{UID: uid, Name: "object"}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When a repository is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&Repository{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When a resource sync is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&ResourceSync{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When a catalog is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&Catalog{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When a catalog item is converted it should return its UID", func() (domain.ObjectMeta, error) {
			return domain.ObjectMeta{Uid: (&CatalogItem{UID: uid}).ToApiResource().Metadata.Uid}, nil
		}, uid.String()},
		{"When an enrollment approval policy is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&EnrollmentApprovalPolicy{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When an enrollment hook policy is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&EnrollmentHookPolicy{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When an auth provider is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&AuthProvider{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When an enrollment request is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&EnrollmentRequest{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When a certificate signing request is converted it should return its UID", func() (domain.ObjectMeta, error) {
			r, err := (&CertificateSigningRequest{Resource: resource}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When a label sync mapping is converted it should return its id", func() (domain.ObjectMeta, error) {
			r, err := (&LabelSyncMapping{ID: uid}).ToApiResource()
			return r.Metadata, err
		}, uid.String()},
		{"When an event is converted it should return its name", func() (domain.ObjectMeta, error) {
			r, err := (&Event{NamedResource: NamedResource{Name: "22222222-2222-2222-2222-222222222222"}}).ToApiResource()
			return r.Metadata, err
		}, "22222222-2222-2222-2222-222222222222"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta, err := tt.meta()
			require.NoError(t, err)
			require.Equal(t, tt.want, lo.FromPtr(meta.Uid))
		})
	}
}

func TestNewModelIgnoresUIDOfRequest(t *testing.T) {
	meta := domain.ObjectMeta{Name: lo.ToPtr("object"), Uid: lo.ToPtr("11111111-1111-1111-1111-111111111111")}

	tests := []struct {
		name  string
		build func() (ResourceInterface, error)
	}{
		{"When a device has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewDeviceFromApiResource(&domain.Device{Metadata: meta})
		}},
		{"When a fleet has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewFleetFromApiResource(&domain.Fleet{Metadata: meta})
		}},
		{"When a template version has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewTemplateVersionFromApiResource(&domain.TemplateVersion{Metadata: meta})
		}},
		{"When a repository has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewRepositoryFromApiResource(&domain.Repository{Metadata: meta})
		}},
		{"When a resource sync has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewResourceSyncFromApiResource(&domain.ResourceSync{Metadata: meta})
		}},
		{"When a catalog has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewCatalogFromApiResource(&domain.Catalog{Metadata: meta})
		}},
		{"When an auth provider has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewAuthProviderFromApiResource(&domain.AuthProvider{Metadata: meta})
		}},
		{"When an enrollment request has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewEnrollmentRequestFromApiResource(&domain.EnrollmentRequest{Metadata: meta})
		}},
		{"When a certificate signing request has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewCertificateSigningRequestFromApiResource(&domain.CertificateSigningRequest{Metadata: meta})
		}},
		{"When a label sync mapping has a UID it should be ignored", func() (ResourceInterface, error) {
			return NewLabelSyncMappingFromApiResource(&domain.LabelSyncMapping{Metadata: meta})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resource, err := tt.build()
			require.NoError(t, err)
			require.Equal(t, uuid.Nil, resource.GetUID())
		})
	}
}
