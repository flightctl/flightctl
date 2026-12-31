package store_test

import (
	"context"
	"encoding/json"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instance/localprojection"
	"github.com/flightctl/flightctl/internal/instance/projection"
	"github.com/flightctl/flightctl/internal/store"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	organizationstore "github.com/flightctl/flightctl/internal/store/organization"
	"github.com/flightctl/flightctl/internal/util"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const (
	projectionCatalogName = "shared-catalog"
	projectionFleetName   = "edge-fleet"
	projectionRepoName    = "app-config"
)

func projectionGitConfigProvider(repository string) domain.ConfigProviderSpec {
	git := domain.GitConfigProviderSpec{Name: "app-config"}
	git.GitRef.Repository = repository
	git.GitRef.Path = "config"
	git.GitRef.TargetRevision = "main"
	provider := domain.ConfigProviderSpec{}
	_ = provider.FromGitConfigProviderSpec(git)
	return provider
}

func projectionCatalogSpec(displayName string) domain.CatalogItemSpec {
	category := domain.CatalogItemCategorySystem
	return domain.CatalogItemSpec{
		DisplayName:      lo.ToPtr(displayName),
		ShortDescription: lo.ToPtr("Bootc image"),
		Icon:             lo.ToPtr("https://catalog.example.com/icon.svg"),
		Provider:         lo.ToPtr("Red Hat"),
		Category:         &category,
		Type:             domain.CatalogItemTypeOS,
		Artifacts: []domain.CatalogItemArtifact{
			{Type: domain.CatalogItemArtifactTypeContainer, Uri: "registry.example.com/rhel9"},
		},
		Versions: []domain.CatalogItemVersion{
			{
				Version:    "9.4",
				Channels:   []string{"stable"},
				References: map[domain.CatalogItemArtifactType]string{domain.CatalogItemArtifactTypeContainer: "sha256:abc"},
			},
		},
	}
}

func projectionRepositorySpec(rawURL string) domain.RepositorySpec {
	spec := domain.RepositorySpec{}
	_ = spec.FromGitRepoSpec(domain.GitRepoSpec{
		Type: domain.GitRepoSpecTypeGit,
		Url:  rawURL,
		HttpConfig: &domain.HttpConfig{
			Username: lo.ToPtr("user"),
			Password: lo.ToPtr("secret-value"),
			Token:    lo.ToPtr("token-value"),
			TlsCrt:   lo.ToPtr("tls-certificate"),
			TlsKey:   lo.ToPtr("tls-private-key"),
		},
		SshConfig: &domain.SshConfig{
			SshPrivateKey:        lo.ToPtr("ssh-private-key"),
			PrivateKeyPassphrase: lo.ToPtr("passphrase"),
		},
	})
	return spec
}

var _ = Describe("Flattened device projection references", func() {
	var (
		log            *logrus.Logger
		ctx            context.Context
		orgID          uuid.UUID
		parentOrgID    uuid.UUID
		cfg            *config.Config
		dbName         string
		db             *gorm.DB
		deviceStore    devicestore.Store
		fleetStore     fleetstore.Store
		federatedStore *store.FederatedDeviceStore
		resolver       *localprojection.Store
		worker         *localprojection.Worker
	)

	createFleet := func(org uuid.UUID, templateVersion string) {
		annotations := map[string]string{}
		if templateVersion != "" {
			annotations[domain.FleetAnnotationTemplateVersion] = templateVersion
		}
		fleet := domain.Fleet{
			Metadata: domain.ObjectMeta{
				Name:        lo.ToPtr(projectionFleetName),
				Annotations: &annotations,
			},
			Spec: domain.FleetSpec{},
		}
		_, err := fleetStore.Create(ctx, org, &fleet)
		Expect(err).NotTo(HaveOccurred())
	}

	createCatalogItem := func(org uuid.UUID, displayName string) {
		catalog := model.Catalog{
			Resource: model.Resource{OrgID: org, Name: projectionCatalogName},
			Spec:     model.MakeJSONField(domain.CatalogSpec{DisplayName: lo.ToPtr("Shared catalog")}),
		}
		Expect(db.Create(&catalog).Error).To(Succeed())
		item := model.CatalogItem{
			OrgID:       org,
			CatalogName: projectionCatalogName,
			AppName:     "rhel-9-bootc",
			Spec:        model.MakeJSONField(projectionCatalogSpec(displayName)),
		}
		Expect(db.Create(&item).Error).To(Succeed())
	}

	createRepository := func(org uuid.UUID, rawURL string) {
		repository := model.Repository{
			Resource: model.Resource{OrgID: org, Name: projectionRepoName},
			Spec:     model.MakeJSONField(projectionRepositorySpec(rawURL)),
		}
		Expect(db.Create(&repository).Error).To(Succeed())
	}

	createDevice := func(org uuid.UUID, name string) {
		labels := map[string]string{"site": "factory-a"}
		device := testutil.ReturnTestDevice(org, name, util.SetResourceOwner(domain.FleetKind, projectionFleetName), lo.ToPtr("5"), &labels)
		device.Spec.Os = &domain.DeviceOsSpec{
			CatalogItemRef: &domain.CatalogItemRefSpec{
				Catalog: projectionCatalogName,
				Item:    "rhel-9-bootc",
				Version: "9.4",
				Channel: lo.ToPtr("stable"),
			},
		}
		device.Spec.Config = &[]domain.ConfigProviderSpec{projectionGitConfigProvider(projectionRepoName)}
		_, err := deviceStore.Create(ctx, org, &device, nil)
		Expect(err).NotTo(HaveOccurred())
	}

	decodeFleetRef := func(device *model.FederatedDevice) model.FederatedFleetRef {
		Expect(device.FleetRef).NotTo(BeNil())
		var ref model.FederatedFleetRef
		Expect(json.Unmarshal(device.FleetRef.Data, &ref)).To(Succeed())
		return ref
	}

	decodeCatalogRefs := func(device *model.FederatedDevice) []model.FederatedCatalogItemRef {
		if device.CatalogRefs == nil {
			return nil
		}
		var refs []model.FederatedCatalogItemRef
		Expect(json.Unmarshal(device.CatalogRefs.Data, &refs)).To(Succeed())
		return refs
	}

	decodeRepositoryRefs := func(device *model.FederatedDevice) []model.FederatedRepositoryRef {
		if device.RepositoryRefs == nil {
			return nil
		}
		var refs []model.FederatedRepositoryRef
		Expect(json.Unmarshal(device.RepositoryRefs.Data, &refs)).To(Succeed())
		return refs
	}

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())

		orgID = uuid.New()
		parentOrgID = uuid.New()
		orgStore := organizationstore.NewOrganizationStore(db)
		Expect(testutil.CreateTestOrganization(ctx, orgStore, orgID)).To(Succeed())
		Expect(testutil.CreateTestOrganization(ctx, orgStore, parentOrgID)).To(Succeed())

		deviceStore = devicestore.NewDeviceStore(db, log.WithField("pkg", "device-store"))
		fleetStore = fleetstore.NewFleetStore(db, log.WithField("pkg", "fleet-store"))
		federatedStore = store.NewFederatedDeviceStore(db, log.WithField("pkg", "federated-device-store"))
		ensureFederatedInventorySchema(ctx, db, cfg, log)
		resolver = localprojection.NewStore(db)
		worker, err = localprojection.NewWorker(resolver, federatedStore, localprojection.Config{}, log.WithField("pkg", "local-projection"))
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	It("should project allowlisted local fleet, catalog item, and sanitized repository records", func() {
		createFleet(orgID, "5")
		createCatalogItem(orgID, "Red Hat Enterprise Linux 9")
		createRepository(orgID, "https://user:secret-value@git.example.com/org/repo.git")
		createDevice(orgID, "device-fingerprint")

		result, err := worker.Project(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Projected).To(Equal(1))

		projected, err := federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).NotTo(HaveOccurred())
		Expect(projected.IsLocal).To(BeTrue())
		Expect(projected.SourceInstance).To(Equal(projection.LocalInstance))
		Expect(projected.SourceOrg).To(Equal(orgID.String()))

		Expect(decodeFleetRef(projected)).To(Equal(model.FederatedFleetRef{
			Name:            projectionFleetName,
			TemplateVersion: "5",
			SourceInstance:  projection.LocalInstance,
		}))
		Expect(decodeCatalogRefs(projected)).To(Equal([]model.FederatedCatalogItemRef{
			{
				Catalog:          projectionCatalogName,
				Item:             "rhel-9-bootc",
				Version:          "9.4",
				Channel:          "stable",
				DisplayName:      "Red Hat Enterprise Linux 9",
				ShortDescription: "Bootc image",
				Icon:             "https://catalog.example.com/icon.svg",
				Provider:         "Red Hat",
				Category:         "system",
				Type:             "os",
				ResolvedImage:    "registry.example.com/rhel9@sha256:abc",
			},
		}))
		Expect(decodeRepositoryRefs(projected)).To(Equal([]model.FederatedRepositoryRef{
			{Name: projectionRepoName, Type: "git", DisplayURL: "https://git.example.com/org/repo.git"},
		}))

		serialized, err := json.Marshal(projected)
		Expect(err).NotTo(HaveOccurred())
		for _, forbidden := range []string{
			"secret-value", "token-value", "tls-certificate", "tls-private-key",
			"ssh-private-key", "passphrase", "renderedConfig", "renderedApplications",
			`"password"`, `"token"`, `"spec"`,
		} {
			Expect(string(serialized)).NotTo(ContainSubstring(forbidden))
		}
	})

	It("should use the same builder for a child source and never resolve parent objects", func() {
		createFleet(parentOrgID, "PARENT-ONLY")
		createCatalogItem(parentOrgID, "PARENT-ONLY")
		createRepository(parentOrgID, "https://parent-only.example.com/repo.git")

		// The child has its own fleet and repository. Its catalog item is
		// missing, while a same-named parent catalog item exists.
		createFleet(orgID, "child-5")
		createRepository(orgID, "https://child.example.com/repo.git")
		createDevice(orgID, "child-device")

		device, err := resolver.GetDevice(ctx, orgID, "child-device")
		Expect(err).NotTo(HaveOccurred())
		projected, err := projection.NewBuilder().BuildDeviceWithReferences(ctx, device, projection.Source{
			Instance:     "child-1",
			Organization: "parent-org",
			IsLocal:      false,
		}, resolver)
		Expect(err).NotTo(HaveOccurred())
		Expect(projected.SourceInstance).To(Equal("child-1"))
		Expect(projected.IsLocal).To(BeFalse())
		Expect(decodeFleetRef(projected)).To(Equal(model.FederatedFleetRef{
			Name:            projectionFleetName,
			TemplateVersion: "child-5",
			SourceInstance:  "child-1",
		}))
		Expect(decodeCatalogRefs(projected)).To(BeEmpty())
		Expect(decodeRepositoryRefs(projected)).To(Equal([]model.FederatedRepositoryRef{
			{Name: projectionRepoName, Type: "git", DisplayURL: "https://child.example.com/repo.git"},
		}))

		serialized, err := json.Marshal(projected)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(serialized)).NotTo(ContainSubstring("PARENT-ONLY"))
		Expect(string(serialized)).NotTo(ContainSubstring("parent-only.example.com"))
	})

	It("should keep the last valid projection when credential material is refused", func() {
		createFleet(orgID, "5")
		createCatalogItem(orgID, "Red Hat Enterprise Linux 9")
		createRepository(orgID, "https://user:secret-value@git.example.com/org/repo.git")
		createDevice(orgID, "device-fingerprint")

		result, err := worker.Project(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Projected).To(Equal(1))

		good, err := federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).NotTo(HaveOccurred())
		goodRefs := string(good.RepositoryRefs.Data)
		Expect(goodRefs).To(ContainSubstring("https://git.example.com/org/repo.git"))

		// A direct attempt to store a credential-bearing record is refused and
		// leaves the last valid row untouched.
		bad := *good
		bad.RepositoryRefs = model.MakeJSONField(json.RawMessage(`[{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git","password":"secret-value"}]`))
		err = federatedStore.Upsert(ctx, &bad)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("forbidden field"))
		Expect(err.Error()).NotTo(ContainSubstring("secret-value"))

		afterRefusal, err := federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(afterRefusal.RepositoryRefs.Data)).To(Equal(goodRefs))
		Expect(string(afterRefusal.Status.Data)).To(Equal(string(good.Status.Data)))
		Expect(string(afterRefusal.RepositoryRefs.Data)).NotTo(ContainSubstring("secret-value"))
	})

	It("should leave the device visible and clear the unresolved state when the reference arrives", func() {
		createFleet(orgID, "5")
		createRepository(orgID, "https://git.example.com/org/repo.git")
		createDevice(orgID, "device-fingerprint")

		// The catalog item is missing, so only the catalog reference is
		// unresolved; the device itself must still be projected.
		result, err := worker.Project(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Projected).To(Equal(1))

		projected, err := federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).NotTo(HaveOccurred())
		Expect(decodeCatalogRefs(projected)).To(BeEmpty())
		Expect(decodeFleetRef(projected).Name).To(Equal(projectionFleetName))
		Expect(decodeRepositoryRefs(projected)).To(HaveLen(1))

		createCatalogItem(orgID, "Red Hat Enterprise Linux 9")
		_, _, _, err = deviceStore.Mutate(ctx, orgID, "device-fingerprint", nil, func(mutation *devicestore.DeviceMutation) error {
			labels := map[string]string{"site": "factory-b"}
			mutation.Device.Metadata.Labels = &labels
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		result, err = worker.Project(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Projected).To(Equal(1))

		projected, err = federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).NotTo(HaveOccurred())
		Expect(decodeCatalogRefs(projected)).To(HaveLen(1))
		Expect(decodeCatalogRefs(projected)[0].DisplayName).To(Equal("Red Hat Enterprise Linux 9"))
	})

	It("should keep the last valid projection when the builder refuses an unsanitizable URL", func() {
		createFleet(orgID, "5")
		createCatalogItem(orgID, "Red Hat Enterprise Linux 9")
		createRepository(orgID, "https://user:secret-value@git.example.com/org/repo.git")
		createDevice(orgID, "device-fingerprint")

		result, err := worker.Project(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.Projected).To(Equal(1))
		good, err := federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).NotTo(HaveOccurred())

		// The repository now has userinfo but no host, so it cannot be
		// sanitized into a safe display URL. The next projection must fail
		// without replacing the previous valid row.
		unsafeSpec := projectionRepositorySpec("https://user:secret-value@")
		specJSON, err := json.Marshal(unsafeSpec)
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Exec("UPDATE repositories SET spec = ?::jsonb WHERE org_id = ? AND name = ?",
			string(specJSON), orgID, projectionRepoName).Error).To(Succeed())

		_, _, _, err = deviceStore.Mutate(ctx, orgID, "device-fingerprint", nil, func(mutation *devicestore.DeviceMutation) error {
			labels := map[string]string{"site": "factory-c"}
			mutation.Device.Metadata.Labels = &labels
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		result, err = worker.Project(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).NotTo(ContainSubstring("secret-value"))
		Expect(result.Failed).To(Equal(1))

		afterRefusal, err := federatedStore.Get(ctx, orgID, "device-fingerprint")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(afterRefusal.RepositoryRefs.Data)).To(Equal(string(good.RepositoryRefs.Data)))
		Expect(afterRefusal.Labels).To(Equal(good.Labels))
	})
})
