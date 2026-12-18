package service_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
)

var _ = Describe("Installation Repository seeding", func() {
	It("When the startup source or allowlist changes it should reconcile only usable credentials across existing organizations", func() {
		suite := NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)

		const redHat = "registry.redhat.io"
		const name = "installation-registry-redhat-io"
		const mirror = "mirror.example.com:5000"
		ctx := suite.Ctx
		otherOrg, err := suite.OrganizationStore.Create(ctx, &model.Organization{ExternalID: "seed-organization", DisplayName: "Seed Organization"})
		Expect(err).NotTo(HaveOccurred())
		orgIDs := []uuid.UUID{suite.OrgID, otherOrg.ID}
		orgs := organizationservice.NewServiceHandler(suite.OrganizationStore)
		k8s := k8sclient.NewMockK8SClient(gomock.NewController(GinkgoT()))
		ref := config.RegistrySeedSecretRef{Namespace: "installation", Name: "pull-secret", Key: ".dockerconfigjson"}
		cfg := &config.RegistryCredentialsConfig{Seed: config.RegistrySeedConfig{Enabled: true, Source: config.RegistrySeedSource{SecretRef: &ref}}}
		secret := &corev1.Secret{Data: map[string][]byte{ref.Key: []byte(`{"auths":{"registry.redhat.io":{"username":"user","password":"first-rh"},"mirror.example.com:5000":{"username":"user","password":"first-mirror"},"broken.example.com":{"auth":"!"}}}`)}}
		checkSeed := func(orgID uuid.UUID, registry, wantPassword string, wantDelivery bool, size int) {
			GinkgoHelper()
			list, status := suite.Repository.ListRepositories(ctx, orgID, api.ListRepositoriesParams{})
			Expect(status.Code).To(BeNumerically("==", http.StatusOK))
			Expect(list.Items).To(HaveLen(size))
			seed, found := lo.Find(list.Items, func(repo api.Repository) bool {
				return lo.FromPtr(repo.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed] == registry
			})
			Expect(found).To(BeTrue(), "registry %s in organization %s", registry, orgID)
			if registry == redHat {
				Expect(seed.Metadata.Name).To(HaveValue(Equal(name)))
			}
			spec, err := seed.Spec.AsOciRepoSpec()
			Expect(err).NotTo(HaveOccurred())
			Expect(spec.Registry).To(Equal(registry))
			Expect(spec.AccessMode).To(HaveValue(Equal(api.Read)))
			Expect(spec.DevicePullAccess).To(HaveValue(Equal(wantDelivery)))
			auth, err := spec.OciAuth.AsDockerAuth()
			Expect(err).NotTo(HaveOccurred())
			password, encrypted, err := encryption.Decrypt(ctx, encryption.Ciphertext(auth.Password))
			Expect(err).NotTo(HaveOccurred())
			Expect(encrypted).To(BeTrue())
			Expect(string(password)).To(Equal(wantPassword))
		}

		reconcile := func(client k8sclient.K8SClient, count int) map[string]api.DockerAuth {
			GinkgoHelper()
			snapshot := tasks.ResolveInstallationRegistrySnapshot(ctx, cfg, client, suite.Log)
			Expect(snapshot).To(HaveLen(count))
			tasks.ReconcileInstallationRepositoriesAtStartup(ctx, snapshot, orgs, suite.Repository, suite.Log)
			return snapshot
		}
		createOrg := func(externalID string) uuid.UUID {
			GinkgoHelper()
			org, err := suite.OrganizationStore.Create(ctx, &model.Organization{ExternalID: externalID, DisplayName: externalID})
			Expect(err).NotTo(HaveOccurred())
			return org.ID
		}
		k8s.EXPECT().GetSecret(gomock.Any(), ref.Namespace, ref.Name).Return(secret, nil)
		reconcile(k8s, 1)
		for _, orgID := range orgIDs {
			checkSeed(orgID, redHat, "first-rh", true, 1)
		}
		_, status := suite.Repository.PatchRepository(ctx, otherOrg.ID, name, api.PatchRequest{
			{Op: "replace", Path: "/spec/devicePullAccess", Value: lo.ToPtr[any](false)},
		})
		Expect(status.Code).To(BeNumerically("==", http.StatusOK))

		cfg.Seed.Registries = []string{redHat, mirror, "broken.example.com"}
		k8s.EXPECT().GetSecret(gomock.Any(), ref.Namespace, ref.Name).Return(secret, nil)
		reconcile(k8s, 2)
		for _, orgID := range orgIDs {
			checkSeed(orgID, mirror, "first-mirror", true, 2)
		}
		checkSeed(otherOrg.ID, redHat, "first-rh", false, 2)

		Expect(suite.Repository.DeleteRepository(ctx, suite.OrgID, name).Code).To(BeNumerically("==", http.StatusOK))
		cfg.Seed.Enabled = false
		newOrg := createOrg("disabled-seed")
		dispatchSeedEvents(ctx, reconcile(k8s, 0), suite.Repository, suite.Log)(newOrg)
		list, status := suite.Repository.ListRepositories(ctx, newOrg, api.ListRepositoriesParams{})
		Expect(status.Code).To(BeNumerically("==", http.StatusOK))
		Expect(list.Items).To(BeEmpty())
		checkSeed(otherOrg.ID, redHat, "first-rh", false, 2)
		_, status = suite.Repository.GetRepository(ctx, suite.OrgID, name)
		Expect(status.Code).To(BeNumerically("==", http.StatusNotFound))

		file := filepath.Join(GinkgoT().TempDir(), "installation-pull-auth")
		Expect(os.WriteFile(file, []byte(`{"auths":{"registry.redhat.io":{"username":"user","password":"rotated-rh"},"mirror.example.com:5000":{"username":"user","password":"rotated-mirror"}}}`), 0600)).To(Succeed())
		cfg.Seed = config.RegistrySeedConfig{Enabled: true, Source: config.RegistrySeedSource{AuthFile: &file}, Registries: []string{mirror}}
		snapshot := reconcile(nil, 1)
		newOrg = createOrg("excluded-seed")
		dispatchSeedEvents(ctx, snapshot, suite.Repository, suite.Log)(newOrg)
		checkSeed(newOrg, mirror, "rotated-mirror", true, 1)
		checkSeed(suite.OrgID, mirror, "rotated-mirror", true, 1)
		checkSeed(otherOrg.ID, mirror, "rotated-mirror", true, 2)
		checkSeed(otherOrg.ID, redHat, "first-rh", false, 2)

		cfg.Seed.Registries = []string{redHat, mirror}
		reconcile(nil, 2)
		checkSeed(suite.OrgID, redHat, "rotated-rh", true, 2)
		checkSeed(otherOrg.ID, redHat, "rotated-rh", false, 2)
	})

	It("When installation registry credentials change it should refresh only auth and emit ordinary events", func() {
		suite := NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)

		const registry = "registry.redhat.io"
		const name = "installation-registry-redhat-io"
		original := api.DockerAuth{AuthType: api.Docker, Username: "seed-user", Password: "original-seed-password"}
		rotated := api.DockerAuth{AuthType: api.Docker, Username: "seed-user", Password: "rotated-seed-password"}
		getRepository := func() *api.Repository {
			GinkgoHelper()
			repo, status := suite.Repository.GetRepository(suite.Ctx, suite.OrgID, name)
			Expect(status.Code).To(BeNumerically("==", http.StatusOK))
			return repo
		}
		getEvents := func() []api.EventReason {
			GinkgoHelper()
			list, err := suite.EventStore.List(suite.Ctx, suite.OrgID, store.ListParams{Limit: 100})
			Expect(err).NotTo(HaveOccurred())
			var reasons []api.EventReason
			for _, event := range list.Items {
				if event.InvolvedObject.Kind != api.RepositoryKind || event.InvolvedObject.Name != name {
					continue
				}
				data, err := json.Marshal(event)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(data)).NotTo(ContainSubstring(original.Username))
				Expect(string(data)).NotTo(ContainSubstring(original.Password))
				Expect(string(data)).NotTo(ContainSubstring(rotated.Password))
				reasons = append(reasons, event.Reason)
			}
			return reasons
		}

		Expect(suite.Repository.CreateInstallationRegistrySeed(suite.Ctx, suite.OrgID, registry, original)).To(Succeed())
		created := getRepository()
		Expect(created.Metadata.Annotations).To(HaveValue(HaveKeyWithValue(api.RepositoryAnnotationInstallationSeed, registry)))
		Expect(getEvents()).To(ConsistOf(api.EventReasonResourceCreated))

		_, status := suite.Repository.PatchRepository(suite.Ctx, suite.OrgID, name, api.PatchRequest{
			{Op: "replace", Path: "/spec/devicePullAccess", Value: lo.ToPtr[any](false)},
			{Op: "add", Path: "/metadata/labels", Value: lo.ToPtr[any](map[string]string{"preserve": "yes"})},
		})
		Expect(status.Code).To(BeNumerically("==", http.StatusOK))
		edited := getRepository()
		expectedEvents := getEvents()
		Expect(expectedEvents).To(ConsistOf(api.EventReasonResourceCreated, api.EventReasonResourceUpdated))

		Expect(suite.Repository.CreateInstallationRegistrySeed(suite.Ctx, suite.OrgID, registry, rotated)).To(Succeed())
		Expect(getRepository()).To(Equal(edited))
		Expect(getEvents()).To(Equal(expectedEvents))

		Expect(suite.Repository.SeedInstallationRegistry(suite.Ctx, suite.OrgID, registry, original)).To(Succeed())
		Expect(getRepository()).To(Equal(edited))
		Expect(getEvents()).To(Equal(expectedEvents))

		Expect(suite.Repository.SeedInstallationRegistry(suite.Ctx, suite.OrgID, registry, rotated)).To(Succeed())
		refreshed := getRepository()
		Expect(refreshed.Metadata.ResourceVersion).NotTo(Equal(edited.Metadata.ResourceVersion))
		Expect(refreshed.Metadata.Labels).To(Equal(edited.Metadata.Labels))
		Expect(refreshed.Metadata.Annotations).To(Equal(edited.Metadata.Annotations))
		spec, err := refreshed.Spec.AsOciRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		Expect(spec.DevicePullAccess).To(HaveValue(BeFalse()))
		credential, err := spec.OciAuth.AsDockerAuth()
		Expect(err).NotTo(HaveOccurred())
		password, encrypted, err := encryption.Decrypt(suite.Ctx, encryption.Ciphertext(credential.Password))
		Expect(err).NotTo(HaveOccurred())
		Expect(encrypted).To(BeTrue())
		credential.Password = string(password)
		Expect(credential).To(Equal(rotated))
		Expect(getEvents()).To(ConsistOf(api.EventReasonResourceCreated, api.EventReasonResourceUpdated, api.EventReasonResourceUpdated))
	})
})
