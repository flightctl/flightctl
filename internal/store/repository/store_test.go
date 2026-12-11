package repository

import (
	"encoding/json"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

// TestNewRepositoryStore_ReturnsNonNilStore proves the constructor builds a
// working Store without dialing the database. This also exercises the
// cross-package store.NewGenericStore[...] wiring, proving it compiles and
// runs at construction time with a nil DB handle.
func TestNewRepositoryStore_ReturnsNonNilStore(t *testing.T) {
	req := require.New(t)

	s := NewRepositoryStore(nil, logrus.New())

	req.NotNil(s)
}

func TestOCISelectionChanged(t *testing.T) {
	base := domain.OciRepoSpec{Type: domain.OciRepoSpecTypeOci, Registry: "quay.io", Namespace: lo.ToPtr("team")}
	makeRepo := func(t *testing.T, spec domain.OciRepoSpec) *domain.Repository {
		t.Helper()
		repo := &domain.Repository{}
		require.NoError(t, repo.Spec.FromOciRepoSpec(spec))
		return repo
	}
	auth := func(t *testing.T, user, password string) *domain.OciAuth {
		t.Helper()
		var auth domain.OciAuth
		require.NoError(t, auth.FromDockerAuth(domain.DockerAuth{AuthType: domain.Docker, Username: user, Password: password}))
		return &auth
	}
	for _, tc := range []struct {
		name    string
		mutate  func(*domain.OciRepoSpec)
		changed bool
	}{
		{name: "When the endpoint changes it should invalidate selection", mutate: func(s *domain.OciRepoSpec) { s.Registry = "new.example" }, changed: true},
		{name: "When the port changes it should invalidate selection", mutate: func(s *domain.OciRepoSpec) { s.Registry += ":5000" }, changed: true},
		{name: "When the path changes it should invalidate selection", mutate: func(s *domain.OciRepoSpec) { s.Namespace = lo.ToPtr("other/team") }, changed: true},
		{name: "When access mode changes it should invalidate selection", mutate: func(s *domain.OciRepoSpec) { s.AccessMode = lo.ToPtr(domain.OciRepoAccessModeReadWrite) }, changed: true},
		{name: "When delivery is enabled it should invalidate selection", mutate: func(s *domain.OciRepoSpec) { s.DevicePullAccess = lo.ToPtr(true) }, changed: true},
		{name: "When CA changes it should invalidate selection", mutate: func(s *domain.OciRepoSpec) { s.CaCrt = lo.ToPtr("new-ca") }, changed: true},
		{name: "When scheme changes it should invalidate selection", mutate: func(s *domain.OciRepoSpec) { s.Scheme = lo.ToPtr(domain.OciRepoSchemeHttp) }, changed: true},
		{name: "When verification changes it should invalidate selection", mutate: func(s *domain.OciRepoSpec) { s.SkipServerVerification = lo.ToPtr(true) }, changed: true},
		{name: "When equivalent defaults are explicit it should preserve selection", mutate: func(s *domain.OciRepoSpec) {
			s.Registry = "QUAY.IO"
			s.Repository, s.Namespace = s.Namespace, nil
			s.AccessMode = lo.ToPtr(domain.OciRepoAccessModeRead)
			s.DevicePullAccess = lo.ToPtr(false)
			s.Scheme = lo.ToPtr(domain.OciRepoSchemeHttps)
			s.SkipServerVerification = lo.ToPtr(false)
		}},
		{name: "When generation placement changes it should preserve selection", mutate: func(s *domain.OciRepoSpec) { s.DeltaStorageTarget = lo.ToPtr(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			altered := base
			tc.mutate(&altered)
			changed, err := ociSelectionChanged(t.Context(), makeRepo(t, base), makeRepo(t, altered))
			require.NoError(t, err)
			require.Equal(t, tc.changed, changed)
		})
	}
	withAuth := base
	withAuth.OciAuth = auth(t, "reader", "old-password")
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"Repository type", `{"type":42}`},
		{"OCI spec", `{"type":"oci","registry":42}`},
		{"OCI authentication", `{"type":"oci","registry":"quay.io","namespace":"team","ociAuth":{"authType":"docker","password":42}}`},
		{"OCI password", `{"type":"oci","registry":"quay.io","namespace":"team","ociAuth":{"authType":"docker","username":"reader","password":"enc:v1:missing-key:AA=="}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			malformed := &domain.Repository{}
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &malformed.Spec))
			valid := makeRepo(t, withAuth)
			changed, err := ociSelectionChanged(t.Context(), malformed, valid)
			require.NoError(t, err)
			require.True(t, changed, "unreadable stored input should invalidate selection")
			changed, err = ociSelectionChanged(t.Context(), valid, malformed)
			require.Error(t, err, "unreadable replacement input should be rejected")
			require.False(t, changed)
		})
	}
	gitRepo := &domain.Repository{}
	require.NoError(t, gitRepo.Spec.FromGitRepoSpec(domain.GitRepoSpec{Type: domain.GitRepoSpecType(domain.RepoSpecTypeGit), Url: "https://git.example/repo"}))
	for _, tc := range []struct {
		name          string
		before, after *domain.Repository
		changed       bool
	}{
		{"When OCI is created it should invalidate selection", nil, makeRepo(t, base), true},
		{"When OCI is deleted it should invalidate selection", makeRepo(t, base), nil, true},
		{"When Git becomes OCI it should invalidate selection", gitRepo, makeRepo(t, base), true},
		{"When Git is created it should preserve selection", nil, gitRepo, false},
		{"When auth is removed it should invalidate selection", makeRepo(t, withAuth), makeRepo(t, base), true},
		{"When auth is added it should invalidate selection", makeRepo(t, base), makeRepo(t, withAuth), true},
		{"When auth is unchanged it should preserve selection", makeRepo(t, withAuth), makeRepo(t, withAuth), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed, err := ociSelectionChanged(t.Context(), tc.before, tc.after)
			require.NoError(t, err)
			require.Equal(t, tc.changed, changed)
		})
	}
	for _, tc := range []struct{ name, user, password string }{
		{"When auth username changes it should invalidate selection", "different", "old-password"},
		{"When auth password changes it should invalidate selection", "reader", "new-password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			altered := base
			altered.OciAuth = auth(t, tc.user, tc.password)
			changed, err := ociSelectionChanged(t.Context(), makeRepo(t, withAuth), makeRepo(t, altered))
			require.NoError(t, err)
			require.True(t, changed)
		})
	}
}
