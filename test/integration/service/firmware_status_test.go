package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"

	api "github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/service/firmware"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/worker_client"
	"github.com/flightctl/flightctl/pkg/queues"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"go.uber.org/mock/gomock"
)

const (
	observationSchemaDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	historicalSchemaDigest  = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	statusDigest            = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	attemptErasureMessage   = "status.firmware.attempt: cannot erase an outstanding attempt"
)

// retainedObservationSchema is a closed observation schema for the
// test-only retained evidence served by retainedFirmwareEvidence.
const retainedObservationSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "dmiVersion": {"type": "string"},
    "esrt": {"type": "object", "additionalProperties": false, "required": ["resourceGuid"],
      "properties": {"resourceGuid": {"type": "string", "format": "uuid"}, "lastAttemptStatus": {"type": "integer", "minimum": 0}}}
  }
}`

// retainedFirmwareEvidence is a test stub of the approved descriptor provider
// that serves the retained schema evidence of a current and a historical
// release and counts its lookups. Release lookups are counted too, so tests
// can check that status writes never ask for current authorization.
type retainedFirmwareEvidence struct {
	schemaLookups  atomic.Int32
	releaseLookups atomic.Int32
}

func (p *retainedFirmwareEvidence) LookupRelease(context.Context, string, string) (*firmware.ApprovedDescriptor, error) {
	p.releaseLookups.Add(1)
	return nil, errors.New("status writes must not look up current release authorization")
}

func (p *retainedFirmwareEvidence) LookupSchemaByDigest(_ context.Context, updater, schemaDigest string) (*firmware.RetainedSchemaEvidence, error) {
	p.schemaLookups.Add(1)
	if updater != "nvidia-orin" || (schemaDigest != observationSchemaDigest && schemaDigest != historicalSchemaDigest) {
		return nil, nil
	}
	// The current release defines maxArtifactBytes and operationTimeoutSeconds;
	// the older release that produced historical observations defines maxFmpItems.
	budgetKeys := []string{"maxArtifactBytes", "operationTimeoutSeconds"}
	if schemaDigest == historicalSchemaDigest {
		budgetKeys = []string{"maxFmpItems"}
	}
	return &firmware.RetainedSchemaEvidence{
		SchemaDigest:      schemaDigest,
		ObservationSchema: json.RawMessage(retainedObservationSchema),
		BudgetKeySet:      budgetKeys,
	}, nil
}

// firmwareStatusDocument returns a firmware status with an attempt in the
// given phase and an observation produced under the given schema digest.
func firmwareStatusDocument(attemptID string, phase api.FirmwareAttemptPhase, observationDigest string) map[string]any {
	document := `{
  "support": {"apiVersion": 1, "supported": true, "updaters": []},
  "attempt": {
    "id": "` + attemptID + `", "renderedVersion": "1", "specHash": "` + statusDigest + `", "retryGeneration": 0,
    "updater": {"name": "nvidia-orin", "version": "0.1.0", "buildDigest": "` + statusDigest + `", "protocol": 1,
      "schemaDigest": "` + observationSchemaDigest + `", "configDigest": "` + statusDigest + `"},
    "phase": "` + string(phase) + `", "startedAt": "2026-11-09T10:00:00Z", "updatedAt": "2026-11-09T10:05:00Z", "changed": false, "recovery": []
  },
  "components": [{
    "name": "system", "type": "firmware", "managed": true, "state": "Pending",
    "observation": {"backend": {"updater": "nvidia-orin", "schemaDigest": "` + observationDigest + `",
      "data": {"dmiVersion": "36.4.4", "esrt": {"resourceGuid": "00000000-0000-4000-8000-000000000001", "lastAttemptStatus": 0}}}},
    "observedAt": "2026-11-09T10:05:00Z", "bootID": "boot-1"
  }],
  "observedAt": "2026-11-09T10:05:00Z",
  "bootID": "boot-1"
}`
	var value map[string]any
	Expect(json.Unmarshal([]byte(document), &value)).To(Succeed())
	return value
}

func firmwareStatusOf(document map[string]any) *api.FirmwareStatus {
	raw, err := json.Marshal(document)
	Expect(err).ToNot(HaveOccurred())
	var status api.FirmwareStatus
	Expect(json.Unmarshal(raw, &status)).To(Succeed())
	return &status
}

var _ = Describe("Firmware status writes at the write boundary", func() {
	var (
		suite     *ServiceTestSuite
		ctx       context.Context
		orgId     uuid.UUID
		evidence  *retainedFirmwareEvidence
		devStore  *devicestore.DeviceStore
		deviceSvc deviceservice.Service
	)

	const deviceName = "device-1"

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
		ctx = suite.Ctx
		orgId = suite.OrgID
		evidence = &retainedFirmwareEvidence{}
		devStore = devicestore.NewDeviceStore(suite.DB, suite.Log.WithField("pkg", "device-store"))
		fleetStore := fleetstore.NewFleetStore(suite.DB, suite.Log.WithField("pkg", "fleet-store"))
		ctrl := gomock.NewController(GinkgoT())
		producer := queues.NewMockQueueProducer(ctrl)
		producer.EXPECT().Enqueue(gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
		eventsSvc := events.NewServiceHandler(suite.EventStore, worker_client.NewWorkerClient(producer, suite.Log), suite.Log)
		deviceSvc = deviceservice.NewDeviceServiceHandler(devStore, nil, fleetStore, eventsSvc, nil, "", suite.Log,
			deviceservice.WithApprovedDescriptorProvider(evidence), deviceservice.WithRepositoryService(suite.Repository))
		_, status := deviceSvc.CreateDevice(ctx, orgId, api.Device{
			ApiVersion: "v1beta1", Kind: api.DeviceKind,
			Metadata: api.ObjectMeta{Name: lo.ToPtr(deviceName)},
			Spec:     &api.DeviceSpec{},
		})
		Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
	})

	AfterEach(func() {
		suite.Teardown()
	})

	stored := func() *api.Device {
		device, err := devStore.Get(ctx, orgId, deviceName)
		Expect(err).ToNot(HaveOccurred())
		return device
	}
	statusWrite := func(firmware *api.FirmwareStatus, osImage string) api.Device {
		status := api.NewDeviceStatus()
		status.Firmware = firmware
		status.Os.Image = osImage
		return api.Device{ApiVersion: "v1beta1", Kind: api.DeviceKind, Metadata: api.ObjectMeta{Name: lo.ToPtr(deviceName)}, Status: &status}
	}
	// storeFirmwareStatus records a firmware status as an earlier write would
	// have left it.
	storeFirmwareStatus := func(firmware *api.FirmwareStatus) *api.Device {
		_, status := deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, statusWrite(firmware, "quay.io/example/os:1"), true)
		Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
		return stored()
	}
	// commitConcurrently makes the device store write the given firmware status
	// through a second store, once, between a write's load and its persistence.
	commitConcurrently := func(firmware *api.FirmwareStatus) *atomic.Bool {
		concurrentStore := devicestore.NewDeviceStore(suite.DB, suite.Log)
		var done atomic.Bool
		devStore.SetIntegrationTestCreateOrUpdateCallback(func() {
			if !done.CompareAndSwap(false, true) {
				return
			}
			current, err := concurrentStore.Get(ctx, orgId, deviceName)
			Expect(err).ToNot(HaveOccurred())
			current.Status.Firmware = firmware
			_, _, err = concurrentStore.UpdateStatus(ctx, orgId, current, nil)
			Expect(err).ToNot(HaveOccurred())
		})
		DeferCleanup(func() { devStore.SetIntegrationTestCreateOrUpdateCallback(func() {}) })
		return &done
	}

	Context("status writes on real Postgres", func() {
		It("When a valid firmware status is reported it should store it with every observation key", func() {
			after := storeFirmwareStatus(firmwareStatusOf(firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest)))

			Expect(after.Status.Firmware.Attempt.Id).To(Equal("attempt-1"))
			data := after.Status.Firmware.Components[0].Observation.Backend.Data
			Expect(data).To(HaveKeyWithValue("dmiVersion", "36.4.4"))
			Expect(data["esrt"]).To(HaveKeyWithValue("resourceGuid", "00000000-0000-4000-8000-000000000001"))
			Expect(evidence.schemaLookups.Load()).To(BeNumerically(">", 0))
			Expect(evidence.releaseLookups.Load()).To(BeZero())
		})

		It("When a historical observation is reported without an attempt it should accept it", func() {
			document := firmwareStatusDocument("unused", api.FirmwareAttemptPhaseStaging, historicalSchemaDigest)
			delete(document, "attempt")

			after := storeFirmwareStatus(firmwareStatusOf(document))

			Expect(after.Status.Firmware.Attempt).To(BeNil())
			Expect(after.Status.Firmware.Components[0].Observation.Backend.SchemaDigest).To(Equal(historicalSchemaDigest))
		})

		It("When a reported firmware status is invalid it should reject it and leave the status and resource version unchanged", func() {
			before := storeFirmwareStatus(firmwareStatusOf(firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest)))
			cases := map[string]func(document map[string]any){
				"status.firmware.components[0].observation.backend.data": func(document map[string]any) {
					document["components"].([]any)[0].(map[string]any)["observation"].(map[string]any)["backend"].(map[string]any)["data"].(map[string]any)["flashCount"] = 3
				},
				"status.firmware.components[0].observation.backend.schemaDigest": func(document map[string]any) {
					document["components"].([]any)[0].(map[string]any)["observation"].(map[string]any)["backend"].(map[string]any)["schemaDigest"] = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
				},
				"status.firmware.attempt.error.exceededBudget: Unsupported value": func(document map[string]any) {
					document["attempt"].(map[string]any)["error"] = map[string]any{"reason": "ResourceLimitExceeded", "message": "limit", "retryable": false, "exceededBudget": "maxCapsuleCount"}
				},
				"status.firmware.attempt.error.exceededBudget: Required value": func(document map[string]any) {
					document["attempt"].(map[string]any)["error"] = map[string]any{"reason": "ResourceLimitExceeded", "message": "limit", "retryable": false}
				},
				"status.firmware.attempt.error.exceededBudget: Forbidden": func(document map[string]any) {
					document["attempt"].(map[string]any)["error"] = map[string]any{"reason": "ArtifactUnauthenticated", "message": "limit", "retryable": false, "exceededBudget": "maxArtifactBytes"}
				},
			}
			for wantPath, mutate := range cases {
				document := firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest)
				mutate(document)

				_, status := deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, statusWrite(firmwareStatusOf(document), "quay.io/example/os:2"), true)

				Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), wantPath)
				Expect(status.Message).To(ContainSubstring(wantPath))
				after := stored()
				Expect(after.Status).To(Equal(before.Status), wantPath)
				Expect(after.Metadata.ResourceVersion).To(Equal(before.Metadata.ResourceVersion), wantPath)
			}
		})

		It("When an older stored error names a budget for another reason it should keep it on omitting and untouched writes", func() {
			older := firmwareStatusOf(firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest))
			older.Attempt.Error = &api.FirmwareError{Reason: "ArtifactUnauthenticated", Message: "the capsule exceeds the parser size budget", ExceededBudget: lo.ToPtr("maxArtifactBytes")}
			// Written below the service, as a producer could have reported it before
			// ResourceLimitExceeded was required.
			seeded := stored()
			seeded.Status.Firmware = older
			_, _, err := devicestore.NewDeviceStore(suite.DB, suite.Log).UpdateStatus(ctx, orgId, seeded, nil)
			Expect(err).ToNot(HaveOccurred())
			before := stored()
			lookupsBefore := evidence.schemaLookups.Load()

			_, status := deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, statusWrite(nil, "quay.io/example/os:2"), true)
			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			Expect(stored().Status.Firmware).To(Equal(before.Status.Firmware))

			_, status = deviceSvc.PatchDeviceStatus(ctx, orgId, deviceName, api.PatchRequest{{Op: "replace", Path: "/status/os/image", Value: "quay.io/example/os:3"}}, true)
			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			after := stored()
			Expect(after.Status.Firmware).To(Equal(before.Status.Firmware))
			Expect(after.Status.Os.Image).To(Equal("quay.io/example/os:3"))
			Expect(evidence.schemaLookups.Load()).To(Equal(lookupsBefore))
		})

		It("When a status write omits the firmware status it should keep the outstanding attempt", func() {
			before := storeFirmwareStatus(firmwareStatusOf(firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest)))

			_, status := deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, statusWrite(nil, "quay.io/example/os:2"), true)

			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			after := stored()
			Expect(after.Status.Firmware).To(Equal(before.Status.Firmware))
			Expect(after.Status.Os.Image).To(Equal("quay.io/example/os:2"))
		})

		It("When a status write drops an outstanding attempt it should reject it, and accept the same attempt finishing", func() {
			before := storeFirmwareStatus(firmwareStatusOf(firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest)))
			dropped := firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest)
			delete(dropped, "attempt")

			_, status := deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, statusWrite(firmwareStatusOf(dropped), "quay.io/example/os:2"), true)

			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)))
			Expect(status.Reason).To(Equal(api.StatusReasonFirmwareAttemptMissing))
			Expect(status.Message).To(Equal(attemptErasureMessage))
			Expect(status.Details).ToNot(BeNil())
			Expect(status.Details.Firmware).ToNot(BeNil())
			Expect(status.Details.Firmware.Attempt.Id).To(Equal("attempt-1"))
			after := stored()
			Expect(after.Status).To(Equal(before.Status))
			Expect(after.Metadata.ResourceVersion).To(Equal(before.Metadata.ResourceVersion))

			finished := firmwareStatusOf(firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseSucceeded, observationSchemaDigest))
			_, status = deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, statusWrite(finished, "quay.io/example/os:2"), true)
			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			Expect(stored().Status.Firmware.Attempt.Phase).To(Equal(api.FirmwareAttemptPhaseSucceeded))
		})

		It("When an outstanding attempt is committed between a status write's load and its persistence it should keep it for an omitting write", func() {
			committed := firmwareStatusOf(firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest))
			done := commitConcurrently(committed)

			_, status := deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, statusWrite(nil, "quay.io/example/os:2"), true)

			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			Expect(done.Load()).To(BeTrue())
			after := stored()
			Expect(after.Status.Firmware).ToNot(BeNil())
			Expect(after.Status.Firmware.Attempt.Id).To(Equal("attempt-1"))
			Expect(after.Status.Os.Image).To(Equal("quay.io/example/os:2"))
		})

		It("When an outstanding attempt is committed between a status write's load and its persistence it should reject a stale replacement", func() {
			committed := firmwareStatusOf(firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest))
			done := commitConcurrently(committed)
			replacement := firmwareStatusOf(firmwareStatusDocument("attempt-2", api.FirmwareAttemptPhaseStaging, observationSchemaDigest))

			_, status := deviceSvc.ReplaceDeviceStatus(ctx, orgId, deviceName, statusWrite(replacement, "quay.io/example/os:2"), true)

			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), status.Message)
			Expect(status.Message).To(Equal(attemptErasureMessage))
			Expect(done.Load()).To(BeTrue())
			after := stored()
			Expect(after.Status.Firmware.Attempt.Id).To(Equal("attempt-1"))
			Expect(after.Status.Os.Image).ToNot(Equal("quay.io/example/os:2"))
		})

		It("When a patch removes firmware after its attempt finished it should remove it", func() {
			finished := firmwareStatusOf(firmwareStatusDocument("attempt-0", api.FirmwareAttemptPhaseFailed, observationSchemaDigest))
			storeFirmwareStatus(finished)

			_, status := deviceSvc.PatchDeviceStatus(ctx, orgId, deviceName, api.PatchRequest{{Op: "remove", Path: "/status/firmware"}}, true)
			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			Expect(stored().Status.Firmware).To(BeNil())
		})

		It("When an outstanding attempt is committed between a status patch's load and its persistence it should keep it for a patch that omits the firmware status", func() {
			done := commitConcurrently(firmwareStatusOf(firmwareStatusDocument("attempt-1", api.FirmwareAttemptPhaseStaging, observationSchemaDigest)))
			replacement := api.NewDeviceStatus()
			replacement.Os.Image = "quay.io/example/os:patched"
			raw, err := json.Marshal(replacement)
			Expect(err).ToNot(HaveOccurred())
			var value map[string]any
			Expect(json.Unmarshal(raw, &value)).To(Succeed())
			delete(value, "firmware")

			_, status := deviceSvc.PatchDeviceStatus(ctx, orgId, deviceName, api.PatchRequest{{Op: "replace", Path: "/status", Value: value}}, true)

			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			Expect(done.Load()).To(BeTrue())
			after := stored()
			Expect(after.Status.Firmware.Attempt.Id).To(Equal("attempt-1"))
			Expect(after.Status.Os.Image).To(Equal("quay.io/example/os:patched"))
		})
	})

})
