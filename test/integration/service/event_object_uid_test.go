package service_test

import (
	"net/http"

	"github.com/flightctl/flightctl/internal/domain"
	policyservice "github.com/flightctl/flightctl/internal/service/enrollmentapprovalpolicy"
	"github.com/flightctl/flightctl/internal/service/events"
	resourcesyncservice "github.com/flightctl/flightctl/internal/service/resourcesync"
	templateversionservice "github.com/flightctl/flightctl/internal/service/templateversion"
	"github.com/flightctl/flightctl/internal/store"
	policystore "github.com/flightctl/flightctl/internal/store/enrollmentapprovalpolicy"
	"github.com/flightctl/flightctl/internal/store/model"
	resourcesyncstore "github.com/flightctl/flightctl/internal/store/resourcesync"
	templateversionstore "github.com/flightctl/flightctl/internal/store/templateversion"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Object of an event", func() {
	var suite *ServiceTestSuite

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
		DeferCleanup(suite.Teardown)
	})

	const name = "doomed"
	resource := func() model.Resource {
		return model.Resource{OrgID: suite.OrgID, Name: name, ResourceVersion: lo.ToPtr(int64(1)), Generation: lo.ToPtr(int64(1))}
	}
	eventsOf := func(kind string, reason domain.EventReason) []domain.Event {
		GinkgoHelper()
		list, err := suite.EventStore.List(suite.Ctx, suite.OrgID, store.ListParams{Limit: 1000})
		Expect(err).NotTo(HaveOccurred())
		return lo.Filter(list.Items, func(event domain.Event, _ int) bool {
			return event.InvolvedObject.Kind == kind && event.Reason == reason
		})
	}

	DescribeTable("When an object is deleted it should record its UID", func(kind, table string, object func() any, remove func() domain.Status) {
		Expect(suite.DB.Create(object()).Error).To(Succeed())
		var uid string
		Expect(suite.DB.Raw("SELECT uid FROM "+table+" WHERE org_id = ? AND name = ?", suite.OrgID, name).Scan(&uid).Error).To(Succeed())
		Expect(uid).NotTo(BeEmpty())

		status := remove()
		Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)

		deletions := eventsOf(kind, domain.EventReasonResourceDeleted)
		Expect(deletions).To(HaveLen(1))
		Expect(deletions[0].InvolvedObject).To(Equal(domain.ObjectReference{Kind: kind, Name: name, Uid: &uid}))
	},
		Entry("of a fleet", domain.FleetKind, "fleets",
			func() any { return &model.Fleet{Resource: resource(), Spec: model.MakeJSONField(domain.FleetSpec{})} },
			func() domain.Status { return suite.Fleet.DeleteFleet(suite.Ctx, suite.OrgID, name, false) }),
		Entry("of a device", domain.DeviceKind, "devices",
			func() any { return &model.Device{Resource: resource(), Spec: model.MakeJSONField(domain.DeviceSpec{})} },
			func() domain.Status { return suite.Device.DeleteDevice(suite.Ctx, suite.OrgID, name) }),
		Entry("of a repository", domain.RepositoryKind, "repositories",
			func() any {
				return &model.Repository{Resource: resource(), Spec: model.MakeJSONField(domain.RepositorySpec{})}
			},
			func() domain.Status { return suite.Repository.DeleteRepository(suite.Ctx, suite.OrgID, name) }),
		Entry("of a catalog", domain.CatalogKind, "catalogs",
			func() any {
				return &model.Catalog{Resource: resource(), Spec: model.MakeJSONField(domain.CatalogSpec{})}
			},
			func() domain.Status { return suite.Catalog.DeleteCatalog(suite.Ctx, suite.OrgID, name, false) }),
		Entry("of an authentication provider", domain.AuthProviderKind, "auth_providers",
			func() any {
				return &model.AuthProvider{Resource: resource(), Spec: model.MakeJSONField(domain.AuthProviderSpec{})}
			},
			func() domain.Status { return suite.AuthProvider.DeleteAuthProvider(suite.Ctx, suite.OrgID, name) }),
		Entry("of a certificate signing request", domain.CertificateSigningRequestKind, "certificate_signing_requests",
			func() any {
				return &model.CertificateSigningRequest{Resource: resource(), Spec: model.MakeJSONField(domain.CertificateSigningRequestSpec{})}
			},
			func() domain.Status {
				return suite.CertificateSigningRequest.DeleteCertificateSigningRequest(suite.Ctx, suite.OrgID, name)
			}),
		Entry("of an enrollment request", domain.EnrollmentRequestKind, "enrollment_requests",
			func() any {
				return &model.EnrollmentRequest{Resource: resource(), Spec: model.MakeJSONField(domain.EnrollmentRequestSpec{})}
			},
			func() domain.Status {
				return suite.EnrollmentRequest.DeleteEnrollmentRequest(suite.Ctx, suite.OrgID, name)
			}),
		Entry("of an enrollment hook policy", domain.EnrollmentHookPolicyKind, "enrollment_hook_policies",
			func() any {
				return &model.EnrollmentHookPolicy{Resource: resource(), Spec: model.MakeJSONField(domain.EnrollmentHookPolicySpec{})}
			},
			func() domain.Status {
				return suite.EnrollmentHookPolicy.DeleteEnrollmentHookPolicy(suite.Ctx, suite.OrgID, name)
			}),
		Entry("of an enrollment approval policy", domain.EnrollmentApprovalPolicyKind, "enrollment_approval_policies",
			func() any {
				credential := &model.CertificateSigningRequest{Resource: resource(), Spec: model.MakeJSONField(domain.CertificateSigningRequestSpec{})}
				credential.Name = "credential"
				Expect(suite.DB.Create(credential).Error).To(Succeed())
				return &model.EnrollmentApprovalPolicy{Resource: resource(), CertificateName: "credential",
					Spec: model.MakeJSONField(domain.EnrollmentApprovalPolicySpec{CertificateName: "credential"})}
			},
			func() domain.Status {
				validator, err := policyservice.NewCELExpressionValidator()
				Expect(err).NotTo(HaveOccurred())
				policyStore, err := policystore.NewStore(suite.DB, suite.Log)
				Expect(err).NotTo(HaveOccurred())
				policies, err := policyservice.NewServiceHandler(policyStore, validator, suite.cfg.CA.DeviceEnrollmentSignerName,
					events.NewServiceHandler(suite.EventStore, suite.workerClient, suite.Log), suite.Log)
				Expect(err).NotTo(HaveOccurred())
				return policies.DeleteEnrollmentApprovalPolicy(suite.Ctx, suite.OrgID, name)
			}),
		Entry("of a resource sync", domain.ResourceSyncKind, "resource_syncs",
			func() any {
				return &model.ResourceSync{Resource: resource(), Spec: model.MakeJSONField(domain.ResourceSyncSpec{})}
			},
			func() domain.Status {
				return resourcesyncservice.NewServiceHandler(resourcesyncstore.NewResourceSyncStore(suite.DB, suite.Log), suite.Catalog, suite.Fleet,
					events.NewServiceHandler(suite.EventStore, suite.workerClient, suite.Log), suite.Log).DeleteResourceSync(suite.Ctx, suite.OrgID, name)
			}),
		Entry("of a template version", domain.TemplateVersionKind, "template_versions",
			func() any {
				fleet := &model.Fleet{Resource: resource(), Spec: model.MakeJSONField(domain.FleetSpec{})}
				Expect(suite.DB.Create(fleet).Error).To(Succeed())
				return &model.TemplateVersion{OrgID: suite.OrgID, Name: name, FleetName: name, FleetUID: &fleet.UID, ResourceVersion: lo.ToPtr(int64(1))}
			},
			func() domain.Status {
				return templateversionservice.NewServiceHandler(templateversionstore.NewTemplateVersionStore(suite.DB, suite.Log), suite.kvStore,
					events.NewServiceHandler(suite.EventStore, suite.workerClient, suite.Log), suite.Log).DeleteTemplateVersion(suite.Ctx, suite.OrgID, name, name)
			}),
	)

	It("When an object is created again it should tell the events of both apart", func() {
		fleet := domain.Fleet{Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)}}
		var uids []string
		for range 2 {
			created, status := suite.Fleet.CreateFleet(suite.Ctx, suite.OrgID, fleet)
			Expect(status.Code).To(BeEquivalentTo(http.StatusCreated), status.Message)
			uids = append(uids, lo.FromPtr(created.Metadata.Uid))
			status = suite.Fleet.DeleteFleet(suite.Ctx, suite.OrgID, name, false)
			Expect(status.Code).To(BeEquivalentTo(http.StatusOK), status.Message)
		}
		Expect(uids[0]).NotTo(Equal(uids[1]))
		for _, reason := range []domain.EventReason{domain.EventReasonResourceCreated, domain.EventReasonResourceDeleted} {
			Expect(lo.Map(eventsOf(domain.FleetKind, reason), func(event domain.Event, _ int) string {
				return lo.FromPtr(event.InvolvedObject.Uid)
			})).To(ConsistOf(uids))
		}
	})

	It("When an object cannot be created it should record no UID", func() {
		fleet := domain.Fleet{Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)}}
		_, status := suite.Fleet.CreateFleet(suite.Ctx, suite.OrgID, fleet)
		Expect(status.Code).To(BeEquivalentTo(http.StatusCreated), status.Message)
		_, status = suite.Fleet.CreateFleet(suite.Ctx, suite.OrgID, fleet)
		Expect(status.Code).To(BeEquivalentTo(http.StatusConflict), status.Message)

		failures := eventsOf(domain.FleetKind, domain.EventReasonResourceCreationFailed)
		Expect(failures).To(HaveLen(1))
		Expect(failures[0].InvolvedObject.Uid).To(BeNil())
	})
})
