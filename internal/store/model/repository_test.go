package model

import (
	"encoding/json"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestRepositoryHasSameSpecAs(t *testing.T) {
	makeRepository := func(specJSON string) *Repository {
		t.Helper()
		var spec domain.RepositorySpec
		require.NoError(t, json.Unmarshal([]byte(specJSON), &spec))
		return &Repository{Spec: MakeJSONField(spec)}
	}
	original := makeRepository(`{"type":"oci","registry":"quay.io","ociAuth":{"authType":"docker","username":"device","password":"old"}}`)
	for _, tc := range []struct {
		name, updated string
		same          bool
	}{
		{"When JSON object keys are reordered it should keep the same spec", `{"registry": "quay.io", "ociAuth": {"password": "old", "username": "device", "authType": "docker"}, "type": "oci"}`, true},
		{"When credentials change it should report a different spec", `{"type":"oci","registry":"quay.io","ociAuth":{"authType":"docker","username":"device","password":"new"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.same, original.HasSameSpecAs(makeRepository(tc.updated)))
		})
	}
}

func TestRepositoryToApiResource(t *testing.T) {
	t.Run("When the stored repository has a generation it should report it", func(t *testing.T) {
		repository := &Repository{Resource: Resource{Name: "repo", Generation: lo.ToPtr(int64(3)), ResourceVersion: lo.ToPtr(int64(7))}}

		resource, err := repository.ToApiResource()

		require.NoError(t, err)
		require.Equal(t, int64(3), lo.FromPtr(resource.Metadata.Generation))
		require.Equal(t, "7", lo.FromPtr(resource.Metadata.ResourceVersion))
	})

	t.Run("When the stored repository has no generation it should report none", func(t *testing.T) {
		resource, err := (&Repository{Resource: Resource{Name: "repo"}}).ToApiResource()

		require.NoError(t, err)
		require.Nil(t, resource.Metadata.Generation)
	})
}
