package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/store/model"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Repository device delivery HTTP permissions", func() {
	It("When authenticated callers manage ordinary and seeded repositories it should enforce the same roles and mask secrets", func() {
		suite := NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)

		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var role string
			switch r.Header.Get("Authorization") {
			case "Bearer repository-viewer":
				role = api.ExternalRoleViewer
			case "Bearer repository-operator":
				role = api.ExternalRoleOperator
			case "Bearer repository-admin":
				role = api.ExternalRoleOrgAdmin
			default:
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub": role, "preferred_username": role, "roles": []string{role},
			})
		}))
		DeferCleanup(provider.Close)

		var roles api.AuthRoleAssignment
		Expect(roles.FromAuthDynamicRoleAssignment(api.AuthDynamicRoleAssignment{
			Type: api.AuthDynamicRoleAssignmentTypeDynamic, ClaimPath: []string{"roles"},
		})).To(Succeed())
		var organizations api.AuthOrganizationAssignment
		Expect(organizations.FromAuthStaticOrganizationAssignment(api.AuthStaticOrganizationAssignment{
			Type: api.AuthStaticOrganizationAssignmentTypeStatic, OrganizationName: "repository-http",
		})).To(Succeed())
		suite.cfg.Auth.OAuth2 = &api.OAuth2ProviderSpec{
			ProviderType: api.Oauth2, Enabled: lo.ToPtr(true),
			AuthorizationUrl: provider.URL + "/authorize", TokenUrl: provider.URL + "/token",
			UserinfoUrl: provider.URL + "/userinfo", Issuer: lo.ToPtr(provider.URL),
			ClientId: "repository-http", ClientSecret: "unused-by-userinfo-validation",
			UsernameClaim:  lo.ToPtr([]string{"preferred_username"}),
			RoleAssignment: roles, OrganizationAssignment: organizations,
		}
		suite.cfg.KV.Hostname = redisHost
		suite.cfg.KV.Port = redisPort
		suite.cfg.KV.Password = redisPassword
		certStore := filepath.Join(GinkgoT().TempDir(), "certs")
		Expect(os.MkdirAll(certStore, 0o700)).To(Succeed())
		suite.cfg.Service.CertStore = certStore
		suite.cfg.CA.InternalConfig.CertStore = certStore
		ca, serverCerts, _, err := testutil.NewTestCerts(suite.cfg)
		Expect(err).ToNot(HaveOccurred())
		queues := testutil.NewTestProvider(suite.Log)
		server, listener, err := testutil.NewTestApiServer(suite.Log, suite.cfg, suite.DB, ca, serverCerts, queues)
		Expect(err).ToNot(HaveOccurred())
		suite.cfg.Service.Address = listener.Addr().String()
		ctx, cancel := context.WithCancel(suite.Ctx)
		done := make(chan error, 1)
		go func() { done <- server.Run(ctx) }()
		DeferCleanup(func() {
			cancel()
			var runErr error
			Eventually(done, 30*time.Second).Should(Receive(&runErr))
			Expect(runErr).ToNot(HaveOccurred())
			queues.Stop()
			queues.Wait()
		})
		client, err := testutil.NewBareHTTPsClient(ca.GetCABundleX509(), nil)
		Expect(err).ToNot(HaveOccurred())
		client.Timeout = 10 * time.Second
		DeferCleanup(client.CloseIdleConnections)
		baseURL := "https://" + listener.Addr().String() + "/api/v1/repositories"
		request := func(method, path, token string, body any) (int, []byte, error) {
			GinkgoHelper()
			var reader io.Reader
			if body != nil {
				data, err := json.Marshal(body)
				Expect(err).ToNot(HaveOccurred())
				reader = bytes.NewReader(data)
			}
			req, err := http.NewRequestWithContext(ctx, method, baseURL+path, reader)
			Expect(err).ToNot(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			if method == http.MethodPatch {
				req.Header.Set("Content-Type", "application/json-patch+json")
			}
			resp, err := client.Do(req)
			if err != nil {
				return 0, nil, err
			}
			defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
			data, err := io.ReadAll(resp.Body)
			return resp.StatusCode, data, err
		}
		Eventually(func(g Gomega) {
			status, body, err := request(http.MethodGet, "", "repository-operator", nil)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(status).To(Equal(http.StatusOK), string(body))
		}, 60*time.Second, 100*time.Millisecond).Should(Succeed())

		const marker = "flightctl.io/installation-seed"
		const registry = "quay.io"
		const password = "http-delivery-secret"
		checkStoredPassword := func(repo model.Repository) {
			GinkgoHelper()
			spec, err := repo.Spec.Data.AsOciRepoSpec()
			Expect(err).ToNot(HaveOccurred())
			auth, err := spec.OciAuth.AsDockerAuth()
			Expect(err).ToNot(HaveOccurred())
			plaintext, encrypted, err := encryption.Decrypt(suite.Ctx, encryption.Ciphertext(auth.Password))
			Expect(err).ToNot(HaveOccurred())
			Expect(encrypted).To(BeTrue())
			Expect(string(plaintext)).To(Equal(password))
		}
		checkResponse := func(body []byte, expected, seeded bool) api.Repository {
			GinkgoHelper()
			var repo api.Repository
			Expect(json.Unmarshal(body, &repo)).To(Succeed())
			spec, err := repo.Spec.AsOciRepoSpec()
			Expect(err).ToNot(HaveOccurred())
			Expect(spec.DevicePullAccess).To(Equal(lo.ToPtr(expected)))
			auth, err := spec.OciAuth.AsDockerAuth()
			Expect(err).ToNot(HaveOccurred())
			Expect(auth.Password).To(Equal(api.MaskedValuePlaceholder))
			origin, marked := lo.FromPtr(repo.Metadata.Annotations)[marker]
			Expect(marked).To(Equal(seeded))
			if seeded {
				Expect(origin).To(Equal(registry))
			}
			return repo
		}
		otherOrg, err := suite.OrganizationStore.Create(ctx, &model.Organization{ExternalID: "repository-private", DisplayName: "Private"})
		Expect(err).ToNot(HaveOccurred())
		var orgID uuid.UUID
		for _, fixture := range []struct {
			name   string
			mode   api.OciRepoSpecAccessMode
			seeded bool
		}{
			{name: "http-delivery-read", mode: api.Read},
			{name: "http-delivery-readwrite", mode: api.ReadWrite},
			{name: "http-delivery-seed", mode: api.Read, seeded: true},
		} {
			name, mode := fixture.name, fixture.mode
			var spec api.RepositorySpec
			var auth api.OciAuth
			Expect(auth.FromDockerAuth(api.DockerAuth{Username: "user", Password: password})).To(Succeed())
			Expect(spec.FromOciRepoSpec(api.OciRepoSpec{
				Type: api.OciRepoSpecTypeOci, Registry: registry, AccessMode: &mode,
				DevicePullAccess: lo.ToPtr(true), OciAuth: &auth,
			})).To(Succeed())
			repo := api.Repository{ApiVersion: "v1beta1", Kind: api.RepositoryKind, Metadata: api.ObjectMeta{Name: &name}, Spec: spec}
			forged := repo
			forged.Metadata.Annotations = &map[string]string{marker: registry}
			status, body, err := request(http.MethodPost, "", "repository-operator", forged)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(http.StatusBadRequest), string(body))
			if fixture.seeded {
				repo = forged
				_, created := suite.Repository.CreateRepository(suite.Ctx, orgID, repo)
				Expect(created.Code).To(BeNumerically("==", http.StatusCreated))
			} else {
				status, body, err = request(http.MethodPost, "", "repository-operator", repo)
				Expect(err).ToNot(HaveOccurred())
				Expect(status).To(Equal(http.StatusCreated), string(body))
				checkResponse(body, true, false)
				var stored model.Repository
				Expect(suite.DB.WithContext(suite.Ctx).Where("name = ?", name).First(&stored).Error).To(Succeed())
				orgID = stored.OrgID
			}
			private := repo
			privateName := name + "-private"
			private.Metadata.Name = &privateName
			_, created := suite.Repository.CreateRepository(suite.Ctx, otherOrg.ID, private)
			Expect(created.Code).To(BeNumerically("==", http.StatusCreated))
			status, body, err = request(http.MethodGet, "/"+privateName, "repository-operator", nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(http.StatusNotFound), string(body))
			status, body, err = request(http.MethodGet, "", "repository-viewer", nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(http.StatusOK), string(body))
			var listed api.RepositoryList
			Expect(json.Unmarshal(body, &listed)).To(Succeed())
			Expect(listed.Items).To(HaveLen(1))
			Expect(listed.Items[0].Metadata.Name).To(HaveValue(Equal(name)))
			listedBody, err := json.Marshal(listed.Items[0])
			Expect(err).ToNot(HaveOccurred())
			checkResponse(listedBody, true, fixture.seeded)

			for _, enabled := range []bool{true, false} {
				By(fmt.Sprintf("checking %s viewer access with delivery=%t", name, enabled))
				status, body, err = request(http.MethodGet, "/"+name, "repository-viewer", nil)
				Expect(err).ToNot(HaveOccurred())
				Expect(status).To(Equal(http.StatusOK), string(body))
				checkResponse(body, enabled, fixture.seeded)

				var before model.Repository
				Expect(suite.DB.WithContext(suite.Ctx).Where("name = ?", name).First(&before).Error).ToNot(HaveOccurred())
				patch := []map[string]any{{"op": "replace", "path": "/spec/devicePullAccess", "value": !enabled}}
				status, body, err = request(http.MethodPatch, "/"+name, "repository-viewer", patch)
				Expect(err).ToNot(HaveOccurred())
				Expect(status).To(Equal(http.StatusForbidden), string(body))
				var after model.Repository
				Expect(suite.DB.WithContext(suite.Ctx).Where("name = ?", name).First(&after).Error).ToNot(HaveOccurred())
				Expect(after.Spec).To(Equal(before.Spec))
				Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))

				status, body, err = request(http.MethodPatch, "/"+name, "invalid-token", patch)
				Expect(err).ToNot(HaveOccurred())
				Expect(status).To(Equal(http.StatusUnauthorized), string(body))

				status, body, err = request(http.MethodPatch, "/"+name, "repository-operator", patch)
				Expect(err).ToNot(HaveOccurred())
				Expect(status).To(Equal(http.StatusOK), string(body))
				checkResponse(body, !enabled, fixture.seeded)
				Expect(suite.DB.WithContext(suite.Ctx).Where("name = ?", name).First(&after).Error).ToNot(HaveOccurred())
				storedSpec, err := after.Spec.Data.AsOciRepoSpec()
				Expect(err).ToNot(HaveOccurred())
				Expect(storedSpec.DevicePullAccess).To(Equal(lo.ToPtr(!enabled)))
				checkStoredPassword(after)
			}

			current := checkResponse(body, true, fixture.seeded)
			if fixture.seeded {
				remove := []map[string]any{{"op": "remove", "path": "/metadata/annotations"}}
				status, body, err = request(http.MethodPatch, "/"+name, "repository-operator", remove)
				Expect(err).ToNot(HaveOccurred())
				Expect(status).To(Equal(http.StatusBadRequest), string(body))
			}
			current.Metadata.Annotations = &map[string]string{marker: "forged.example.com"}
			status, body, err = request(http.MethodPut, "/"+name, "repository-operator", current)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(http.StatusBadRequest), string(body))
			current.Metadata.Annotations = nil
			current.Metadata.Labels = &map[string]string{"edited": "true"}
			status, body, err = request(http.MethodPut, "/"+name, "repository-operator", current)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(http.StatusOK), string(body))
			updated := checkResponse(body, true, fixture.seeded)
			Expect(updated.Metadata.Labels).To(Equal(current.Metadata.Labels))
			var stored model.Repository
			Expect(suite.DB.WithContext(suite.Ctx).Where("name = ?", name).First(&stored).Error).To(Succeed())
			checkStoredPassword(stored)
			status, body, err = request(http.MethodDelete, "/"+name, "repository-viewer", nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(http.StatusForbidden), string(body))
			status, body, err = request(http.MethodDelete, "/"+name, "repository-admin", nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(status).To(Equal(http.StatusOK), string(body))
		}
	})
})
