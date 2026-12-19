package service_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/consts"
	imagebuilderapi "github.com/flightctl/flightctl/internal/imagebuilder_api"
	imagebuilderstore "github.com/flightctl/flightctl/internal/imagebuilder_api/store"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/flightctl/flightctl/internal/store"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	"github.com/flightctl/flightctl/internal/worker_client"
	workerserver "github.com/flightctl/flightctl/internal/worker_server"
	"github.com/flightctl/flightctl/pkg/queues"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/redis/go-redis/v9"
	"github.com/samber/lo"
	"gorm.io/gorm"
)

const (
	seedRedHat = "registry.redhat.io"
	seedMirror = "mirror.example.com:5000"
)

var _ = Describe("New organization registry seeding", func() {
	It("When authenticated APIs insert organizations it should seed from the current source", func(ctx SpecContext) {
		suite := NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)
		cfg := suite.cfg
		certStore := filepath.Join(GinkgoT().TempDir(), "certs")
		Expect(os.MkdirAll(certStore, 0700)).To(Succeed())
		cfg.Service.CertStore = certStore
		cfg.CA.InternalConfig.CertStore = certStore
		ca, serverCerts, _, err := testutil.NewTestCerts(cfg)
		Expect(err).NotTo(HaveOccurred())
		cfg.KV.Hostname, cfg.KV.Port, cfg.KV.Password = redisHost, redisPort, redisPassword
		configureSeedTestAuth(cfg)

		file := filepath.Join(GinkgoT().TempDir(), "installation-pull-auth")
		writeSeedSource(file, "initial")
		cfg.RegistryCredentials = &config.RegistryCredentialsConfig{Seed: config.RegistrySeedConfig{
			Enabled: true, Source: config.RegistrySeedSource{AuthFile: &file}, Registries: []string{seedRedHat, seedMirror},
		}}

		newProvider := func() queues.Provider {
			GinkgoHelper()
			provider, err := queues.NewRedisProvider(ctx, suite.Log, "organization-seed-"+uuid.NewString(), redisHost, redisPort, redisPassword, queues.DefaultRetryConfig())
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { provider.Stop(); provider.Wait() })
			return provider
		}
		server, listener, err := testutil.NewTestApiServer(suite.Log, cfg, suite.DB, ca, serverCerts, newProvider())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = listener.Close() })
		cfg.Service.Address = listener.Addr().String()
		cfg.ImageBuilderService.Address = nextSeedTestAddress()

		builderKV, err := kvstore.NewKVStore(ctx, suite.Log, redisHost, redisPort, redisPassword)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(builderKV.Close)
		builder, err := imagebuilderapi.New(suite.Log, cfg, imagebuilderstore.NewStore(suite.DB, suite.Log), suite.DB, builderKV, newProvider())
		Expect(err).NotTo(HaveOccurred())
		startSeedTestServer(ctx, builder.Run)
		builderURL := "http://" + cfg.ImageBuilderService.Address
		builderHTTP := &http.Client{Timeout: 3 * time.Second}
		DeferCleanup(builderHTTP.CloseIdleConnections)
		Eventually(func(g Gomega) {
			expectSeedTestGET(ctx, g, builderHTTP, builderURL+cfg.ImageBuilderService.HealthChecks.ReadinessPath, "")
		}).WithTimeout(20 * time.Second).Should(Succeed())

		stream := redis.NewClient(&redis.Options{Addr: fmt.Sprintf("%s:%d", redisHost, redisPort), Password: redisPassword.Value()})
		DeferCleanup(stream.Close)
		lookupOrg := func(client *http.Client, url, orgName string) uuid.UUID {
			GinkgoHelper()
			var id uuid.UUID
			// Reserve a SQL connection before the request so it cannot share the writer's connection.
			Expect(suite.DB.WithContext(ctx).Connection(func(observer *gorm.DB) error {
				expectSeedTestGET(ctx, Default, client, url, orgName)
				rows, err := organizationstore.NewOrganizationStore(observer).ListByExternalIDs(ctx, []string{orgName})
				Expect(err).NotTo(HaveOccurred())
				Expect(rows).To(HaveLen(1))
				id = rows[0].ID
				return nil
			})).To(Succeed())
			return id
		}
		builderOrg := "seed-builder-" + uuid.NewString()
		builderList := builderURL + "/api/v1/imagebuilds"
		firstID := lookupOrg(builderHTTP, builderList, builderOrg)
		Expect(lookupOrg(builderHTTP, builderList, builderOrg)).To(Equal(firstID))
		entries, err := stream.XRange(ctx, consts.TaskQueue, "-", "+").Result()
		Expect(err).NotTo(HaveOccurred())
		var notifications []string
		for _, entry := range entries {
			body, _ := entry.Values["body"].(string)
			var message worker_client.EventWithOrgId
			if json.Unmarshal([]byte(body), &message) == nil && message.OrgId == firstID && message.Event.InvolvedObject.Kind == api.OrganizationKind {
				notifications = append(notifications, body)
			}
		}
		Expect(notifications).To(HaveLen(1))
		message, err := json.Marshal(newOrganizationCreatedEvent(firstID))
		Expect(err).NotTo(HaveOccurred())
		Expect(notifications[0]).To(MatchJSON(message))

		// Pause worker startup reconciliation while the main consumer handles its first pending message.
		unblock := make(chan struct{})
		var release sync.Once
		resume := func() { release.Do(func() { close(unblock) }) }
		worker, err := workerserver.New(cfg, suite.Log, suite.DB, seedStartupGate{Provider: newProvider(), release: unblock}, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		stopWorker := startSeedTestServer(ctx, worker.Run)
		DeferCleanup(resume)
		expectSeededFrom(ctx, suite, firstID, "initial")
		resume()
		expectSeededFrom(ctx, suite, suite.OrgID, "initial")
		writeSeedSource(file, "rotated")

		startSeedTestServer(ctx, server.Run)
		apiHTTP, err := testutil.NewBareHTTPsClient(ca.GetCABundleX509(), nil)
		Expect(err).NotTo(HaveOccurred())
		apiHTTP.Timeout = 3 * time.Second
		DeferCleanup(apiHTTP.CloseIdleConnections)
		apiURL := "https://" + listener.Addr().String()
		Eventually(func(g Gomega) {
			expectSeedTestGET(ctx, g, apiHTTP, apiURL+cfg.Service.HealthChecks.ReadinessPath, "")
		}).WithTimeout(20 * time.Second).Should(Succeed())
		apiID := lookupOrg(apiHTTP, apiURL+"/api/v1/repositories", "seed-api-"+uuid.NewString())
		expectSeededFrom(ctx, suite, apiID, "rotated")
		expectSeededFrom(ctx, suite, firstID, "initial")

		stopWorker()
		worker, err = workerserver.New(cfg, suite.Log, suite.DB, newProvider(), nil, nil)
		Expect(err).NotTo(HaveOccurred())
		startSeedTestServer(ctx, worker.Run)
		expectSeededFrom(ctx, suite, firstID, "rotated")
		newID := lookupOrg(builderHTTP, builderList, "seed-later-"+uuid.NewString())
		expectSeededFrom(ctx, suite, newID, "rotated")

		Eventually(func(g Gomega) {
			list, err := suite.EventStore.List(ctx, newID, store.ListParams{Limit: 100})
			g.Expect(err).NotTo(HaveOccurred())
			created := 0
			for _, event := range list.Items {
				g.Expect(event.InvolvedObject.Kind).NotTo(Equal(api.OrganizationKind))
				if event.Reason == api.EventReasonResourceCreated && event.InvolvedObject.Kind == api.RepositoryKind {
					created++
				}
			}
			g.Expect(created).To(Equal(2))
		}).WithContext(ctx).WithTimeout(15 * time.Second).Should(Succeed())
	}, SpecTimeout(2*time.Minute))
})

type seedStartupGate struct {
	queues.Provider
	release <-chan struct{}
}

func (g seedStartupGate) NewQueueConsumer(ctx context.Context, name string) (queues.QueueConsumer, error) {
	if name == consts.DeviceLabelSyncTaskQueue {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-g.release:
		}
	}
	return g.Provider.NewQueueConsumer(ctx, name)
}

func writeSeedSource(path, revision string) {
	GinkgoHelper()
	data := fmt.Sprintf(`{"auths":{"registry.redhat.io":{"username":"rh","password":"%s-rh"},"mirror.example.com:5000":{"username":"mirror","password":"%s-mirror"}}}`, revision, revision)
	Expect(os.WriteFile(path, []byte(data), 0600)).To(Succeed())
}

func expectSeededFrom(ctx context.Context, suite *ServiceTestSuite, orgID uuid.UUID, revision string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		list, status := suite.Repository.ListRepositories(ctx, orgID, api.ListRepositoriesParams{})
		g.Expect(status.Code).To(BeNumerically("==", http.StatusOK))
		g.Expect(list.Items).To(HaveLen(2))
		for registry, suffix := range map[string]string{seedRedHat: "rh", seedMirror: "mirror"} {
			seed, found := lo.Find(list.Items, func(repo api.Repository) bool {
				return lo.FromPtr(repo.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed] == registry
			})
			g.Expect(found).To(BeTrue())
			spec, err := seed.Spec.AsOciRepoSpec()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(spec.Registry).To(Equal(registry))
			g.Expect(spec.DevicePullAccess).To(HaveValue(BeTrue()))
			auth, err := spec.OciAuth.AsDockerAuth()
			g.Expect(err).NotTo(HaveOccurred())
			password, encrypted, err := encryption.Decrypt(ctx, encryption.Ciphertext(auth.Password))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(encrypted).To(BeTrue())
			g.Expect(string(password)).To(Equal(revision + "-" + suffix))
		}
	}).WithContext(ctx).WithTimeout(15 * time.Second).Should(Succeed())
}

func configureSeedTestAuth(cfg *config.Config) {
	GinkgoHelper()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer seed-")
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"sub": token, "preferred_username": token, "org": "seed-" + token, "roles": []string{api.ExternalRoleViewer},
		})
	}))
	DeferCleanup(provider.Close)
	var roles api.AuthRoleAssignment
	Expect(roles.FromAuthDynamicRoleAssignment(api.AuthDynamicRoleAssignment{
		Type: api.AuthDynamicRoleAssignmentTypeDynamic, ClaimPath: []string{"roles"},
	})).To(Succeed())
	var orgs api.AuthOrganizationAssignment
	Expect(orgs.FromAuthDynamicOrganizationAssignment(api.AuthDynamicOrganizationAssignment{
		Type: api.AuthDynamicOrganizationAssignmentTypeDynamic, ClaimPath: []string{"org"},
	})).To(Succeed())
	cfg.Auth.OAuth2 = &api.OAuth2ProviderSpec{
		ProviderType: api.Oauth2, Enabled: lo.ToPtr(true), Issuer: lo.ToPtr(provider.URL),
		AuthorizationUrl: provider.URL + "/authorize", TokenUrl: provider.URL + "/token", UserinfoUrl: provider.URL + "/userinfo",
		ClientId: "seed-test", ClientSecret: "unused-by-userinfo-validation", UsernameClaim: lo.ToPtr([]string{"preferred_username"}),
		RoleAssignment: roles, OrganizationAssignment: orgs,
	}
}

func expectSeedTestGET(ctx context.Context, g Gomega, client *http.Client, url, token string) {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	g.Expect(err).NotTo(HaveOccurred())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	g.Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(resp.StatusCode).To(Equal(http.StatusOK), string(body))
}

func nextSeedTestAddress() string {
	GinkgoHelper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	address := listener.Addr().String()
	Expect(listener.Close()).To(Succeed())
	return address
}

func startSeedTestServer(ctx context.Context, run func(context.Context) error) func() {
	GinkgoHelper()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			var err error
			Eventually(done).WithTimeout(15 * time.Second).Should(Receive(&err))
			Expect(err).NotTo(HaveOccurred())
		})
	}
	DeferCleanup(stop)
	return stop
}
