package tasks

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/organization"
	"github.com/flightctl/flightctl/internal/service/repository"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
)

func TestSeedInstallationRepositoriesAtStartup(t *testing.T) {
	const redHat = "registry.redhat.io"
	const mirror = "mirror.example.com:5000"
	ctx := t.Context()
	ctrl := gomock.NewController(t)
	k8s := k8sclient.NewMockK8SClient(ctrl)
	orgs := organization.NewMockService(ctrl)
	repos := repository.NewMockService(ctrl)
	log, hook := test.NewNullLogger()
	orgID := uuid.New()
	ref := config.RegistrySeedSecretRef{Namespace: "install", Name: "pull-secret", Key: "credentials"}
	cfg := &config.RegistryCredentialsConfig{Seed: config.RegistrySeedConfig{
		Enabled: true, Source: config.RegistrySeedSource{SecretRef: &ref}, Registries: []string{mirror, "missing.example.com"},
	}}
	orgList := &domain.OrganizationList{Items: []domain.Organization{
		{Metadata: domain.ObjectMeta{Name: lo.ToPtr(uuid.Nil.String())}},
		{Metadata: domain.ObjectMeta{Name: lo.ToPtr("invalid-id")}},
		{Metadata: domain.ObjectMeta{Name: lo.ToPtr(orgID.String())}},
	}}
	secret := &corev1.Secret{Data: map[string][]byte{ref.Key: []byte(`{"auths":{"registry.redhat.io":{"username":"rh","password":"redhat-secret"},"mirror.example.com:5000":{"username":"mirror","password":"mirror-secret"},"missing.example.com":{"auth":"!"}}}`)}}
	mirrorAuth := api.DockerAuth{AuthType: api.Docker, Username: "mirror", Password: "mirror-secret"}
	redHatAuth := api.DockerAuth{AuthType: api.Docker, Username: "rh", Password: "redhat-secret"}
	gomock.InOrder(
		k8s.EXPECT().GetSecret(gomock.Any(), ref.Namespace, ref.Name).Return(secret, nil),
		orgs.EXPECT().ListAllOrganizations(ctx, domain.ListOrganizationsParams{}).Return(orgList, domain.StatusOK()),
		repos.EXPECT().SeedInstallationRegistry(ctx, uuid.Nil, mirror, mirrorAuth).Return(errors.New("persist failed")),
		repos.EXPECT().SeedInstallationRegistry(ctx, orgID, mirror, mirrorAuth).Return(nil),
	)
	snapshot := ResolveInstallationRegistrySnapshot(ctx, cfg, k8s, log)
	require.Equal(t, map[string]api.DockerAuth{mirror: mirrorAuth}, snapshot)
	ReconcileInstallationRepositoriesAtStartup(ctx, snapshot, orgs, repos, log)
	require.Len(t, hook.AllEntries(), 3)
	require.Contains(t, hook.AllEntries()[2].Message, "invalid organization ID")
	for _, entry := range hook.AllEntries() {
		require.NotContains(t, entry.Message, "mirror-secret")
		require.NotContains(t, entry.Message, "redhat-secret")
	}

	cfg.Seed.Registries = nil
	gomock.InOrder(
		k8s.EXPECT().GetSecret(gomock.Any(), ref.Namespace, ref.Name).Return(secret, nil),
		orgs.EXPECT().ListAllOrganizations(ctx, domain.ListOrganizationsParams{}).Return(orgList, domain.StatusOK()),
		repos.EXPECT().SeedInstallationRegistry(ctx, uuid.Nil, redHat, redHatAuth).Return(nil),
		repos.EXPECT().SeedInstallationRegistry(ctx, orgID, redHat, redHatAuth).Return(nil),
	)
	snapshot = ResolveInstallationRegistrySnapshot(ctx, cfg, k8s, log)
	require.Equal(t, map[string]api.DockerAuth{redHat: redHatAuth}, snapshot)
	ReconcileInstallationRepositoriesAtStartup(ctx, snapshot, orgs, repos, log)
}

func TestSeedInstallationRepositoriesAtStartupNoSweep(t *testing.T) {
	ref := &config.RegistrySeedSecretRef{Namespace: "install", Name: "pull-secret", Key: ".dockerconfigjson"}
	for _, tc := range []struct {
		name    string
		cfg     *config.RegistryCredentialsConfig
		client  bool
		k8sErr  error
		secret  []byte
		warning string
	}{
		{name: "When configuration is absent it should skip both acquisition and writes"},
		{name: "When disabled it should skip both acquisition and writes", client: true, cfg: &config.RegistryCredentialsConfig{
			Seed: config.RegistrySeedConfig{Source: config.RegistrySeedSource{SecretRef: ref}},
		}},
		{name: "When the Kubernetes client is absent it should skip the sweep", warning: "cannot initialize the Kubernetes client"},
		{name: "When the Secret cannot be read it should skip the sweep", client: true, k8sErr: errors.New("sensitive source error"), warning: "cannot read the configured Secret"},
		{name: "When no usable credentials are available it should skip the sweep", client: true, secret: []byte(`{"auths":{}}`), warning: "no usable credential"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			orgs := organization.NewMockService(ctrl)
			repos := repository.NewMockService(ctrl)
			log, hook := test.NewNullLogger()
			cfg := tc.cfg
			if tc.warning != "" && cfg == nil {
				cfg = &config.RegistryCredentialsConfig{Seed: config.RegistrySeedConfig{Enabled: true, Source: config.RegistrySeedSource{SecretRef: ref}}}
			}
			var client k8sclient.K8SClient
			if tc.client {
				k8s := k8sclient.NewMockK8SClient(ctrl)
				if tc.warning != "" {
					secret := &corev1.Secret{Data: map[string][]byte{ref.Key: tc.secret}}
					k8s.EXPECT().GetSecret(gomock.Any(), ref.Namespace, ref.Name).Return(secret, tc.k8sErr)
				}
				client = k8s
			}
			snapshot := ResolveInstallationRegistrySnapshot(t.Context(), cfg, client, log)
			require.Empty(t, snapshot)
			ReconcileInstallationRepositoriesAtStartup(t.Context(), snapshot, orgs, repos, log)
			if tc.warning == "" {
				require.Empty(t, hook.AllEntries())
			} else {
				require.Len(t, hook.AllEntries(), 1)
				require.Contains(t, hook.LastEntry().Message, tc.warning)
				require.NotContains(t, hook.LastEntry().Message, "sensitive source error")
			}
		})
	}
}

func TestSeedInstallationRepositoriesAtStartupRetainsSnapshotOnListFailure(t *testing.T) {
	ctrl := gomock.NewController(t)
	orgs := organization.NewMockService(ctrl)
	repos := repository.NewMockService(ctrl)
	log, hook := test.NewNullLogger()
	file := filepath.Join(t.TempDir(), "auth.json")
	cfg := &config.RegistryCredentialsConfig{Seed: config.RegistrySeedConfig{Enabled: true, Source: config.RegistrySeedSource{AuthFile: &file}}}
	for _, password := range []string{"first", "rotated"} {
		require.NoError(t, os.WriteFile(file, []byte(`{"auths":{"registry.redhat.io":{"username":"user","password":"`+password+`"}}}`), 0600))
		orgs.EXPECT().ListAllOrganizations(t.Context(), domain.ListOrganizationsParams{}).Return(nil, domain.StatusInternalServerError("sensitive storage error"))
		snapshot := ResolveInstallationRegistrySnapshot(t.Context(), cfg, nil, log)
		ReconcileInstallationRepositoriesAtStartup(t.Context(), snapshot, orgs, repos, log)
		require.Equal(t, map[string]api.DockerAuth{"registry.redhat.io": {AuthType: api.Docker, Username: "user", Password: password}}, snapshot)
		require.NotContains(t, hook.LastEntry().Message, "sensitive storage error")
	}
}
