package tasks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/registryconfig"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type registryFixtureComposer func([]registryconfig.PullNeed) (*registryconfig.Composition, error)

func (f registryFixtureComposer) Compose(needs []registryconfig.PullNeed) (*registryconfig.Composition, error) {
	return f(needs)
}

func registryRenderLogic(t *testing.T, org uuid.UUID, compose registryFixtureComposer) *DeviceRenderLogic {
	t.Helper()
	repo := repositoryservice.NewMockService(gomock.NewController(t))
	repo.EXPECT().ListRepositories(gomock.Any(), org, gomock.Any()).Return(&domain.RepositoryList{}, domain.StatusOK()).AnyTimes()
	return NewDeviceRenderLogic(logrus.New(), nil, repo, nil, nil, newTestKVStore(), &config.Config{}).WithRegistryConfigSnapshotFactory(func(id uuid.UUID, candidates []registryconfig.Candidate) (registryconfig.Composer, error) {
		require.Equal(t, org, id)
		return compose, nil
	})
}

func emptyRegistryRepositories(ctrl *gomock.Controller) repositoryservice.Service {
	repo := repositoryservice.NewMockService(ctrl)
	repo.EXPECT().ListRepositories(gomock.Any(), gomock.Any(), gomock.Any()).Return(&domain.RepositoryList{}, domain.StatusOK()).AnyTimes()
	return repo
}

func registrySpec(t *testing.T, raw string) *domain.DeviceSpec {
	t.Helper()
	var spec domain.DeviceSpec
	require.NoError(t, json.Unmarshal([]byte(raw), &spec))
	return &spec
}

func TestRegistryRenderNeeds(t *testing.T) {
	cases := []struct {
		name, raw string
		refs      []string
		consumer  registryconfig.Consumer
		user      string
	}{
		{"When a named container has volumes and deltas it should retain its identity", `{"applications":[{"name":"app","appType":"container","runAs":"alice","image":"quay.io/team/app:v1","deltaImage":"delta.example.com/team/app:v1","volumes":[{"name":"data","image":{"reference":"vol.example.com/data:v1"}}]}]}`, []string{"quay.io/team/app:v1", "delta.example.com/team/app:v1", "vol.example.com/data:v1"}, registryconfig.ConsumerContainer, "alice"},
		{"When Compose is inline it should use process identity", `{"applications":[{"name":"app","appType":"compose","inline":[{"path":"docker-compose.yaml","content":"services:\n  app:\n    image: quay.io/team/app:v1\n"}]}]}`, []string{"quay.io/team/app:v1"}, registryconfig.ConsumerContainer, ""},
		{"When Quadlet is inline it should use effective runAs", `{"applications":[{"name":"app","appType":"quadlet","runAs":"bob","inline":[{"path":"app.container","content":"[Container]\nImage=quay.io/team/app:v1\n"}]}]}`, []string{"quay.io/team/app:v1"}, registryconfig.ConsumerContainer, "bob"},
		{"When Helm has a chart it should use the chart system context", `{"applications":[{"name":"app","appType":"helm","image":"oci://charts.example.com/team/chart:1"}]}`, []string{"oci://charts.example.com/team/chart:1"}, registryconfig.ConsumerHelmChart, "root"},
		{"When a container has an image-mount volume it should include the resolved image", `{"applications":[{"name":"app","appType":"container","image":"quay.io/team/app:v1","volumes":[{"name":"data","image":{"reference":"vol.example.com/data:v1"},"mount":{"path":"/data"}}]}]}`, []string{"quay.io/team/app:v1", "vol.example.com/data:v1"}, registryconfig.ConsumerContainer, ""},
		{"When a Quadlet drop-in changes the image it should collect only the effective image", `{"applications":[{"name":"app","appType":"quadlet","inline":[{"path":"app.container","content":"[Container]\nImage=old.example.com/app:v1\n"},{"path":"app.container.d/override.conf","content":"[Container]\nImage=quay.io/team/app:v2\n"}]}]}`, []string{"quay.io/team/app:v2"}, registryconfig.ConsumerContainer, ""},
		{"When Quadlet references Pod YAML it should collect workload and init images", `{"applications":[{"name":"app","appType":"quadlet","inline":[{"path":"app.kube","content":"[Kube]\nYaml=pod.yaml\n"},{"path":"pod.yaml","content":"apiVersion: v1\nkind: Pod\nspec:\n  initContainers:\n    - name: init\n      image: init.example.com/init:v1\n  containers:\n    - name: app\n      image: quay.io/team/app:v1\n"}]}]}`, []string{"init.example.com/init:v1", "quay.io/team/app:v1"}, registryconfig.ConsumerContainer, ""},
		{"When optional Compose parsing fails it should retain volume and hint needs", `{"applications":[{"name":"app","appType":"compose","inline":[{"path":"docker-compose.yaml","content":"invalid"}],"volumes":[{"name":"data","image":{"reference":"vol.example.com/data:v1"}}],"deltaImages":[{"targetImage":"quay.io/team/app:v1","targetDigest":"sha256:abc","deltaImage":"delta.example.com/app:v1"}]}]}`, []string{"quay.io/team/app:v1", "delta.example.com/app:v1", "vol.example.com/data:v1"}, registryconfig.ConsumerContainer, ""},
		{"When optional Quadlet parsing fails it should retain volume and hint needs", `{"applications":[{"name":"app","appType":"quadlet","inline":[{"path":"app.kube","content":"[Kube]\nYaml=missing.yaml\n"}],"volumes":[{"name":"data","image":{"reference":"vol.example.com/data:v1"}}],"deltaImages":[{"targetImage":"quay.io/team/app:v1","targetDigest":"sha256:abc","deltaImage":"delta.example.com/app:v1"}]}]}`, []string{"quay.io/team/app:v1", "delta.example.com/app:v1", "vol.example.com/data:v1"}, registryconfig.ConsumerContainer, ""},
		{"When an OS image is desired it should use the OS system context", `{"os":{"image":"os.example.com/team/os:v1"}}`, []string{"os.example.com/team/os:v1"}, registryconfig.ConsumerOS, "root"},
		{"When a package has nested delta hints it should include actual delta and target locations", `{"applications":[{"name":"app","appType":"compose","image":"quay.io/packages/app:v1","deltaImages":[{"targetImage":"images.example.com/app:v1","targetDigest":"sha256:abc","deltaImage":"delta.example.com/app:v1"}]}]}`, []string{"quay.io/packages/app:v1", "images.example.com/app:v1", "delta.example.com/app:v1"}, registryconfig.ConsumerContainer, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			org := uuid.New()
			called := false
			logic := registryRenderLogic(t, org, func(needs []registryconfig.PullNeed) (*registryconfig.Composition, error) {
				called = true
				refs := []string{}
				for _, n := range needs {
					refs = append(refs, n.Reference)
					require.Equal(t, tc.consumer, n.Consumer)
					require.Equal(t, tc.user, n.User)
					require.NotEmpty(t, n.Destination)
				}
				require.ElementsMatch(t, tc.refs, refs)
				return &registryconfig.Composition{}, nil
			})
			rendered, err := logic.RenderSpec(context.Background(), org, registrySpec(t, tc.raw))
			require.NoError(t, err)
			require.True(t, called)
			require.Empty(t, rendered.ConfigResources)
		})
	}
}

func TestRegistryRenderMalformedProviders(t *testing.T) {
	for _, tc := range []struct {
		name, application string
	}{
		{"When a container image cannot be decoded it should fail rendering", `{"name":"app","appType":"container","image":{}}`},
		{"When a Compose image cannot be decoded it should fail rendering", `{"name":"app","appType":"compose","image":{}}`},
		{"When a Quadlet image cannot be decoded it should fail rendering", `{"name":"app","appType":"quadlet","image":{}}`},
		{"When a Helm image cannot be decoded it should fail rendering", `{"name":"app","appType":"helm","image":{}}`},
		{"When a Compose inline provider cannot be decoded it should fail rendering", `{"name":"app","appType":"compose","inline":42}`},
		{"When a Quadlet inline provider cannot be decoded it should fail rendering", `{"name":"app","appType":"quadlet","inline":42}`},
		{"When a volume type cannot be decoded it should fail rendering", `{"name":"app","appType":"container","image":"quay.io/team/app:v1","volumes":[{"name":"data"}]}`},
		{"When an image volume cannot be decoded it should fail rendering", `{"name":"app","appType":"container","image":"quay.io/team/app:v1","volumes":[{"name":"data","image":42}]}`},
		{"When an image mount cannot be decoded it should fail rendering", `{"name":"app","appType":"container","image":"quay.io/team/app:v1","volumes":[{"name":"data","image":42,"mount":{"path":"/data"}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repos := repositoryservice.NewMockService(gomock.NewController(t))
			logic := NewDeviceRenderLogic(logrus.New(), nil, repos, nil, nil, newTestKVStore(), &config.Config{})
			rendered, err := logic.RenderSpec(context.Background(), uuid.New(), registrySpec(t, `{"applications":[`+tc.application+`]}`))
			require.Error(t, err)
			require.Empty(t, rendered.ConfigResources)
		})
	}
}

func TestRegistryRenderIncompleteDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, appType, content string
	}{
		{"When optional Compose discovery fails it should report incomplete discovery without logging content", "compose", `{"path":"docker-compose.yaml","content":"private-content: ["}`},
		{"When optional Quadlet discovery fails it should report incomplete discovery without logging content", "quadlet", `{"path":"app.kube","content":"[Kube]\nYaml=private-content.yaml\n"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, hook := logrustest.NewNullLogger()
			logic := NewDeviceRenderLogic(logger, nil, nil, nil, nil, newTestKVStore(), &config.Config{})
			_, err := logic.RenderSpec(context.Background(), uuid.New(), registrySpec(t, `{"applications":[{"name":"app","appType":"`+tc.appType+`","inline":[`+tc.content+`]}]}`))
			require.NoError(t, err)
			entry := hook.LastEntry()
			require.NotNil(t, entry)
			require.Equal(t, logrus.WarnLevel, entry.Level)
			require.Contains(t, entry.Message, "discovery is incomplete")
			require.NotContains(t, entry.Message, "private-content")
			require.NotContains(t, entry.Data, "error")
		})
	}
}

func registryComposition(needs []registryconfig.PullNeed) *registryconfig.Composition {
	result := &registryconfig.Composition{Endpoints: []registryconfig.EndpointConfig{{Registry: "quay.io", Scheme: api.Https}}}
	for _, need := range needs {
		result.Selections = append(result.Selections, registryconfig.Selection{Need: need, Registry: "quay.io", Scope: "team", Outcome: registryconfig.OutcomeAllowed})
	}
	return result
}

func TestRegistryRenderDeterminism(t *testing.T) {
	org := uuid.New()
	spec := registrySpec(t, `{"applications":[{"name":"a","appType":"container","image":"quay.io/team/a:v1","runAs":"alice"},{"name":"b","appType":"container","image":"quay.io/team/b:v1","runAs":"bob"}]}`)
	reverse := false
	logic := registryRenderLogic(t, org, func(needs []registryconfig.PullNeed) (*registryconfig.Composition, error) {
		r := registryComposition(needs)
		if reverse {
			slices.Reverse(r.Selections)
		}
		return r, nil
	})
	first, err := logic.RenderSpec(context.Background(), org, spec)
	require.NoError(t, err)
	reverse = true
	slices.Reverse(*spec.Applications)
	second, err := logic.RenderSpec(context.Background(), org, spec)
	require.NoError(t, err)
	require.Equal(t, string(first.ConfigResources), string(second.ConfigResources))
	var records []api.ConfigResource
	require.NoError(t, json.Unmarshal(first.ConfigResources, &records))
	require.Len(t, records, 1)
	r, err := records[0].AsRegistryConfigResource()
	require.NoError(t, err)
	require.Equal(t, "registry:quay.io", r.Name)
	require.Equal(t, api.RegistrySchemeHTTPS, r.Scheme)
	require.NotNil(t, r.SkipServerVerification)
	require.False(t, *r.SkipServerVerification)
	require.Len(t, r.Access, 1)
	require.Len(t, r.Access[0].Consumers, 2)
}

func TestRegistryRenderAssociations(t *testing.T) {
	org := uuid.New()
	var auth domain.OciAuth
	require.NoError(t, auth.FromDockerAuth(domain.DockerAuth{AuthType: domain.Docker, Username: "account", Password: "test-password"}))
	repository := func(name, registry, namespace string, enabled bool, auth *domain.OciAuth) domain.Repository {
		r := domain.Repository{Metadata: domain.ObjectMeta{Name: &name}}
		require.NoError(t, r.Spec.FromOciRepoSpec(domain.OciRepoSpec{
			Type: domain.OciRepoSpecTypeOci, Registry: registry, Namespace: lo.EmptyableToPtr(namespace),
			DevicePullAccess: &enabled, OciAuth: auth,
		}))
		return r
	}
	repositories := []domain.Repository{
		repository("supplier", "quay.io", "team", true, &auth),
		repository("trust", "quay.io", "", true, nil),
		repository("blocked", "quay.io", "blocked", false, nil),
		repository("volume", "vol.example.com", "", true, nil),
		repository("delta", "delta.example.com", "", true, nil),
		repository("os", "os.example.com", "", true, &auth),
		repository("helm", "charts.example.com", "", true, &auth),
	}
	spec := registrySpec(t, `{"os":{"image":"os.example.com/os:v1"},"applications":[{"name":"worker","appType":"container","image":"quay.io/team/app:v1"},{"name":"blocked","appType":"container","image":"quay.io/blocked/app:v1"},{"name":"api","appType":"container","image":"quay.io/team/app:v1","deltaImage":"delta.example.com/delta:v1","volumes":[{"name":"data","image":{"reference":"vol.example.com/data:v1"}}]},{"appType":"container","image":"quay.io/team/app:v1"},{"appType":"helm","image":"oci://charts.example.com/team/chart:1.2.3"}]}`)
	repos := repositoryservice.NewMockService(gomock.NewController(t))
	repos.EXPECT().ListRepositories(gomock.Any(), org, domain.ListRepositoriesParams{}).DoAndReturn(func(context.Context, uuid.UUID, domain.ListRepositoriesParams) (*domain.RepositoryList, domain.Status) {
		return &domain.RepositoryList{Items: repositories}, domain.StatusOK()
	}).Times(2)
	logic := NewDeviceRenderLogic(logrus.New(), nil, repos, nil, nil, newTestKVStore(), &config.Config{})
	first, err := logic.RenderSpec(t.Context(), org, spec)
	require.NoError(t, err)
	require.Equal(t, []model.OCIRepositoryAssociation{
		{RepositoryName: "delta", ConfigurationContributor: true, ApplicationNames: []string{"api"}},
		{RepositoryName: "helm", SelectedSupplier: true, ConfigurationContributor: true, ApplicationNames: []string{"chart-1-2-3"}},
		{RepositoryName: "os", SelectedSupplier: true, ConfigurationContributor: true},
		{RepositoryName: "supplier", SelectedSupplier: true, ConfigurationContributor: true, ApplicationNames: []string{"api", "quay.io/team/app:v1", "worker"}},
		{RepositoryName: "trust", ConfigurationContributor: true, ApplicationNames: []string{"api", "quay.io/team/app:v1", "worker"}},
		{RepositoryName: "volume", ConfigurationContributor: true, ApplicationNames: []string{"api"}},
	}, first.ociRepositoryAssociations)
	slices.Reverse(*spec.Applications)
	slices.Reverse(repositories)
	second, err := logic.RenderSpec(t.Context(), org, spec)
	require.NoError(t, err)
	require.Equal(t, first.ociRepositoryAssociations, second.ociRepositoryAssociations)
	require.Equal(t, first.ConfigResources, second.ConfigResources)
}

func TestRegistryRenderAuthoredPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		suppressed bool
	}{
		{"When root auth is authored it should suppress root credential selection", "/root/.config/containers/auth.json", true},
		{"When another home is authored it should retain selection", "/home/alice/.config/containers/auth.json", false},
		{"When the device-only root fallback is authored it should retain selection", "/root/.docker/config.json", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org := uuid.New()
			spec := registrySpec(t, `{"applications":[{"name":"app","appType":"container","runAs":"root","image":"quay.io/team/app:v1"}]}`)
			const body = "{ \"auths\": {} }\n"
			var cfg domain.ConfigProviderSpec
			require.NoError(t, cfg.FromInlineConfigProviderSpec(api.InlineConfigProviderSpec{Inline: []api.FileSpec{{Path: tc.path, Content: body}, {Path: "/etc/containers/registries.conf", Content: ""}}}))
			spec.Config = &[]domain.ConfigProviderSpec{cfg}
			logic := registryRenderLogic(t, org, func(needs []registryconfig.PullNeed) (*registryconfig.Composition, error) {
				require.Len(t, needs, 1)
				require.Equal(t, tc.suppressed, needs[0].SuppressAuthentication)
				var supplier domain.Repository
				require.NoError(t, json.Unmarshal([]byte(`{"spec":{"type":"oci","registry":"quay.io","ociAuth":{"authType":"docker","username":"user","password":"secret"}}}`), &supplier))
				supplier.Metadata.Name = lo.ToPtr("repo")
				result := registryComposition(needs)
				result.Endpoints[0].RepositoryNames = []string{"repo"}
				result.Selections[0].Supplier = &supplier
				result.Selections[0].Outcome = registryconfig.OutcomeSelected
				return result, nil
			})
			rendered, err := logic.RenderSpec(context.Background(), org, spec)
			require.NoError(t, err)
			requireRenderedAuthFile(t, rendered.Config, tc.path, body)
			if tc.suppressed {
				require.Empty(t, rendered.ConfigResources)
				require.Empty(t, rendered.ociRepositoryAssociations)
			} else {
				require.NotEmpty(t, rendered.ConfigResources)
				require.Equal(t, []model.OCIRepositoryAssociation{{RepositoryName: "repo", SelectedSupplier: true, ConfigurationContributor: true, ApplicationNames: []string{"app"}}}, rendered.ociRepositoryAssociations)
			}
		})
	}
}

func requireRenderedAuthFile(t *testing.T, rendered []byte, path, body string) {
	t.Helper()
	var providers []api.ConfigProviderSpec
	require.NoError(t, json.Unmarshal(rendered, &providers))
	require.Len(t, providers, 1)
	inline, err := providers[0].AsInlineConfigProviderSpec()
	require.NoError(t, err)
	for _, file := range inline.Inline {
		if file.Path == path {
			contents, err := file.ContentsDecoded()
			require.NoError(t, err)
			require.Equal(t, body, string(contents))
			return
		}
	}
	t.Fatalf("rendered auth file %s is missing", path)
}

func TestRegistryRenderFlattensAuthoredFiles(t *testing.T) {
	const (
		name    = "auth-source"
		path    = "/root/.config/containers/auth.json"
		body    = "{ \"auths\": {} }\n"
		fleet   = "fleet"
		version = "1"
	)
	for _, source := range []string{"Git", "HTTP"} {
		t.Run("When auth is authored via "+source+" it should preserve the bytes and suppress credential selection", func(t *testing.T) {
			org := uuid.New()
			kv := newTestKVStore()
			repos := repositoryservice.NewMockService(gomock.NewController(t))
			var item domain.ConfigProviderSpec
			var repo *domain.Repository
			switch source {
			case "Git":
				const url = "http://127.0.0.1:1/config.git"
				repo = makeGitRepository(name, url)
				item = makeGitConfigItem(t, name, name, "main")
				git, err := item.AsGitConfigProviderSpec()
				require.NoError(t, err)
				urlKey := kvstore.RepositoryUrlKey{OrgID: org, Fleet: fleet, TemplateVersion: version, Repository: name}
				revKey := kvstore.GitRevisionKey{OrgID: org, Fleet: fleet, TemplateVersion: version, Repository: name, TargetRevision: git.GitRef.TargetRevision}
				contentsKey := kvstore.GitContentsKey{OrgID: org, Fleet: fleet, TemplateVersion: version, Repository: name, TargetRevision: git.GitRef.TargetRevision, Path: git.GitRef.Path}
				ignition := fmt.Sprintf(`{"ignition":{"version":"3.4.0"},"storage":{"files":[{"path":%q,"contents":{"source":"data:;base64,%s"}}]}}`, path, base64.StdEncoding.EncodeToString([]byte(body)))
				kv.seed(urlKey.ComposeKey(), []byte(url))
				kv.seed(revKey.ComposeKey(), []byte("cached-commit"))
				kv.seed(contentsKey.ComposeKey(), []byte(ignition))
			case "HTTP":
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if _, err := w.Write([]byte(body)); err != nil {
						t.Errorf("write authored auth response: %v", err)
					}
				}))
				t.Cleanup(server.Close)
				repo = makeHTTPRepository(name, server.URL)
				item = makeHTTPConfigItem(name, name, "/auth.json", path)
			}
			repos.EXPECT().GetRepository(gomock.Any(), org, name).Return(repo, domain.StatusOK())
			repos.EXPECT().ListRepositories(gomock.Any(), org, gomock.Any()).Return(&domain.RepositoryList{}, domain.StatusOK())
			logic := NewDeviceRenderLogic(logrus.New(), nil, repos, nil, nil, kv, &config.Config{}).
				WithRegistryConfigSnapshotFactory(func(uuid.UUID, []registryconfig.Candidate) (registryconfig.Composer, error) {
					return registryFixtureComposer(func(needs []registryconfig.PullNeed) (*registryconfig.Composition, error) {
						require.Len(t, needs, 1)
						require.True(t, needs[0].SuppressAuthentication)
						return &registryconfig.Composition{}, nil
					}), nil
				})
			state := logic.newRenderState(org, createTestEvent(domain.DeviceKind, domain.EventReasonResourceUpdated, "device"))
			state.ownerFleet = lo.ToPtr(fleet)
			state.templateVersion = lo.ToPtr(version)
			spec := registrySpec(t, `{"applications":[{"name":"app","appType":"container","runAs":"root","image":"quay.io/team/app:v1"}]}`)
			spec.Config = &[]domain.ConfigProviderSpec{item}
			rendered, err := state.renderSpec(t.Context(), spec)
			require.NoError(t, err)
			requireRenderedAuthFile(t, rendered.Config, path, body)
			require.Empty(t, rendered.ConfigResources)
		})
	}
}

func TestRegistryRenderComposerError(t *testing.T) {
	org := uuid.New()
	want := errors.New("credential ambiguity at quay.io: repositories a, b")
	logic := registryRenderLogic(t, org, func([]registryconfig.PullNeed) (*registryconfig.Composition, error) { return nil, want })
	_, err := logic.RenderSpec(context.Background(), org, &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "quay.io/os:v1"}})
	require.ErrorIs(t, err, want)
}

func TestRegistryRenderNoNeeds(t *testing.T) {
	logic := NewDeviceRenderLogic(logrus.New(), nil, nil, nil, nil, newTestKVStore(), &config.Config{})
	result, err := logic.RenderSpec(context.Background(), uuid.New(), &domain.DeviceSpec{})
	require.NoError(t, err)
	require.Empty(t, result.ConfigResources)
}

func TestRegistryRenderPaging(t *testing.T) {
	org := uuid.New()
	repo := repositoryservice.NewMockService(gomock.NewController(t))
	next := "next"
	gomock.InOrder(
		repo.EXPECT().ListRepositories(gomock.Any(), org, domain.ListRepositoriesParams{}).Return(&domain.RepositoryList{Items: []domain.Repository{{Metadata: domain.ObjectMeta{Name: lo.ToPtr("a")}}}, Metadata: domain.ListMeta{Continue: &next}}, domain.StatusOK()),
		repo.EXPECT().ListRepositories(gomock.Any(), org, domain.ListRepositoriesParams{Continue: &next}).Return(&domain.RepositoryList{Items: []domain.Repository{{Metadata: domain.ObjectMeta{Name: lo.ToPtr("b")}}}}, domain.StatusOK()),
	)
	called := 0
	logic := NewDeviceRenderLogic(logrus.New(), nil, repo, nil, nil, newTestKVStore(), &config.Config{}).WithRegistryConfigSnapshotFactory(func(id uuid.UUID, candidates []registryconfig.Candidate) (registryconfig.Composer, error) {
		called++
		require.Equal(t, org, id)
		require.Len(t, candidates, 2)
		for _, c := range candidates {
			require.Equal(t, org, c.OrganizationID)
		}
		return registryFixtureComposer(func([]registryconfig.PullNeed) (*registryconfig.Composition, error) {
			return &registryconfig.Composition{}, nil
		}), nil
	})
	_, err := logic.RenderSpec(context.Background(), org, &domain.DeviceSpec{Os: &domain.DeviceOsSpec{Image: "quay.io/os:v1"}})
	require.NoError(t, err)
	require.Equal(t, 1, called)
}
