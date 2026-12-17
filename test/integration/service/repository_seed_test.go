package service_test

import (
	"encoding/json"
	"net/http"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/store"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Installation Repository seeding", func() {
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

		Expect(suite.Repository.SeedInstallationRegistry(suite.Ctx, suite.OrgID, registry, original)).To(Succeed())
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
