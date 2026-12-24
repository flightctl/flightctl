package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"

	api "github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	firmwarepkg "github.com/flightctl/flightctl/internal/service/firmware"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	catalogservice "github.com/flightctl/flightctl/internal/service/updatercatalog"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	catalogstore "github.com/flightctl/flightctl/internal/store/updatercatalog"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/firmwarecatalog"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.uber.org/mock/gomock"
	"gorm.io/gorm"
)

// firmwareConfigSchema is a closed updater configuration schema for the
// test-only release served by firmwareDescriptors.
const firmwareConfigSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "intent": {"type": "object", "additionalProperties": false, "properties": {
      "profile": {"type": "string"},
      "components": {"type": "array", "items": {"type": "object", "additionalProperties": false, "properties": {
        "name": {"type": "string"},
        "artifactDigest": {"type": "string"},
        "version": {"type": "object", "additionalProperties": false, "properties": {
          "exact": {"type": "string"}, "minimum": {"type": "string"}, "maximum": {"type": "string"}, "latest": {"type": "boolean"}
        }}
      }}},
      "overlays": {"type": "array", "items": {"type": "object", "additionalProperties": false, "properties": {
        "name": {"type": "string"},
        "compatibleFirmware": {"type": "array", "items": {"type": "object", "additionalProperties": false, "properties": {
          "component": {"type": "string"}, "exact": {"type": "string"}, "minimum": {"type": "string"}, "maximum": {"type": "string"}
        }}}
      }}}
    }},
    "resources": {"type": "array", "items": {"type": "object", "additionalProperties": false,
      "required": ["component", "targetGuid"],
      "properties": {"component": {"type": "string", "minLength": 1}, "targetGuid": {"type": "string", "format": "uuid"}}}},
    "releases": {"type": "array", "items": {"type": "object", "additionalProperties": false,
      "properties": {"artifact": {"type": "object", "additionalProperties": false,
        "properties": {"source": {"$ref": "#/$defs/source"}}}}}},
    "overlays": {"type": "array", "items": {"type": "object", "additionalProperties": false,
      "properties": {"artifact": {"type": "object", "additionalProperties": false,
        "properties": {"authentication": {"type": "object", "additionalProperties": false,
          "properties": {"signature": {"type": "object", "additionalProperties": false,
            "properties": {"source": {"$ref": "#/$defs/source"}}}}}}}}}}
  },
  "$defs": {"source": {"type": "object", "additionalProperties": false, "properties": {"repository": {"type": "string", "minLength": 1}}}}
}`

const firmwareJSON = `{
  "updater": {"name": "nvidia-orin", "version": "0.1.0", "config": {
    "resources": [{"component": "system", "targetGuid": "00000000-0000-4000-8000-000000000001"},
                  {"component": "camera", "targetGuid": "00000000-0000-4000-8000-000000000002"}],
    "releases": [{"artifact": {"source": {"repository": "firmware-artifacts"}}}],
    "overlays": [{"artifact": {"authentication": {"signature": {"source": {"repository": "firmware-signatures"}}}}}]
  }}
}`

// firmwareDescriptors is a test stub of the approved descriptor provider that
// serves one release and counts its lookups.
type firmwareDescriptors struct {
	lookups atomic.Int32
	fixture firmwarepkg.ApprovedDescriptorProvider
}

func (p *firmwareDescriptors) LookupRelease(ctx context.Context, name, version string) (*firmwarepkg.ApprovedDescriptor, error) {
	p.lookups.Add(1)
	if p.fixture != nil {
		return p.fixture.LookupRelease(ctx, name, version)
	}
	if name != "nvidia-orin" || version != "0.1.0" {
		return nil, nil
	}
	return &firmwarepkg.ApprovedDescriptor{
		Name: name, Version: version, Approved: true,
		ConfigSchema: json.RawMessage(firmwareConfigSchema),
		ReferencePaths: []firmwarepkg.FirmwareReferencePath{
			{Path: "releases[].artifact.source.repository", Kind: firmwarepkg.FirmwareReferenceArtifact},
			{Path: "overlays[].artifact.authentication.signature.source.repository", Kind: firmwarepkg.FirmwareReferenceSignature},
		},
		GUIDPaths:        []string{"resources[].targetGuid"},
		TemplatablePaths: []string{"resources[].targetGuid", "releases[].artifact.source.repository", "overlays[].artifact.authentication.signature.source.repository"},
	}, nil
}

func (p *firmwareDescriptors) LookupSchemaByDigest(context.Context, string, string) (*firmwarepkg.RetainedSchemaEvidence, error) {
	return nil, errors.New("retained schema evidence is not used by admission")
}

var _ = Describe("Firmware admission at the write boundary", func() {
	var (
		suite       *ServiceTestSuite
		ctx         context.Context
		orgId       uuid.UUID
		otherOrgId  uuid.UUID
		descriptors *firmwareDescriptors
		devStore    *devicestore.DeviceStore
		fleetStore  *fleetstore.FleetStore
		deviceSvc   deviceservice.Service
		fleetSvc    fleetservice.Service
	)

	createHTTPRepository := func(org uuid.UUID, name string) {
		var spec api.RepositorySpec
		Expect(spec.FromHttpRepoSpec(api.HttpRepoSpec{Type: api.HttpRepoSpecTypeHttp, Url: "https://artifacts.example.com/" + name})).To(Succeed())
		_, status := suite.Repository.CreateRepository(ctx, org, api.Repository{
			ApiVersion: "v1beta1", Kind: api.RepositoryKind,
			Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
			Spec:     spec,
		})
		Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
	}

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
		ctx = suite.Ctx
		orgId = suite.OrgID
		otherOrgId = uuid.New()
		Expect(testutil.CreateTestOrganization(ctx, suite.OrganizationStore, otherOrgId)).To(Succeed())
		createHTTPRepository(orgId, "firmware-artifacts")
		createHTTPRepository(orgId, "firmware-signatures")
		createHTTPRepository(orgId, "config-http")
		createHTTPRepository(otherOrgId, "other-signatures")

		descriptors = &firmwareDescriptors{}
		devStore = devicestore.NewDeviceStore(suite.DB, suite.Log.WithField("pkg", "device-store"))
		fleetStore = fleetstore.NewFleetStore(suite.DB, suite.Log.WithField("pkg", "fleet-store"))
		ctrl := gomock.NewController(GinkgoT())
		producer := queues.NewMockQueueProducer(ctrl)
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		eventsSvc := events.NewServiceHandler(suite.EventStore, worker_client.NewWorkerClient(producer, suite.Log), suite.Log)
		deviceSvc = deviceservice.NewDeviceServiceHandler(devStore, nil, fleetStore, eventsSvc, nil, "", suite.Log,
			deviceservice.WithApprovedDescriptorProvider(descriptors), deviceservice.WithRepositoryService(suite.Repository))
		fleetSvc = fleetservice.NewServiceHandler(fleetStore, nil, eventsSvc, suite.Log,
			fleetservice.WithApprovedDescriptorProvider(descriptors), fleetservice.WithRepositoryService(suite.Repository))
	})

	AfterEach(func() {
		suite.Teardown()
	})

	firmware := func() *api.FirmwareSpec {
		var spec api.FirmwareSpec
		Expect(json.Unmarshal([]byte(firmwareJSON), &spec)).To(Succeed())
		return &spec
	}
	firmwareConfig := func(spec *api.FirmwareSpec, path ...any) map[string]any {
		var current any = spec.Updater.Config
		for _, step := range path {
			switch s := step.(type) {
			case string:
				current = current.(map[string]any)[s]
			case int:
				current = current.([]any)[s]
			}
		}
		return current.(map[string]any)
	}
	deviceSpec := func(fw *api.FirmwareSpec) *api.DeviceSpec {
		var config []api.ConfigProviderSpec
		Expect(json.Unmarshal([]byte(`[{"name": "git", "gitRef": {"repository": "firmware-artifacts", "targetRevision": "main", "path": "/etc"}},
			{"name": "http", "httpRef": {"repository": "config-http", "filePath": "/etc/http.conf"}}]`), &config)).To(Succeed())
		return &api.DeviceSpec{Config: &config, Firmware: fw}
	}
	newDevice := func(name string, spec *api.DeviceSpec) api.Device {
		return api.Device{ApiVersion: "v1beta1", Kind: api.DeviceKind, Metadata: api.ObjectMeta{Name: lo.ToPtr(name)}, Spec: spec}
	}
	newFleet := func(name string, fw *api.FirmwareSpec) api.Fleet {
		fleet := api.Fleet{
			ApiVersion: "v1beta1", Kind: api.FleetKind,
			Metadata: api.ObjectMeta{Name: lo.ToPtr(name)},
			Spec:     api.FleetSpec{Selector: &api.LabelSelector{MatchLabels: &map[string]string{"site": "lab"}}},
		}
		fleet.Spec.Template.Spec = api.DeviceSpec{Firmware: fw}
		return fleet
	}
	It("When the synthetic Orin release is approved it should round-trip bounded intent and reject malformed candidates", func() {
		const root = "../../../updaters/nvidia"
		config, err := firmwarecatalog.NewOrin(os.DirFS(root + "/schemas/v1"))
		Expect(err).NotTo(HaveOccurred())
		st, err := catalogstore.NewStore(suite.DB)
		Expect(err).NotTo(HaveOccurred())
		provider, err := catalogservice.NewService(st)
		Expect(err).NotTo(HaveOccurred())
		_, err = provider.Activate(ctx, config)
		Expect(err).NotTo(HaveOccurred())
		descriptors.fixture = provider

		raw, err := os.ReadFile(root + "/testdata/prepare.json")
		Expect(err).NotTo(HaveOccurred())
		var fixture struct {
			Config map[string]any
		}
		Expect(json.Unmarshal(raw, &fixture)).To(Succeed())
		release := config.Releases[0]
		firmware := api.FirmwareSpec{Updater: api.FirmwareUpdaterSpec{Name: release.Name, Version: release.Version, Config: fixture.Config}}
		component := firmwareConfig(&firmware, "intent", "components", 0)
		component["version"] = map[string]any{"exact": "36.4.10"}
		component["artifactDigest"] = "sha256:" + strings.Repeat("a", 64)
		firmwareConfig(&firmware, "intent")["overlays"] = []any{map[string]any{
			"name": "carrier", "compatibleFirmware": []any{map[string]any{"component": "system", "exact": "36.4.10"}},
		}}
		firmware.Updater.Config["overlays"] = []any{map[string]any{"name": "carrier", "capsuleRef": "system"}}
		firmwareConfig(&firmware, "releases", 1)["includedOverlays"] = []any{map[string]any{"name": "carrier", "digest": "sha256:" + strings.Repeat("d", 64)}}

		_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("orin-selection", deviceSpec(&firmware)))
		Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
		device, err := devStore.Get(ctx, orgId, "orin-selection")
		Expect(err).NotTo(HaveOccurred())
		Expect(device.Spec.Firmware).To(Equal(&firmware))
		status = deviceSvc.UpdateRenderedDevice(ctx, orgId, "orin-selection", "[]", "[]", "orin-fixture", "", "", nil, false, nil)
		Expect(deviceservice.IsFirmwareHold(status)).To(BeTrue(), status.Message)

		_, status = fleetSvc.CreateFleet(ctx, orgId, newFleet("orin-selection", &firmware))
		Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
		fleet, err := fleetStore.Get(ctx, orgId, "orin-selection")
		Expect(err).NotTo(HaveOccurred())
		Expect(fleet.Spec.Template.Spec.Firmware).To(Equal(&firmware))

		resource := firmwareConfig(&firmware, "resources", 0)
		literalGUID := resource["targetGuid"]
		resource["targetGuid"] = "{{ .metadata.labels.guid }}"
		_, status = fleetSvc.CreateFleet(ctx, orgId, newFleet("orin-templated", &firmware))
		Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
		templated, err := fleetStore.Get(ctx, orgId, "orin-templated")
		Expect(err).NotTo(HaveOccurred())
		Expect(templated.Spec.Template.Spec.Firmware).To(Equal(&firmware))
		resource["targetGuid"] = literalGUID

		candidate := firmwareConfig(&firmware, "releases", 0)
		artifact := firmwareConfig(&firmware, "releases", 0, "artifact")
		for _, invalid := range []struct {
			target     map[string]any
			key, value string
		}{
			{candidate, "versionFormat", "semver"},
			{artifact, "digest", "sha256:invalid"},
			{component, "artifactDigest", "sha256:invalid"},
			{firmwareConfig(&firmware, "intent", "components", 0, "version"), "exact", "invalid"},
			{resource, "targetGuid", "invalid-guid"},
			{candidate, "unsupportedField", "unexpected"},
		} {
			old, present := invalid.target[invalid.key]
			invalid.target[invalid.key] = invalid.value
			_, status = deviceSvc.CreateDevice(ctx, orgId, newDevice("bad-orin-selection", deviceSpec(&firmware)))
			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), status.Message)
			Expect(status.Message).To(ContainSubstring(invalid.key))
			if present {
				invalid.target[invalid.key] = old
			} else {
				delete(invalid.target, invalid.key)
			}
		}

	})
	deviceRefs := func(name string) []string {
		repos, err := devStore.GetRepositoryRefs(ctx, orgId, name)
		Expect(err).ToNot(HaveOccurred())
		names := lo.Map(repos.Items, func(r api.Repository, _ int) string { return lo.FromPtr(r.Metadata.Name) })
		slices.Sort(names)
		return names
	}
	fleetRefs := func(name string) []string {
		repos, err := fleetStore.GetRepositoryRefs(ctx, orgId, name)
		Expect(err).ToNot(HaveOccurred())
		return lo.Map(repos.Items, func(r api.Repository, _ int) string { return lo.FromPtr(r.Metadata.Name) })
	}
	repositoryRowExists := func(org uuid.UUID, name string) bool {
		var count int64
		Expect(suite.DB.WithContext(ctx).Table("repositories").Where("org_id = ? AND name = ?", org, name).Count(&count).Error).To(Succeed())
		return count > 0
	}
	storedDevice := func(name string) *api.Device {
		device, err := devStore.Get(ctx, orgId, name)
		Expect(err).ToNot(HaveOccurred())
		return device
	}
	failDeviceRefWrites := func(message string) *atomic.Int32 {
		var calls atomic.Int32
		callbackName := "test:fail-device-repos"
		Expect(suite.DB.Callback().Create().Before("gorm:create").Register(callbackName, func(tx *gorm.DB) {
			if tx.Statement.Table == "device_repos" {
				calls.Add(1)
				// AddError records the injected failure on the statement; its return repeats that error.
				_ = tx.AddError(errors.New(message))
			}
		})).To(Succeed())
		DeferCleanup(func() {
			Expect(suite.DB.Callback().Create().Remove(callbackName)).To(Succeed())
		})
		return &calls
	}
	completeSet := []string{"config-http", "firmware-artifacts", "firmware-signatures"}

	Context("device writes", func() {
		It("When a device with valid firmware is created it should store the device and its complete reference set", func() {
			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(firmware())))

			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			Expect(deviceRefs("device-1")).To(Equal(completeSet))
			Expect(lo.FromPtr(storedDevice("device-1").Metadata.Generation)).To(Equal(int64(1)))
			Expect(descriptors.lookups.Load()).To(Equal(int32(1)))
		})

		It("When the firmware references a repository of another organization it should store nothing", func() {
			fw := firmware()
			firmwareConfig(fw, "overlays", 0, "artifact", "authentication", "signature", "source")["repository"] = "other-signatures"

			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(fw)))

			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), status.Message)
			Expect(status.Message).To(ContainSubstring("spec.firmware.updater.config.overlays[0].artifact.authentication.signature.source.repository"))
			Expect(status.Message).To(ContainSubstring("repository not found"))
			_, err := devStore.Get(ctx, orgId, "device-1")
			Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
			Expect(repositoryRowExists(orgId, "other-signatures")).To(BeFalse())
		})

		It("When writing the references of a new device fails it should not create the device", func() {
			calls := failDeviceRefWrites("injected join table failure")

			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(firmware())))

			Expect(status.Code).To(Equal(int32(http.StatusInternalServerError)), status.Message)
			Expect(calls.Load()).To(Equal(int32(1)))
			_, err := devStore.Get(ctx, orgId, "device-1")
			Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
		})

		It("When writing the references of a replacement fails it should keep the device and its references", func() {
			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(firmware())))
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			before := storedDevice("device-1")
			calls := failDeviceRefWrites("injected join table failure")
			fw := firmware()
			fw.Updater.Config["overlays"] = []any{}

			_, status = deviceSvc.ReplaceDevice(ctx, orgId, "device-1", newDevice("device-1", deviceSpec(fw)), nil, true, true)

			Expect(status.Code).To(Equal(int32(http.StatusInternalServerError)), status.Message)
			Expect(calls.Load()).To(BeNumerically(">=", 1))
			after := storedDevice("device-1")
			Expect(after.Spec).To(Equal(before.Spec))
			Expect(after.Metadata.Generation).To(Equal(before.Metadata.Generation))
			Expect(after.Metadata.ResourceVersion).To(Equal(before.Metadata.ResourceVersion))
			Expect(deviceRefs("device-1")).To(Equal(completeSet))
		})

		It("When writing the references of a new device deadlocks it should roll back once without retrying", func() {
			calls := failDeviceRefWrites("ERROR: deadlock detected (SQLSTATE 40P01)")

			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(firmware())))

			Expect(status.Code).To(Equal(int32(http.StatusInternalServerError)), status.Message)
			Expect(calls.Load()).To(Equal(int32(1)))
			_, err := devStore.Get(ctx, orgId, "device-1")
			Expect(err).To(MatchError(flterrors.ErrResourceNotFound))
		})

		It("When a replacement changes the firmware it should store the spec and references together and reject an invalid replacement without changes", func() {
			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(firmware())))
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)

			fw := firmware()
			fw.Updater.Config["overlays"] = []any{}
			_, status = deviceSvc.ReplaceDevice(ctx, orgId, "device-1", newDevice("device-1", deviceSpec(fw)), nil, true, true)
			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			Expect(deviceRefs("device-1")).To(Equal([]string{"config-http", "firmware-artifacts"}))
			replaced := storedDevice("device-1")
			Expect(lo.FromPtr(replaced.Metadata.Generation)).To(Equal(int64(2)))

			unauthorized := firmware()
			unauthorized.Updater.Version = "0.2.0"
			_, status = deviceSvc.ReplaceDevice(ctx, orgId, "device-1", newDevice("device-1", deviceSpec(unauthorized)), nil, true, true)
			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), status.Message)
			after := storedDevice("device-1")
			Expect(after.Spec).To(Equal(replaced.Spec))
			Expect(after.Metadata.Generation).To(Equal(replaced.Metadata.Generation))
			Expect(after.Metadata.ResourceVersion).To(Equal(replaced.Metadata.ResourceVersion))
			Expect(deviceRefs("device-1")).To(Equal([]string{"config-http", "firmware-artifacts"}))
		})

		It("When firmware appears during a Device PUT it should reject omission on retry and retain the concurrent state", func() {
			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(nil)))
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			concurrent := devicestore.NewDeviceStore(suite.DB, suite.Log)
			var changed atomic.Bool
			devStore.SetIntegrationTestCreateOrUpdateCallback(func() {
				if !changed.CompareAndSwap(false, true) {
					return
				}
				_, _, _, err := concurrent.Mutate(ctx, orgId, "device-1", nil, func(m *devicestore.DeviceMutation) error {
					m.Device.Spec.Firmware = firmware()
					refs := []string{"config-http", "firmware-artifacts", "firmware-signatures"}
					m.RepositoryRefs = &refs
					return nil
				})
				Expect(err).ToNot(HaveOccurred())
			})
			DeferCleanup(func() { devStore.SetIntegrationTestCreateOrUpdateCallback(func() {}) })
			_, status = deviceSvc.ReplaceDevice(ctx, orgId, "device-1", newDevice("device-1", deviceSpec(nil)), nil, true, true)
			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), status.Message)
			Expect(status.Message).To(ContainSubstring("JSON Patch remove"))
			Expect(changed.Load()).To(BeTrue())
			Expect(storedDevice("device-1").Spec.Firmware).To(Equal(firmware()))
			Expect(deviceRefs("device-1")).To(Equal([]string{"config-http", "firmware-artifacts", "firmware-signatures"}))
		})

		It("When firmware appears during a Fleet PUT it should reject omission on retry and retain the concurrent state", func() {
			_, status := fleetSvc.CreateFleet(ctx, orgId, newFleet("fleet-1", nil))
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			concurrent := fleetstore.NewFleetStore(suite.DB, suite.Log)
			var changed atomic.Bool
			Expect(suite.DB.Callback().Update().Before("gorm:update").Register("test:concurrent-fleet-firmware", func(tx *gorm.DB) {
				if tx.Statement.Table != "fleets" || !changed.CompareAndSwap(false, true) {
					return
				}
				_, _, _, err := concurrent.Mutate(ctx, orgId, "fleet-1", nil, func(m *fleetstore.FleetMutation) error {
					m.Fleet.Spec.Template.Spec.Firmware = firmware()
					return nil
				})
				Expect(err).ToNot(HaveOccurred())
			})).To(Succeed())
			DeferCleanup(func() { Expect(suite.DB.Callback().Update().Remove("test:concurrent-fleet-firmware")).To(Succeed()) })
			_, status = fleetSvc.ReplaceFleet(ctx, orgId, "fleet-1", newFleet("fleet-1", nil), true)
			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), status.Message)
			Expect(status.Message).To(ContainSubstring("JSON Patch remove"))
			Expect(changed.Load()).To(BeTrue())
			current, err := fleetStore.Get(ctx, orgId, "fleet-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(current.Spec.Template.Spec.Firmware).To(Equal(firmware()))
		})

		It("When a replacement omits the firmware it should reject it and leave generation and references unchanged", func() {
			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(firmware())))
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			created := storedDevice("device-1")

			_, status = deviceSvc.ReplaceDevice(ctx, orgId, "device-1", newDevice("device-1", deviceSpec(nil)), nil, true, true)

			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), status.Message)
			Expect(status.Message).To(ContainSubstring("JSON Patch remove"))
			after := storedDevice("device-1")
			Expect(after.Spec.Firmware).To(Equal(created.Spec.Firmware))
			Expect(after.Metadata.Generation).To(Equal(created.Metadata.Generation))
			Expect(deviceRefs("device-1")).To(Equal(completeSet))
			Expect(descriptors.lookups.Load()).To(Equal(int32(1)))
		})

		It("When a patch removes the firmware it should withdraw it and keep the shared configuration reference", func() {
			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(firmware())))
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)

			_, status = deviceSvc.PatchDevice(ctx, orgId, "device-1", api.PatchRequest{{Op: "remove", Path: "/spec/firmware"}}, true, true)

			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			Expect(storedDevice("device-1").Spec.Firmware).To(BeNil())
			Expect(deviceRefs("device-1")).To(Equal([]string{"config-http", "firmware-artifacts"}))
		})

		It("When the device changes between validation and persistence it should validate the fresh device again", func() {
			_, status := deviceSvc.CreateDevice(ctx, orgId, newDevice("device-1", deviceSpec(nil)))
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			concurrentStore := devicestore.NewDeviceStore(suite.DB, suite.Log)
			var interleaved atomic.Bool
			devStore.SetIntegrationTestCreateOrUpdateCallback(func() {
				if interleaved.CompareAndSwap(false, true) {
					Expect(concurrentStore.UpdateAnnotations(ctx, orgId, "device-1", map[string]string{"concurrent": "write"}, nil)).To(Succeed())
				}
			})
			DeferCleanup(func() { devStore.SetIntegrationTestCreateOrUpdateCallback(func() {}) })

			fwValue := map[string]any{}
			Expect(json.Unmarshal([]byte(firmwareJSON), &fwValue)).To(Succeed())
			_, status = deviceSvc.PatchDevice(ctx, orgId, "device-1", api.PatchRequest{{Op: "add", Path: "/spec/firmware", Value: fwValue}}, true, true)

			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			// The early check, the first attempt and the attempt after the conflict.
			Expect(descriptors.lookups.Load()).To(Equal(int32(3)))
			after := storedDevice("device-1")
			Expect(after.Spec.Firmware).ToNot(BeNil())
			Expect(lo.FromPtr(after.Metadata.Annotations)).To(HaveKeyWithValue("concurrent", "write"))
			Expect(deviceRefs("device-1")).To(Equal(completeSet))
		})
	})

	Context("fleet writes", func() {
		It("When a fleet with literal firmware is created it should validate it now and leave fleet references to fleet validation", func() {
			_, status := fleetSvc.CreateFleet(ctx, orgId, newFleet("fleet-1", firmware()))

			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			Expect(descriptors.lookups.Load()).To(Equal(int32(1)))
			Expect(fleetRefs("fleet-1")).To(BeEmpty())
		})

		It("When a fleet with a templated updater identity is created it should store it without release lookups", func() {
			fw := firmware()
			fw.Updater.Version = "{{ .metadata.labels.updaterVersion }}"

			_, status := fleetSvc.CreateFleet(ctx, orgId, newFleet("fleet-1", fw))

			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			Expect(descriptors.lookups.Load()).To(BeZero())
		})

		It("When a fleet replacement has a missing literal repository beside a templated value it should leave the fleet unchanged", func() {
			_, status := fleetSvc.CreateFleet(ctx, orgId, newFleet("fleet-1", nil))
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
			before, err := fleetStore.Get(ctx, orgId, "fleet-1")
			Expect(err).ToNot(HaveOccurred())
			fw := firmware()
			firmwareConfig(fw, "resources", 0)["targetGuid"] = "{{ .metadata.labels.guid }}"
			firmwareConfig(fw, "releases", 0, "artifact", "source")["repository"] = "missing-artifacts"

			_, status = fleetSvc.ReplaceFleet(ctx, orgId, "fleet-1", newFleet("fleet-1", fw), true)

			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), status.Message)
			Expect(status.Message).To(ContainSubstring("releases[0].artifact.source.repository"))
			after, err := fleetStore.Get(ctx, orgId, "fleet-1")
			Expect(err).ToNot(HaveOccurred())
			Expect(after.Spec).To(Equal(before.Spec))
			Expect(after.Metadata.Generation).To(Equal(before.Metadata.Generation))
			Expect(repositoryRowExists(orgId, "missing-artifacts")).To(BeFalse())
		})
	})

})
