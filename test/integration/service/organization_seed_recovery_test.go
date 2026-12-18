package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/service"
	enrollmentrequestservice "github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	repositoryservice "github.com/flightctl/flightctl/internal/service/repository"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/tasks"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"go.uber.org/mock/gomock"
)

var _ = Describe("New organization registry seeding recovery", func() {
	It("When publication, source reads or seed writes fail it should preserve organizations and repair the misses at startup", func() {
		suite := NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)
		ctx := suite.Ctx
		file := filepath.Join(GinkgoT().TempDir(), "installation-pull-auth")
		cfg := &config.RegistryCredentialsConfig{Seed: config.RegistrySeedConfig{
			Enabled: true, Source: config.RegistrySeedSource{AuthFile: &file}, Registries: []string{seedRedHat, seedMirror},
		}}
		log, hook := logtest.NewNullLogger()
		var pending []uuid.UUID
		publishFailure := true
		publisher := seedPublisherFunc(func(_ context.Context, id uuid.UUID) error {
			if publishFailure {
				return errors.New("sensitive publication failure")
			}
			pending = append(pending, id)
			return nil
		})
		orgs := organizationservice.NewServiceHandler(suite.OrganizationStore, organizationservice.WithOrganizationCreatedPublisher(publisher, log))
		createOrg := func(externalID string) uuid.UUID {
			GinkgoHelper()
			rows, err := orgs.UpsertMany(ctx, []*model.Organization{{ExternalID: externalID, DisplayName: externalID}})
			Expect(err).NotTo(HaveOccurred())
			Expect(rows).To(HaveLen(1))
			stored, err := suite.OrganizationStore.GetByID(ctx, rows[0].ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(stored.ExternalID).To(Equal(externalID))
			return stored.ID
		}
		missed := createOrg("missed-publication")
		Expect(pending).To(BeEmpty())
		publishFailure = false
		withoutSource := createOrg("missing-source")
		Expect(pending).To(Equal([]uuid.UUID{withoutSource}))
		failing := &seedWriteFault{Service: suite.Repository, fail: true}
		dispatch := dispatchSeedEvents(ctx, cfg, failing, log)
		dispatch(pending[0])
		writeSeedSource(file, "repair")
		partial := createOrg("partial-seed")
		Expect(pending).To(Equal([]uuid.UUID{withoutSource, partial}))
		dispatch(pending[1])
		failing.fail = false
		Expect(createOrg("missed-publication")).To(Equal(missed))
		Expect(createOrg("missing-source")).To(Equal(withoutSource))
		Expect(createOrg("partial-seed")).To(Equal(partial))
		Expect(pending).To(Equal([]uuid.UUID{withoutSource, partial}))
		for id, count := range map[uuid.UUID]int{missed: 0, withoutSource: 0, partial: 1} {
			list, status := suite.Repository.ListRepositories(ctx, id, api.ListRepositoriesParams{})
			Expect(status.Code).To(BeNumerically("==", http.StatusOK))
			Expect(list.Items).To(HaveLen(count))
			if count == 1 {
				Expect(list.Items[0].Metadata.Annotations).To(HaveValue(HaveKeyWithValue(api.RepositoryAnnotationInstallationSeed, seedRedHat)))
			}
		}
		var warnings []string
		for _, entry := range hook.AllEntries() {
			line, err := entry.String()
			Expect(err).NotTo(HaveOccurred())
			Expect(line).NotTo(ContainSubstring("sensitive publication failure"))
			Expect(line).NotTo(ContainSubstring("repair-mirror"))
			if entry.Level == logrus.WarnLevel {
				warnings = append(warnings, entry.Message)
			}
		}
		Expect(warnings).To(ConsistOf(ContainSubstring("organization creation"), ContainSubstring("configured auth file is unavailable"),
			"Cannot create installation seed Repository for new organization"))

		tasks.ReconcileInstallationRepositoriesAtStartup(ctx, cfg, nil, orgs, failing, log)
		expectSeededFrom(ctx, suite, missed, "repair")
		expectSeededFrom(ctx, suite, withoutSource, "repair")
		expectSeededFrom(ctx, suite, partial, "repair")
	})

	DescribeTable("When creation messages replay it should fill missing seeds and preserve occupied names", func(seeded bool) {
		suite := NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)
		ctx := suite.Ctx
		const name = "installation-registry-redhat-io"
		var notices []uuid.UUID
		orgs := organizationservice.NewServiceHandler(suite.OrganizationStore, organizationservice.WithOrganizationCreatedPublisher(
			seedPublisherFunc(func(_ context.Context, id uuid.UUID) error { notices = append(notices, id); return nil }), suite.Log))
		org := &model.Organization{ExternalID: "occupied-seed", DisplayName: "Occupied Seed"}
		rows, err := orgs.UpsertMany(ctx, []*model.Organization{org})
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveLen(1))
		id := rows[0].ID
		if seeded {
			original := api.DockerAuth{AuthType: api.Docker, Username: "edited-user", Password: "edited-password"}
			Expect(suite.Repository.CreateInstallationRegistrySeed(ctx, id, seedRedHat, original)).To(Succeed())
			_, status := suite.Repository.PatchRepository(ctx, id, name, api.PatchRequest{
				{Op: "replace", Path: "/spec/devicePullAccess", Value: lo.ToPtr[any](false)},
			})
			Expect(status.Code).To(BeNumerically("==", http.StatusOK))
		} else {
			var spec api.RepositorySpec
			Expect(spec.FromOciRepoSpec(api.OciRepoSpec{Type: api.OciRepoSpecTypeOci, Registry: "ordinary.example.com"})).To(Succeed())
			_, status := suite.Repository.CreateRepository(ctx, id, api.Repository{
				ApiVersion: "v1beta1", Kind: api.RepositoryKind, Metadata: api.ObjectMeta{Name: lo.ToPtr(name)}, Spec: spec,
			})
			Expect(status.Code).To(BeNumerically("==", http.StatusCreated))
		}
		before, status := suite.Repository.GetRepository(ctx, id, name)
		Expect(status.Code).To(BeNumerically("==", http.StatusOK))
		Expect(notices).To(Equal([]uuid.UUID{id}))
		file := filepath.Join(GinkgoT().TempDir(), "installation-pull-auth")
		writeSeedSource(file, "first")
		cfg := &config.RegistryCredentialsConfig{Seed: config.RegistrySeedConfig{
			Enabled: true, Source: config.RegistrySeedSource{AuthFile: &file}, Registries: []string{seedRedHat, seedMirror},
		}}
		dispatch := dispatchSeedEvents(ctx, cfg, suite.Repository, suite.Log)
		dispatch(id)
		writeSeedSource(file, "rotated")
		dispatch(id)
		rows, err = orgs.UpsertMany(ctx, []*model.Organization{org})
		Expect(err).NotTo(HaveOccurred())
		service.NewOrgProvisioner(suite.Catalog, suite.Log).EnsureDefaults(ctx, rows)
		Expect(notices).To(Equal([]uuid.UUID{id}))
		after, status := suite.Repository.GetRepository(ctx, id, name)
		Expect(status.Code).To(BeNumerically("==", http.StatusOK))
		Expect(after).To(Equal(before))

		list, status := suite.Repository.ListRepositories(ctx, id, api.ListRepositoriesParams{})
		Expect(status.Code).To(BeNumerically("==", http.StatusOK))
		Expect(list.Items).To(HaveLen(2))
		mirror, found := lo.Find(list.Items, func(repo api.Repository) bool {
			return lo.FromPtr(repo.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed] == seedMirror
		})
		Expect(found).To(BeTrue())
		spec, err := mirror.Spec.AsOciRepoSpec()
		Expect(err).NotTo(HaveOccurred())
		Expect(spec.DevicePullAccess).To(HaveValue(BeTrue()))
		events, err := suite.EventStore.List(ctx, id, store.ListParams{Limit: 100})
		Expect(err).NotTo(HaveOccurred())
		var reasons []api.EventReason
		for _, event := range events.Items {
			if event.InvolvedObject.Kind == api.RepositoryKind && event.InvolvedObject.Name == name {
				reasons = append(reasons, event.Reason)
			}
		}
		if seeded {
			Expect(reasons).To(ConsistOf(api.EventReasonResourceCreated, api.EventReasonResourceUpdated))
		} else {
			Expect(reasons).To(ConsistOf(api.EventReasonResourceCreated))
		}
	}, Entry("edited seed", true), Entry("ordinary Repository", false))
})

type seedPublisherFunc func(context.Context, uuid.UUID) error

func (f seedPublisherFunc) PublishOrganizationCreated(ctx context.Context, id uuid.UUID) error {
	return f(ctx, id)
}

type seedWriteFault struct {
	repositoryservice.Service
	fail bool
}

func (f *seedWriteFault) CreateInstallationRegistrySeed(ctx context.Context, orgID uuid.UUID, registry string, auth api.DockerAuth) error {
	if f.fail && registry == seedMirror {
		return fmt.Errorf("cannot persist %s", auth.Password)
	}
	return f.Service.CreateInstallationRegistrySeed(ctx, orgID, registry, auth)
}

func newOrganizationCreatedEvent(orgID uuid.UUID) worker_client.EventWithOrgId {
	return worker_client.EventWithOrgId{OrgId: orgID, Event: api.Event{
		InvolvedObject: api.ObjectReference{Kind: api.OrganizationKind, Name: orgID.String()},
		Reason:         api.EventReasonResourceCreated,
	}}
}

func dispatchSeedEvents(ctx context.Context, cfg *config.RegistryCredentialsConfig, repo repositoryservice.Service, log logrus.FieldLogger) func(uuid.UUID) {
	GinkgoHelper()
	ctrl := gomock.NewController(GinkgoT())
	provider := queues.NewMockProvider(ctrl)
	main := queues.NewMockQueueConsumer(ctrl)
	labelSync := queues.NewMockQueueConsumer(ctrl)
	var dispatch queues.ConsumeHandler
	provider.EXPECT().NewQueueConsumer(ctx, consts.TaskQueue).Return(main, nil)
	main.EXPECT().Consume(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, handler queues.ConsumeHandler) error {
		dispatch = handler
		return nil
	})
	provider.EXPECT().NewQueueConsumer(ctx, consts.DeviceLabelSyncTaskQueue).Return(labelSync, nil)
	labelSync.EXPECT().Consume(ctx, gomock.Any()).Return(nil)
	Expect(tasks.LaunchConsumers(ctx, provider, tasks.TaskConsumer{
		RepositorySvc: repo, Cfg: &config.Config{RegistryCredentials: cfg}, EnrollmentRequestSvc: enrollmentrequestservice.NewMockService(ctrl),
	}, 1, 1)).To(Succeed())
	return func(orgID uuid.UUID) {
		GinkgoHelper()
		body, err := json.Marshal(newOrganizationCreatedEvent(orgID))
		Expect(err).NotTo(HaveOccurred())
		main.EXPECT().Complete(gomock.Any(), "test-entry", body, nil).Return(nil)
		Expect(dispatch(ctx, body, "test-entry", main, log)).To(Succeed())
	}
}
