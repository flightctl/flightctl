package registry_config_test

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Repository delivery controls", Label(registryLabel, "agent"), func() {
	Context("Delivery-control opt-in", func() {
		var deviceID, scope string

		BeforeEach(func(ctx SpecContext) {
			var err error
			deviceID, scope, err = enrollRegistryDevice(ctx, harness)
			Expect(err).NotTo(HaveOccurred())
		})

		It("When device delivery is omitted or false it should deliver no credentials for either access mode", func(ctx SpecContext) {
			By("Publishing uncached workloads for scopes governed by omitted and false delivery controls")
			omittedReadWrite, err := publishUncachedRegistryWorkload(ctx, harness, scope+"/omitted-readwrite")
			Expect(err).NotTo(HaveOccurred())
			falseReadWrite, err := publishUncachedRegistryWorkload(ctx, harness, scope+"/false-readwrite")
			Expect(err).NotTo(HaveOccurred())
			omittedRead, err := publishUncachedRegistryWorkload(ctx, harness, scope+"/omitted-read")
			Expect(err).NotTo(HaveOccurred())
			images := []registryImage{omittedReadWrite, falseReadWrite, omittedRead}
			endpoint := registry.Authenticated

			By("Creating Repositories whose credentials are valid but whose delivery is not enabled")
			// A nil flag omits devicePullAccess, matching Repositories that predate the field.
			// The enabled fixture is read-back-only: its scope carries no workload, and
			// behavioral enabled-delivery coverage lives in the pulls, lifecycle and trust specs.
			testID := harness.GetTestIDFromContext()
			definitions := []struct {
				name             string
				subScope         string
				username         string
				password         string
				mode             v1beta1.OciRepoSpecAccessMode
				devicePullAccess *bool
			}{
				{name: "rw-omitted-" + testID, subScope: scope + "/omitted-readwrite", username: endpoint.Username, password: endpoint.Password, mode: v1beta1.ReadWrite, devicePullAccess: nil},
				{name: "rw-false-" + testID, subScope: scope + "/false-readwrite", username: endpoint.AlternateUsername, password: endpoint.AlternatePassword, mode: v1beta1.ReadWrite, devicePullAccess: lo.ToPtr(false)},
				{name: "read-omitted-" + testID, subScope: scope + "/omitted-read", username: endpoint.AlternateUsername, password: endpoint.AlternatePassword, mode: v1beta1.Read, devicePullAccess: nil},
				{name: "read-true-" + testID, subScope: scope + "/enabled-read", username: endpoint.Username, password: endpoint.Password, mode: v1beta1.Read, devicePullAccess: lo.ToPtr(true)},
			}
			conditionsBefore := make(map[string][]v1beta1.Condition, len(definitions))
			for _, definition := range definitions {
				spec, err := ociDeliveryControlSpec(definition.subScope, endpoint.HostPort, definition.username, definition.password, definition.mode, definition.devicePullAccess)
				Expect(err).NotTo(HaveOccurred())
				Expect(createOCIRegistryRepository(harness, definition.name, spec)).To(Succeed())
				conditions, err := harness.RepositoryConditions(definition.name)
				Expect(err).NotTo(HaveOccurred())
				conditionsBefore[definition.name] = conditionsExceptAccessibility(conditions)
			}

			By("Reading the delivery controls back as stored through the API")
			// An omitted flag reads back as disabled: the server may persist the
			// default explicitly instead of echoing the absent field.
			for _, definition := range definitions {
				stored, err := harness.GetOCIRepositorySpec(definition.name)
				Expect(err).NotTo(HaveOccurred())
				Expect(lo.FromPtr(stored.DevicePullAccess)).To(Equal(lo.FromPtr(definition.devicePullAccess)),
					"repository %s must read back its stored devicePullAccess", definition.name)
			}

			By("Deploying all blocked workloads in one update")
			baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
			Expect(err).NotTo(HaveOccurred())
			apps := make([]v1beta1.ApplicationProviderSpec, 0, len(images))
			for i, image := range images {
				app, err := e2e.NewContainerApplicationSpec(fmt.Sprintf("%s-%d", appName, i), image.reference(), nil, nil, nil, nil)
				Expect(err).NotTo(HaveOccurred())
				apps = append(apps, app)
			}
			since := time.Now()
			Expect(harness.UpdateDeviceAndWaitForFailure(deviceID, setRegistryApps(apps...), registryPrefetchFail)).To(Succeed())

			By("Verifying each blocked scope stayed unfetched and left no managed auth on the device")
			for _, image := range images {
				Expect(checkUndeliveredFixture(ctx, endpoint.RegistryEndpoint, image, since)).To(Succeed())
			}
			Expect(checkUnauthorizedFixtureAttempt(ctx, endpoint.RegistryEndpoint, images, since)).To(Succeed())
			Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())

			By("Confirming the render stayed valid, the failure is the ordinary prefetch error, and Repository conditions are unchanged")
			device, err := harness.GetDevice(deviceID)
			Expect(err).NotTo(HaveOccurred())
			desired, err := strconv.Atoi(device.Version())
			Expect(err).NotTo(HaveOccurred())
			Expect(desired).To(BeNumerically(">", baseline), "a new rendered version must have been published and fetched")
			applied, err := e2e.GetRenderedVersion(device)
			Expect(err).NotTo(HaveOccurred())
			Expect(applied).To(Equal(baseline), "the blocked update must not have been applied")
			specValid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
			Expect(specValid).NotTo(BeNil())
			Expect(specValid.Status).To(Equal(v1beta1.ConditionStatusTrue), "missing delivery must not invalidate the device spec")
			for _, definition := range definitions {
				conditions, err := harness.RepositoryConditions(definition.name)
				Expect(err).NotTo(HaveOccurred())
				Expect(conditionsExceptAccessibility(conditions)).To(Equal(conditionsBefore[definition.name]),
					"repository %s conditions must be unchanged", definition.name)
			}
		})
	})
})

// conditionsExceptAccessibility filters out the service-owned Accessible condition.
// The periodic connectivity probe records it against CA-less fixtures independently of
// device-side outcomes, so delivery-control comparisons must ignore it.
func conditionsExceptAccessibility(conditions []v1beta1.Condition) []v1beta1.Condition {
	return lo.Filter(conditions, func(condition v1beta1.Condition, _ int) bool {
		return condition.Type != v1beta1.ConditionTypeRepositoryAccessible
	})
}

// publishUncachedRegistryWorkload publishes a private workload fixture and confirms it
// is absent from the guest and resolvable with both registry principals, so a later
// pull failure can only come from missing delivery.
func publishUncachedRegistryWorkload(ctx context.Context, h *e2e.Harness, repository string) (registryImage, error) {
	if repository == "" {
		return registryImage{}, fmt.Errorf("repository path must not be empty")
	}
	image, err := publishRegistryWorkload(ctx, repository)
	if err != nil {
		return image, err
	}
	if err := checkPodmanImageOnVM(h, rootUser, image.reference(), false); err != nil {
		return image, err
	}
	return image, image.checkFixtureCredentials(h, registry.Authenticated)
}

// ociDeliveryControlSpec builds an OCI Repository spec whose device delivery flag is set
// exactly as requested: a nil flag omits the field, matching Repositories that predate it.
func ociDeliveryControlSpec(scope, endpoint, username, password string, mode v1beta1.OciRepoSpecAccessMode, devicePullAccess *bool) (v1beta1.OciRepoSpec, error) {
	if scope == "" || endpoint == "" {
		return v1beta1.OciRepoSpec{}, fmt.Errorf("scope and endpoint must not be empty")
	}
	auth, err := dockerRegistryAuth(username, password)
	if err != nil {
		return v1beta1.OciRepoSpec{}, err
	}
	return v1beta1.OciRepoSpec{
		Registry:               endpoint,
		Namespace:              &scope,
		OciAuth:                auth,
		AccessMode:             &mode,
		DevicePullAccess:       devicePullAccess,
		SkipServerVerification: lo.ToPtr(false),
	}, nil
}

// checkUndeliveredFixture verifies that no request for the fixture succeeded and that
// nothing was requested with credentials: the blocked scope received no delivery.
func checkUndeliveredFixture(ctx context.Context, endpoint auxiliary.RegistryEndpoint, image registryImage, since time.Time) error {
	if image.reference() == "" {
		return fmt.Errorf("fixture must have a reference")
	}
	requests, err := endpoint.Requests(ctx, image.repository, since)
	if err != nil {
		return err
	}
	for _, request := range requests {
		if request.Method == http.MethodGet && request.Status == http.StatusOK {
			return fmt.Errorf("fixture %s was served: %+v", image.reference(), request)
		}
		if request.Username != "" {
			return fmt.Errorf("fixture %s was requested with credentials: %+v", image.reference(), request)
		}
	}
	return nil
}

// checkUnauthorizedFixtureAttempt confirms at least one blocked fixture was actually
// fetched without credentials and rejected, proving the agent attempted an ordinary pull.
func checkUnauthorizedFixtureAttempt(ctx context.Context, endpoint auxiliary.RegistryEndpoint, images []registryImage, since time.Time) error {
	if len(images) == 0 {
		return fmt.Errorf("no fixtures to check")
	}
	for _, image := range images {
		requests, err := endpoint.Requests(ctx, image.repository, since)
		if err != nil {
			return err
		}
		for _, request := range requests {
			if request.Method == http.MethodGet && request.Path == image.manifestPath() &&
				request.Status == http.StatusUnauthorized && request.Username == "" {
				return nil
			}
		}
	}
	return fmt.Errorf("no unauthenticated manifest request was rejected for any of %d blocked fixtures", len(images))
}
