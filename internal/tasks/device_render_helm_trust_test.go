package tasks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestRegistryRenderHelmPathTrust(t *testing.T) {
	for _, tc := range []struct {
		name          string
		authenticated bool
		transportOnly bool
		unrelated     bool
		disabled      bool
		hostBlocked   bool
		empty         bool
	}{
		{name: "When only path-scoped trust matches it should retain Helm trust without authentication"},
		{name: "When path-scoped credentials accompany trust it should retain trust without widening credentials", authenticated: true},
		{name: "When only path-scoped transport matches it should retain Helm transport", transportOnly: true},
		{name: "When path-scoped trust is unrelated it should omit the endpoint", unrelated: true},
		{name: "When path-scoped delivery is disabled it should omit the endpoint", disabled: true},
		{name: "When registry-wide delivery is blocked it should omit path trust", hostBlocked: true},
		{name: "When no Repository matches it should omit the endpoint", empty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org := uuid.New()
			ca := registryTestCA(t)
			spec := domain.OciRepoSpec{
				Type: domain.OciRepoSpecTypeOci, Registry: "quay.io", Namespace: lo.ToPtr("team"),
				DevicePullAccess: lo.ToPtr(!tc.disabled), CaCrt: lo.ToPtr(base64.StdEncoding.EncodeToString([]byte(ca))),
			}
			if tc.authenticated {
				var auth domain.OciAuth
				require.NoError(t, auth.FromDockerAuth(domain.DockerAuth{AuthType: domain.Docker, Username: "account", Password: "test-password"}))
				spec.OciAuth = &auth
			}
			if tc.transportOnly {
				spec.CaCrt = nil
				spec.Scheme = lo.ToPtr(domain.OciRepoSchemeHttp)
				spec.SkipServerVerification = lo.ToPtr(true)
			}
			if tc.unrelated {
				spec.Namespace = lo.ToPtr("other")
			}
			repo := domain.Repository{Metadata: domain.ObjectMeta{Name: lo.ToPtr("path")}}
			require.NoError(t, repo.Spec.FromOciRepoSpec(spec))
			repositories := []domain.Repository{repo}
			if tc.hostBlocked {
				host := domain.Repository{Metadata: domain.ObjectMeta{Name: lo.ToPtr("host")}}
				require.NoError(t, host.Spec.FromOciRepoSpec(domain.OciRepoSpec{Type: domain.OciRepoSpecTypeOci, Registry: "quay.io", DevicePullAccess: lo.ToPtr(false)}))
				repositories = append(repositories, host)
			}
			if tc.empty {
				repositories = nil
			}
			repos := repositoryservice.NewMockService(gomock.NewController(t))
			repos.EXPECT().ListRepositories(gomock.Any(), org, domain.ListRepositoriesParams{}).Return(&domain.RepositoryList{Items: repositories}, domain.StatusOK())
			logic := NewDeviceRenderLogic(logrus.New(), nil, repos, nil, nil, newTestKVStore(), &config.Config{})
			rendered, err := logic.RenderSpec(context.Background(), org, registrySpec(t, `{"applications":[{"name":"chart","appType":"helm","image":"oci://quay.io/team/chart:1"}]}`))
			require.NoError(t, err)
			if tc.unrelated || tc.disabled || tc.hostBlocked || tc.empty {
				require.Empty(t, rendered.ConfigResources)
				require.Empty(t, rendered.ociRepositoryAssociations)
				return
			}
			require.NotEmpty(t, rendered.ConfigResources, "Helm trust and transport must survive unmatched credential selection")
			require.Equal(t, []model.OCIRepositoryAssociation{{RepositoryName: "path", ConfigurationContributor: true, ApplicationNames: []string{"chart"}}}, rendered.ociRepositoryAssociations)
			var resources []api.ConfigResource
			require.NoError(t, json.Unmarshal(rendered.ConfigResources, &resources))
			require.Len(t, resources, 1)
			resource, err := resources[0].AsRegistryConfigResource()
			require.NoError(t, err)
			require.Equal(t, "registry:quay.io", resource.Name)
			require.Len(t, resource.Access, 1)
			require.Empty(t, lo.FromPtr(resource.Access[0].Scope))
			require.Nil(t, resource.Access[0].Authentication)
			require.Equal(t, []api.RegistryConfigConsumer{{Type: api.RegistryConfigConsumerType("helm-chart"), User: lo.ToPtr(api.RootUsername)}}, resource.Access[0].Consumers)
			if tc.transportOnly {
				require.Nil(t, resource.CaCrt)
				require.Equal(t, api.RegistryConfigResourceScheme("http"), resource.Scheme)
				require.True(t, lo.FromPtr(resource.SkipServerVerification))
			} else {
				require.Equal(t, spec.CaCrt, resource.CaCrt)
				require.Equal(t, api.RegistrySchemeHTTPS, resource.Scheme)
				require.False(t, lo.FromPtr(resource.SkipServerVerification))
			}
		})
	}
}

func TestRegistryRenderHelmMixedPathTrust(t *testing.T) {
	for _, tc := range []struct {
		name          string
		chartPath     string
		transportOnly bool
		omitContainer bool
		wantHelm      bool
	}{
		{name: "When a sibling chart shares a configured container endpoint it should omit the Helm consumer", chartPath: "other/chart"},
		{name: "When a chart path shares only a string prefix it should omit the Helm consumer", chartPath: "teammate/chart"},
		{name: "When both chart and container match path trust it should retain both consumers without widening credentials", chartPath: "team/chart", wantHelm: true},
		{name: "When only a container matches path transport it should omit the Helm consumer", chartPath: "other/chart", transportOnly: true},
		{name: "When both chart and container match path transport it should retain both consumers", chartPath: "team/chart", transportOnly: true, wantHelm: true},
		{name: "When the last matching container is removed it should withdraw the endpoint", chartPath: "other/chart", omitContainer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org := uuid.New()
			var auth domain.OciAuth
			require.NoError(t, auth.FromDockerAuth(domain.DockerAuth{AuthType: domain.Docker, Username: "account", Password: "test-password"}))
			spec := domain.OciRepoSpec{
				Type: domain.OciRepoSpecTypeOci, Registry: "quay.io", Namespace: lo.ToPtr("team"),
				DevicePullAccess: lo.ToPtr(true), OciAuth: &auth,
				CaCrt: lo.ToPtr(base64.StdEncoding.EncodeToString([]byte(registryTestCA(t)))),
			}
			if tc.transportOnly {
				spec.CaCrt = nil
				spec.Scheme = lo.ToPtr(domain.OciRepoSchemeHttp)
				spec.SkipServerVerification = lo.ToPtr(true)
			}
			repo := domain.Repository{Metadata: domain.ObjectMeta{Name: lo.ToPtr("path")}}
			require.NoError(t, repo.Spec.FromOciRepoSpec(spec))
			repos := repositoryservice.NewMockService(gomock.NewController(t))
			repos.EXPECT().ListRepositories(gomock.Any(), org, domain.ListRepositoriesParams{}).
				Return(&domain.RepositoryList{Items: []domain.Repository{repo}}, domain.StatusOK()).Times(2)
			logic := NewDeviceRenderLogic(logrus.New(), nil, repos, nil, nil, newTestKVStore(), &config.Config{})
			applications := []string{fmt.Sprintf(`{"name":"chart","appType":"helm","image":"oci://quay.io/%s:1"}`, tc.chartPath)}
			if !tc.omitContainer {
				applications = append(applications, `{"name":"container","appType":"container","runAs":"root","image":"quay.io/team/app:1"}`)
			}
			var previous []byte
			for range 2 {
				slices.Reverse(applications)
				rendered, err := logic.RenderSpec(context.Background(), org, registrySpec(t, `{"applications":[`+strings.Join(applications, ",")+`]}`))
				require.NoError(t, err)
				if tc.omitContainer {
					require.Empty(t, rendered.ConfigResources)
					continue
				}
				var resources []api.ConfigResource
				require.NoError(t, json.Unmarshal(rendered.ConfigResources, &resources))
				require.Len(t, resources, 1)
				resource, err := resources[0].AsRegistryConfigResource()
				require.NoError(t, err)
				require.Equal(t, spec.CaCrt, resource.CaCrt)
				if tc.transportOnly {
					require.Equal(t, api.RegistryConfigResourceScheme("http"), resource.Scheme)
					require.True(t, lo.FromPtr(resource.SkipServerVerification))
				} else {
					require.Equal(t, api.RegistrySchemeHTTPS, resource.Scheme)
					require.False(t, lo.FromPtr(resource.SkipServerVerification))
				}
				want := []api.RegistryConfigAccess{{Scope: lo.ToPtr("team"), Authentication: &auth, Consumers: []api.RegistryConfigConsumer{{Type: api.RegistryConfigConsumerType("container"), User: lo.ToPtr(api.RootUsername)}}}}
				if tc.wantHelm {
					want = append([]api.RegistryConfigAccess{{Scope: lo.ToPtr(""), Consumers: []api.RegistryConfigConsumer{{Type: api.RegistryConfigConsumerType("helm-chart"), User: lo.ToPtr(api.RootUsername)}}}}, want...)
				}
				require.Equal(t, want, resource.Access)
				if previous != nil {
					require.Equal(t, previous, rendered.ConfigResources)
				}
				previous = rendered.ConfigResources
			}
		})
	}
}
