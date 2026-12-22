package service_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"gorm.io/gorm"
)

// Suite-level tracer is initialized once in service_suite_test.go.

var _ = Describe("Fleet create", func() {
	var suite *ServiceTestSuite

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
	})

	AfterEach(func() {
		suite.Teardown()
	})
	DescribeTable("ReplaceFleet owner handling",
		func(replace func(fleet api.Fleet) (*api.Fleet, api.Status), expectedOwner string) {
			fleet := api.Fleet{
				Metadata: api.ObjectMeta{
					Name:  lo.ToPtr("test-fleet"),
					Owner: lo.ToPtr("test-owner"),
				},
				Spec: api.FleetSpec{},
			}
			createdFleet, status := replace(fleet)
			Expect(status.Code).To(Equal(int32(http.StatusCreated)))
			Expect(lo.FromPtr(createdFleet.Metadata.Name)).To(Equal("test-fleet"))
			Expect(lo.FromPtr(createdFleet.Metadata.Owner)).To(Equal(expectedOwner))

			retrievedFleet, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "test-fleet", api.GetFleetParams{})
			Expect(status.Code).To(Equal(int32(http.StatusOK)))
			Expect(lo.FromPtr(retrievedFleet.Metadata.Name)).To(Equal("test-fleet"))
			Expect(lo.FromPtr(retrievedFleet.Metadata.Owner)).To(Equal(expectedOwner))
		},
		Entry("Trusted caller (ReplaceFleet) should keep owner as given",
			func(fleet api.Fleet) (*api.Fleet, api.Status) {
				return suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "test-fleet", fleet, true)
			},
			"test-owner",
		),
		Entry("Untrusted caller (ReplaceFleetFromUntrusted) should nil owner",
			func(fleet api.Fleet) (*api.Fleet, api.Status) {
				return fleetservice.ReplaceFleetFromUntrusted(suite.Ctx, suite.Fleet, suite.OrgID, "test-fleet", fleet, false)
			},
			"",
		),
	)
})

var _ = Describe("Fleet schedule validation and persistence", func() {
	var suite *ServiceTestSuite

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
	})

	AfterEach(func() {
		suite.Teardown()
	})

	It("accepts and persists independent download and update schedules", func() {
		fleet := fleetWithSchedules("schedule-persistence-fleet")

		createdFleet, status := suite.Fleet.CreateFleet(suite.Ctx, suite.OrgID, fleet)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)
		Expect(createdFleet).NotTo(BeNil())

		retrievedFleet, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "schedule-persistence-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
		expectUpdatePolicyJSON(retrievedFleet.Spec.Template.Spec.UpdatePolicy, fleet.Spec.Template.Spec.UpdatePolicy)
	})

	DescribeTable("rejects invalid schedules without changing the persisted fleet",
		func(mutate func(*api.Fleet), expectedMessage string) {
			fleet := fleetWithSchedules("schedule-validation-fleet")
			createdFleet, status := suite.Fleet.CreateFleet(suite.Ctx, suite.OrgID, fleet)
			Expect(status.Code).To(Equal(int32(http.StatusCreated)), status.Message)

			candidate := fleetWithSchedules("schedule-validation-fleet")
			candidate.Metadata = createdFleet.Metadata
			mutate(&candidate)

			_, status = suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "schedule-validation-fleet", candidate, true)
			Expect(status.Code).To(Equal(int32(http.StatusBadRequest)), status.Message)
			Expect(status.Message).To(ContainSubstring(expectedMessage))

			retrievedFleet, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "schedule-validation-fleet", api.GetFleetParams{})
			Expect(status.Code).To(Equal(int32(http.StatusOK)), status.Message)
			expectUpdatePolicyJSON(retrievedFleet.Spec.Template.Spec.UpdatePolicy, fleet.Spec.Template.Spec.UpdatePolicy)
		},
		Entry("invalid date", func(fleet *api.Fleet) {
			windows := fleet.Spec.Template.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows
			(*windows)[0].Date = "2026-02-30"
		}, "oneTimeWindows[0].date"),
		Entry("invalid local time", func(fleet *api.Fleet) {
			windows := fleet.Spec.Template.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows
			(*windows)[0].StartTime = "24:00"
		}, "oneTimeWindows[0].startTime"),
		Entry("invalid duration", func(fleet *api.Fleet) {
			windows := fleet.Spec.Template.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows
			(*windows)[0].StartGraceDuration = "1ms"
		}, "oneTimeWindows[0].startGraceDuration"),
		Entry("invalid timezone", func(fleet *api.Fleet) {
			timeZone := api.TimeZone("Not/A_Time_Zone")
			fleet.Spec.Template.Spec.UpdatePolicy.DownloadSchedule.TimeZone = &timeZone
		}, "invalid time zone"),
		Entry("invalid one-time window timezone", func(fleet *api.Fleet) {
			windows := fleet.Spec.Template.Spec.UpdatePolicy.DownloadSchedule.OneTimeWindows
			timeZone := api.TimeZone("Not/A_Time_Zone")
			(*windows)[0].TimeZone = &timeZone
		}, "oneTimeWindows[0].timeZone"),
		Entry("incomplete recurring schedule", func(fleet *api.Fleet) {
			schedule := fleet.Spec.Template.Spec.UpdatePolicy.DownloadSchedule
			schedule.StartGraceDuration = ""
		}, "startGraceDuration must be set"),
	)
})

func fleetWithSchedules(name string) api.Fleet {
	downloadAt := api.CronExpression("0 2 * * *")
	downloadDuration := api.Duration("1h")
	downloadTimeZone := api.TimeZone("Asia/Jerusalem")
	downloadWindowTimeZone := api.TimeZone("America/New_York")
	updateTimeZone := api.TimeZone("UTC")
	updateWindowTimeZone := api.TimeZone("Europe/Paris")

	fleet := api.Fleet{
		Metadata: api.ObjectMeta{Name: &name},
	}
	fleet.Spec.Template.Spec.UpdatePolicy = &api.DeviceUpdatePolicySpec{
		DownloadSchedule: &api.UpdateSchedule{
			At:                 downloadAt,
			StartGraceDuration: downloadDuration,
			TimeZone:           &downloadTimeZone,
			OneTimeWindows: &[]api.OneTimeWindow{{
				Date:               "2026-11-15",
				StartTime:          "22:00",
				StartGraceDuration: "90m",
				TimeZone:           &downloadWindowTimeZone,
			}, {
				Date:               "2026-11-16",
				StartTime:          "08:00",
				StartGraceDuration: "45m",
			}},
		},
		UpdateSchedule: &api.UpdateSchedule{
			TimeZone: &updateTimeZone,
			OneTimeWindows: &[]api.OneTimeWindow{{
				Date:               "2000-01-01",
				StartTime:          "00:00",
				StartGraceDuration: "2h",
				TimeZone:           &updateWindowTimeZone,
			}},
		},
	}

	return fleet
}

func expectUpdatePolicyJSON(actual, expected *api.DeviceUpdatePolicySpec) {
	actualJSON, err := json.Marshal(actual)
	Expect(err).NotTo(HaveOccurred())
	expectedJSON, err := json.Marshal(expected)
	Expect(err).NotTo(HaveOccurred())
	Expect(actualJSON).To(MatchJSON(expectedJSON))
}

var _ = Describe("ReplaceFleetRequireExisting", func() {
	var suite *ServiceTestSuite

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
	})

	AfterEach(func() {
		suite.Teardown()
	})

	It("should return NotFound when the fleet does not exist", func() {
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{
				Name: lo.ToPtr("absent-fleet"),
			},
			Spec: api.FleetSpec{},
		}
		_, status := suite.Fleet.ReplaceFleetRequireExisting(suite.Ctx, suite.OrgID, "absent-fleet", fleet)
		Expect(status.Code).To(Equal(int32(http.StatusNotFound)))
	})

	It("should update an existing fleet and return the updated resource", func() {
		// Create the fleet first via normal ReplaceFleet (create-or-replace).
		original := api.Fleet{
			Metadata: api.ObjectMeta{
				Name: lo.ToPtr("existing-fleet"),
			},
			Spec: api.FleetSpec{},
		}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "existing-fleet", original, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		Expect(created.Metadata.ResourceVersion).NotTo(BeNil())

		// Update via RequireExisting with the resource version from create.
		updated := *created
		updated.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v2"}
		result, status := suite.Fleet.ReplaceFleetRequireExisting(suite.Ctx, suite.OrgID, "existing-fleet", updated)
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result.Spec.Template.Spec.Os.Image).To(Equal("quay.io/org/os:v2"))
	})

	It("should return Conflict on stale resource version", func() {
		original := api.Fleet{
			Metadata: api.ObjectMeta{
				Name: lo.ToPtr("cas-fleet"),
			},
			Spec: api.FleetSpec{},
		}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "cas-fleet", original, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))

		// First update succeeds, advancing the resource version.
		update1 := *created
		_, status = suite.Fleet.ReplaceFleetRequireExisting(suite.Ctx, suite.OrgID, "cas-fleet", update1)
		Expect(status.Code).To(Equal(int32(http.StatusOK)))

		// Second update with the OLD resource version must fail.
		update2 := *created // same stale RV
		_, status = suite.Fleet.ReplaceFleetRequireExisting(suite.Ctx, suite.OrgID, "cas-fleet", update2)
		Expect(status.Code).To(Equal(int32(http.StatusConflict)))
	})

	It("should not re-create a fleet deleted after read", func() {
		original := api.Fleet{
			Metadata: api.ObjectMeta{
				Name: lo.ToPtr("delete-race-fleet"),
			},
			Spec: api.FleetSpec{},
		}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "delete-race-fleet", original, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))

		// Delete the fleet.
		status = suite.Fleet.DeleteFleet(suite.Ctx, suite.OrgID, "delete-race-fleet", false)
		Expect(status.Code).To(Equal(int32(http.StatusOK)))

		// Attempt to update with the old resource version — must return NotFound.
		update := *created
		update.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v2"}
		_, status = suite.Fleet.ReplaceFleetRequireExisting(suite.Ctx, suite.OrgID, "delete-race-fleet", update)
		Expect(status.Code).To(Equal(int32(http.StatusNotFound)))

		// Verify the fleet remains absent.
		_, status = suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "delete-race-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusNotFound)))
	})

	It("should preserve normal ReplaceFleet create-when-absent behavior", func() {
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{
				Name: lo.ToPtr("public-create-fleet"),
			},
			Spec: api.FleetSpec{},
		}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "public-create-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		Expect(lo.FromPtr(created.Metadata.Name)).To(Equal("public-create-fleet"))
	})
})

var _ = Describe("MutateFleetOsImage", func() {
	var suite *ServiceTestSuite

	BeforeEach(func() {
		suite = NewServiceTestSuite()
		suite.Setup()
	})

	AfterEach(func() {
		suite.Teardown()
	})

	It("should return NotFound when the fleet does not exist", func() {
		_, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "absent",
			func(_ *api.Fleet) (string, bool) { return "guarded", true })
		Expect(status.Code).To(Equal(int32(http.StatusNotFound)))
	})

	It("should guard an eligible OS image and advance generation", func() {
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("guard-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "guard-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		oldGen := lo.FromPtr(created.Metadata.Generation)

		result, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "guard-fleet",
			func(f *api.Fleet) (string, bool) {
				return "{{ if deviceHasImageMode }}" + f.Spec.Template.Spec.Os.Image + "{{ end }}", true
			})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result).NotTo(BeNil())
		Expect(result.Spec.Template.Spec.Os.Image).To(Equal("{{ if deviceHasImageMode }}quay.io/org/os:v1{{ end }}"))
		Expect(lo.FromPtr(result.Metadata.Generation)).To(BeNumerically(">", oldGen))
	})

	It("should skip the write when mutate returns false", func() {
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("skip-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "skip-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		oldRV := lo.FromPtr(created.Metadata.ResourceVersion)

		result, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "skip-fleet",
			func(_ *api.Fleet) (string, bool) { return "", false })
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result).To(BeNil())

		// Verify the fleet was not modified.
		fetched, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "skip-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(lo.FromPtr(fetched.Metadata.ResourceVersion)).To(Equal(oldRV))
	})

	It("should skip when the new image equals the current image", func() {
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("noop-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "noop-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		oldRV := lo.FromPtr(created.Metadata.ResourceVersion)

		result, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "noop-fleet",
			func(f *api.Fleet) (string, bool) { return f.Spec.Template.Spec.Os.Image, true })
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result).To(BeNil())

		fetched, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "noop-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(lo.FromPtr(fetched.Metadata.ResourceVersion)).To(Equal(oldRV))
	})

	It("should not apply stale state to a fleet that was deleted and recreated with the same name", func() {
		// Create a fleet, note its resource version (RV=1).
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("race-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		original, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "race-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		Expect(lo.FromPtr(original.Metadata.ResourceVersion)).To(Equal("1"))

		// Delete the fleet (hard delete removes the row).
		status = suite.Fleet.DeleteFleet(suite.Ctx, suite.OrgID, "race-fleet", false)
		Expect(status.Code).To(Equal(int32(http.StatusOK)))

		// Recreate the fleet with a different image and a ResourceSync owner.
		// The new fleet starts at RV=1 again — matching the original.
		recreated := api.Fleet{
			Metadata: api.ObjectMeta{
				Name:  lo.ToPtr("race-fleet"),
				Owner: lo.ToPtr("ResourceSync/my-sync"),
			},
			Spec: api.FleetSpec{},
		}
		recreated.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v2"}
		created2, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "race-fleet", recreated, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		Expect(lo.FromPtr(created2.Metadata.ResourceVersion)).To(Equal("1"),
			"a recreated fleet must start at resource version 1")
		Expect(lo.FromPtr(created2.Metadata.Owner)).To(Equal("ResourceSync/my-sync"))

		// MutateFleetOsImage derives eligibility from the locked row.
		// The callback should see the recreated fleet (owner=ResourceSync)
		// and skip the write.
		var calledWithOwner *string
		result, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "race-fleet",
			func(f *api.Fleet) (string, bool) {
				calledWithOwner = f.Metadata.Owner
				// If the owner is a ResourceSync, skip (defer to the sync).
				if lo.FromPtr(f.Metadata.Owner) != "" {
					return "", false
				}
				return "guarded:" + f.Spec.Template.Spec.Os.Image, true
			})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result).To(BeNil(), "the write must be skipped for the recreated fleet")
		Expect(lo.FromPtr(calledWithOwner)).To(Equal("ResourceSync/my-sync"),
			"the callback must see the recreated fleet's owner, not the original's")

		// Verify the recreated fleet is completely untouched.
		fetched, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "race-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(fetched.Spec.Template.Spec.Os.Image).To(Equal("quay.io/org/os:v2"),
			"the recreated fleet's image must remain unchanged")
	})

	It("should derive the guarded image from the current row, not stale listing data", func() {
		// Create a fleet with image v1.
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("derive-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		_, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "derive-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))

		// Delete and recreate with image v2 (same name, RV resets to 1).
		status = suite.Fleet.DeleteFleet(suite.Ctx, suite.OrgID, "derive-fleet", false)
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v2"}
		_, status = suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "derive-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))

		// The guard must use the current image (v2), not a stale v1.
		result, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "derive-fleet",
			func(f *api.Fleet) (string, bool) {
				return "{{ if deviceHasImageMode }}" + f.Spec.Template.Spec.Os.Image + "{{ end }}", true
			})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result).NotTo(BeNil())
		Expect(result.Spec.Template.Spec.Os.Image).To(Equal(
			"{{ if deviceHasImageMode }}quay.io/org/os:v2{{ end }}"),
			"the guard must use the current image, not a stale one")
	})

	It("should return NotFound when the fleet is deleted between listing and guard", func() {
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("vanish-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		_, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "vanish-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))

		status = suite.Fleet.DeleteFleet(suite.Ctx, suite.OrgID, "vanish-fleet", false)
		Expect(status.Code).To(Equal(int32(http.StatusOK)))

		_, status = suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "vanish-fleet",
			func(_ *api.Fleet) (string, bool) { return "guarded", true })
		Expect(status.Code).To(Equal(int32(http.StatusNotFound)))
	})

	It("should hold a row lock that blocks a concurrent delete until the guard completes", func() {
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{
				Name:   lo.ToPtr("lock-fleet"),
				Labels: &map[string]string{"team": "edge"},
				Owner:  lo.ToPtr("Fleet/parent"),
			},
			Spec: api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "lock-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		Expect(lo.FromPtr(created.Metadata.ResourceVersion)).To(Equal("1"))

		// The mutation callback runs while the row is locked by the
		// enclosing transaction. Inside the callback, attempt a DELETE
		// on a second connection with a short lock_timeout. The DELETE
		// must fail with SQLSTATE 55P03 (lock_not_available), proving
		// the row lock is held. No goroutines or sleeps are needed: the
		// callback runs synchronously within the locked transaction.
		var deleteErr error
		result, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "lock-fleet",
			func(f *api.Fleet) (string, bool) {
				// Attempt a DELETE on a separate DB session while the
				// row is locked by the outer transaction.
				deleteErr = suite.DB.Session(&gorm.Session{NewDB: true}).Transaction(func(tx *gorm.DB) error {
					if err := tx.Exec(`SET LOCAL lock_timeout = '500ms'`).Error; err != nil {
						return err
					}
					return tx.Exec(
						`DELETE FROM fleets WHERE org_id = ? AND name = ?`,
						suite.OrgID, "lock-fleet",
					).Error
				})
				return "{{ if deviceHasImageMode }}" + f.Spec.Template.Spec.Os.Image + "{{ end }}", true
			})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result).NotTo(BeNil())

		Expect(deleteErr).To(HaveOccurred(),
			"concurrent DELETE must fail while the guard holds the row lock")
		var pgErr *pgconn.PgError
		Expect(errors.As(deleteErr, &pgErr)).To(BeTrue(),
			"error must unwrap to a PgError")
		Expect(pgErr.Code).To(Equal("55P03"),
			"SQLSTATE must be 55P03 (lock_not_available)")

		// Verify the guarded fleet has the correct image and preserved metadata.
		fetched, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "lock-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(fetched.Spec.Template.Spec.Os.Image).To(Equal(
			"{{ if deviceHasImageMode }}quay.io/org/os:v1{{ end }}"))
		Expect(lo.FromPtr(fetched.Metadata.Owner)).To(Equal("Fleet/parent"),
			"owner must be preserved through the locked mutation")
		Expect(lo.FromPtr(fetched.Metadata.Labels)).To(HaveKeyWithValue("team", "edge"),
			"labels must be preserved through the locked mutation")
		Expect(lo.FromPtr(fetched.Metadata.Generation)).To(BeNumerically("==", 2),
			"generation must advance exactly once for the spec change")
	})

	It("should reject a guarded image that exceeds the OCI reference length limit", func() {
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("val-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "val-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		oldRV := lo.FromPtr(created.Metadata.ResourceVersion)
		oldGen := lo.FromPtr(created.Metadata.Generation)

		// A callback that returns an image exceeding the 2048-char OCI limit
		// must be rejected with no write, no RV/generation change, no event.
		result, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "val-fleet",
			func(_ *api.Fleet) (string, bool) {
				return strings.Repeat("x", 2049), true
			})
		Expect(status.Code).To(Equal(int32(http.StatusBadRequest)),
			"a guarded image exceeding the OCI reference length limit must be rejected")
		Expect(result).To(BeNil())

		// Verify the fleet was not modified.
		fetched, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "val-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(lo.FromPtr(fetched.Metadata.ResourceVersion)).To(Equal(oldRV),
			"RV must not change on rejected guard")
		Expect(lo.FromPtr(fetched.Metadata.Generation)).To(Equal(oldGen),
			"generation must not change on rejected guard")
		Expect(fetched.Spec.Template.Spec.Os.Image).To(Equal("quay.io/org/os:v1"),
			"image must remain unchanged on rejected guard")

		// A valid-length guarded image must succeed.
		result2, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "val-fleet",
			func(f *api.Fleet) (string, bool) {
				return "{{ if deviceHasImageMode }}" + f.Spec.Template.Spec.Os.Image + "{{ end }}", true
			})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result2).NotTo(BeNil(), "a valid guarded image must be accepted")
	})

	It("should admit, guard and round-trip a fleet with a multiline template tag", func() {
		// A template action may contain whitespace including a newline
		// before the closing delimiter. The image is valid and must be
		// accepted by Fleet.Validate, admitted by ReplaceFleet, and
		// correctly guarded by MutateFleetOsImage.
		multilineImage := "quay.io/org/os:{{ .metadata.labels.version\n}}"
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("ml-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: multilineImage}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "ml-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		Expect(created.Spec.Template.Spec.Os.Image).To(Equal(multilineImage))

		// Guard wraps it in a conditional; the multiline body must split correctly.
		result, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "ml-fleet",
			func(f *api.Fleet) (string, bool) {
				return "{{ if deviceHasImageMode }}" + f.Spec.Template.Spec.Os.Image + "{{ end }}", true
			})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result).NotTo(BeNil())
		guarded := "{{ if deviceHasImageMode }}" + multilineImage + "{{ end }}"
		Expect(result.Spec.Template.Spec.Os.Image).To(Equal(guarded))

		// The stored value must survive an ordinary update (Fleet.Validate round-trip).
		fetched, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "ml-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(fetched.Spec.Template.Spec.Os.Image).To(Equal(guarded))

		// A bare-newline OCI body (invalid) must be rejected with 400.
		fleet2 := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("bad-ml-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet2.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		created2, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "bad-ml-fleet", fleet2, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		oldRV := lo.FromPtr(created2.Metadata.ResourceVersion)
		oldGen := lo.FromPtr(created2.Metadata.Generation)

		_, status = suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "bad-ml-fleet",
			func(_ *api.Fleet) (string, bool) {
				return "quay.io/org/\nos:v1", true // bare newline in OCI name
			})
		Expect(status.Code).To(Equal(int32(http.StatusBadRequest)))

		bad, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "bad-ml-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(bad.Spec.Template.Spec.Os.Image).To(Equal("quay.io/org/os:v1"))
		Expect(lo.FromPtr(bad.Metadata.ResourceVersion)).To(Equal(oldRV))
		Expect(lo.FromPtr(bad.Metadata.Generation)).To(Equal(oldGen))
	})

	It("should scope the write to the target org and not affect a same-name fleet in another org", func() {
		fleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("tenant-fleet")},
			Spec:     api.FleetSpec{},
		}
		fleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/org/os:v1"}
		created, status := suite.Fleet.ReplaceFleet(suite.Ctx, suite.OrgID, "tenant-fleet", fleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		oldRV := lo.FromPtr(created.Metadata.ResourceVersion)
		oldGen := lo.FromPtr(created.Metadata.Generation)
		otherOrgID := uuid.New()
		Expect(otherOrgID).NotTo(Equal(suite.OrgID), "other org must differ from default")
		Expect(suite.DB.Exec(`INSERT INTO organizations (id) VALUES (?)`, otherOrgID).Error).To(Succeed())
		otherFleet := api.Fleet{
			Metadata: api.ObjectMeta{Name: lo.ToPtr("tenant-fleet")},
			Spec:     api.FleetSpec{},
		}
		otherFleet.Spec.Template.Spec.Os = &api.DeviceOsSpec{Image: "quay.io/other/os:v9"}
		created2, status := suite.Fleet.ReplaceFleet(suite.Ctx, otherOrgID, "tenant-fleet", otherFleet, false)
		Expect(status.Code).To(Equal(int32(http.StatusCreated)))
		otherRV := lo.FromPtr(created2.Metadata.ResourceVersion)
		otherGen := lo.FromPtr(created2.Metadata.Generation)

		result, status := suite.Fleet.MutateFleetOsImage(suite.Ctx, suite.OrgID, "tenant-fleet",
			func(f *api.Fleet) (string, bool) {
				return "{{ if deviceHasImageMode }}" + f.Spec.Template.Spec.Os.Image + "{{ end }}", true
			})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(result).NotTo(BeNil())
		Expect(result.Spec.Template.Spec.Os.Image).To(Equal(
			"{{ if deviceHasImageMode }}quay.io/org/os:v1{{ end }}"))

		// Verify the target org's fleet was updated.
		fetched, status := suite.Fleet.GetFleet(suite.Ctx, suite.OrgID, "tenant-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(lo.FromPtr(fetched.Metadata.ResourceVersion)).NotTo(Equal(oldRV))
		Expect(lo.FromPtr(fetched.Metadata.Generation)).To(BeNumerically(">", oldGen))

		// The other org's fleet must be completely untouched.
		otherFetched, status := suite.Fleet.GetFleet(suite.Ctx, otherOrgID, "tenant-fleet", api.GetFleetParams{})
		Expect(status.Code).To(Equal(int32(http.StatusOK)))
		Expect(otherFetched.Spec.Template.Spec.Os.Image).To(Equal("quay.io/other/os:v9"))
		Expect(lo.FromPtr(otherFetched.Metadata.ResourceVersion)).To(Equal(otherRV))
		Expect(lo.FromPtr(otherFetched.Metadata.Generation)).To(Equal(otherGen))
	})
})
