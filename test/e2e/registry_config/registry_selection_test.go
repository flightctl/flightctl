package registry_config_test

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

var _ = Describe("Repository selection outcomes", Label(registryLabel, "agent"), func() {
	It("When two enabled equally preferred Read Repositories match it should report SpecValid=False naming both and retain the previous rendered version", func(ctx SpecContext) {
		deviceID, scope, err := enrollRegistryDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
		baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())

		By("Publishing a private workload and two same-scope enabled Read Repositories")
		image, err := publishRegistryWorkload(ctx, scope+"/ambiguous")
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())
		endpoint := registry.Authenticated
		Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		testID := harness.GetTestIDFromContext()
		ambiguousScope := scope + "/ambiguous"
		firstName := "ambiguous-first-" + testID
		secondName := "ambiguous-second-" + testID
		Expect(createRegistryRepository(harness, firstName, ambiguousScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
		Expect(createRegistryRepository(harness, secondName, ambiguousScope, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword, v1beta1.Read, true)).To(Succeed())
		firstConditions, err := repositoryConditions(harness, firstName)
		Expect(err).NotTo(HaveOccurred())
		secondConditions, err := repositoryConditions(harness, secondName)
		Expect(err).NotTo(HaveOccurred())

		By("Requesting the ambiguous workload and observing the device-side selection error")
		app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		since := time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, setRegistryApps(app))).To(Succeed())
		Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the ambiguity naming both Repositories",
			registryAmbiguityCondition(firstName, secondName, endpoint.Password, endpoint.AlternatePassword))).To(Succeed())

		By("Verifying the previous rendered version remains and no delivery happened")
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(device.Version()).To(Equal(strconv.Itoa(baseline)), "no new rendered version may replace the last successful one")
		applied, err := e2e.GetRenderedVersion(device)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(Equal(baseline))
		Expect(checkUndeliveredFixture(ctx, endpoint.RegistryEndpoint, image, since)).To(Succeed(), "a held render must not deliver either Repository's credentials")

		By("Confirming the ambiguity was not reported on the Repositories")
		first, err := repositoryConditions(harness, firstName)
		Expect(err).NotTo(HaveOccurred())
		Expect(first).To(Equal(firstConditions), "Repository conditions must be unchanged by device ambiguity")
		second, err := repositoryConditions(harness, secondName)
		Expect(err).NotTo(HaveOccurred())
		Expect(second).To(Equal(secondConditions), "Repository conditions must be unchanged by device ambiguity")
	})

	It("When one Read and two enabled ReadWrite Repositories match it should render using the Read credential without an ambiguity condition", func(ctx SpecContext) {
		deviceID, scope, err := enrollRegistryDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
		baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())

		By("Publishing a private workload matched by one Read and two enabled ReadWrite Repositories at one scope")
		image, err := publishRegistryWorkload(ctx, scope+"/preferred")
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())
		endpoint := registry.Authenticated
		Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		preferredScope := scope + "/preferred"
		testID := harness.GetTestIDFromContext()
		Expect(createRegistryRepository(harness, "preferred-read-"+testID, preferredScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
		Expect(createRegistryRepository(harness, "preferred-writer-first-"+testID, preferredScope, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword, v1beta1.ReadWrite, true)).To(Succeed())
		Expect(createRegistryRepository(harness, "preferred-writer-second-"+testID, preferredScope, endpoint.HostPort, endpoint.AlternateUsername, endpoint.AlternatePassword, v1beta1.ReadWrite, true)).To(Succeed())

		By("Deploying the workload and waiting for it to run")
		app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		since := time.Now()
		Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{app})).To(Succeed())
		Expect(harness.WaitForApplicationStatus(deviceID, appName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())

		By("Verifying the unique Read winner supplied the credential and the render stayed valid")
		Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, registryHTTPS)).To(Succeed())
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		specValid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		Expect(specValid).NotTo(BeNil())
		Expect(specValid.Status).To(Equal(v1beta1.ConditionStatusTrue), "a unique Read winner must not produce an ambiguity condition")
		applied, err := e2e.GetRenderedVersion(device)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(BeNumerically(">", baseline))
	})

	It("When applicable Repositories conflict on transport settings it should report SpecValid=False naming the endpoint and Repositories", func(ctx SpecContext) {
		deviceID, scope, err := enrollRegistryDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
		baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())

		By("Publishing a private workload matched by conflicting transport contributors")
		image, err := publishRegistryWorkload(ctx, scope+"/transport")
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())
		endpoint := registry.Authenticated
		Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		caPEM, err := os.ReadFile(filepath.Join(util.GetTopLevelDir(), "bin", "e2e-certs", "pki", "CA", "ca.crt"))
		Expect(err).NotTo(HaveOccurred())
		credentialAuth, err := dockerRegistryAuth(endpoint.Username, endpoint.Password)
		Expect(err).NotTo(HaveOccurred())
		testID := harness.GetTestIDFromContext()
		credentialName := "transport-credentials-" + testID
		trustName := "transport-trust-" + testID
		Expect(createOCIRegistryRepository(harness, credentialName, v1beta1.OciRepoSpec{
			Registry: endpoint.HostPort, Namespace: lo.ToPtr(scope + "/transport"),
			AccessMode: lo.ToPtr(v1beta1.Read), Scheme: lo.ToPtr(v1beta1.Https),
			SkipServerVerification: lo.ToPtr(false), DevicePullAccess: lo.ToPtr(true),
			OciAuth: credentialAuth,
		})).To(Succeed())
		Expect(createOCIRegistryRepository(harness, trustName, v1beta1.OciRepoSpec{
			Registry: endpoint.HostPort, AccessMode: lo.ToPtr(v1beta1.Read),
			Scheme: lo.ToPtr(v1beta1.Http), CaCrt: lo.ToPtr(base64.StdEncoding.EncodeToString(caPEM)),
			DevicePullAccess: lo.ToPtr(true),
		})).To(Succeed())
		credentialConditions, err := repositoryConditions(harness, credentialName)
		Expect(err).NotTo(HaveOccurred())
		trustConditions, err := repositoryConditions(harness, trustName)
		Expect(err).NotTo(HaveOccurred())

		By("Requesting the workload and observing the transport conflict on the device")
		app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		since := time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, setRegistryApps(app))).To(Succeed())
		Expect(waitForRegistryDeviceStatus(ctx, harness, deviceID, "the transport conflict naming the endpoint and both Repositories",
			registryTransportConflictCondition(endpoint.HostPort, credentialName, trustName))).To(Succeed())

		By("Verifying the previous rendered version remains and no delivery happened")
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		Expect(device.Version()).To(Equal(strconv.Itoa(baseline)), "a failed render must retain the last successful rendered version")
		applied, err := e2e.GetRenderedVersion(device)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(Equal(baseline))
		Expect(checkUndeliveredFixture(ctx, endpoint.RegistryEndpoint, image, since)).To(Succeed(), "a conflicted render must not deliver any contributor's settings")

		By("Confirming the conflict was not reported on the Repositories")
		credentials, err := repositoryConditions(harness, credentialName)
		Expect(err).NotTo(HaveOccurred())
		Expect(credentials).To(Equal(credentialConditions), "Repository conditions must be unchanged by the transport conflict")
		trust, err := repositoryConditions(harness, trustName)
		Expect(err).NotTo(HaveOccurred())
		Expect(trust).To(Equal(trustConditions), "Repository conditions must be unchanged by the transport conflict")
	})

	It("When an enabled Repository has disabled peers at the same scope it should supply configuration without a tie or conflict", func(ctx SpecContext) {
		deviceID, scope, err := enrollRegistryDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
		baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())

		By("Publishing a private workload matched by one enabled and two disabled Repositories at one scope")
		image, err := publishRegistryWorkload(ctx, scope+"/no-veto")
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.PodmanImageExistsOnVM(rootUser, image.reference())).To(BeFalse())
		endpoint := registry.Authenticated
		Expect(image.checkFixtureCredentials(harness, endpoint)).To(Succeed())
		caPEM, err := os.ReadFile(filepath.Join(util.GetTopLevelDir(), "bin", "e2e-certs", "pki", "CA", "ca.crt"))
		Expect(err).NotTo(HaveOccurred())
		alternateAuth, err := dockerRegistryAuth(endpoint.AlternateUsername, endpoint.AlternatePassword)
		Expect(err).NotTo(HaveOccurred())
		noVetoScope := scope + "/no-veto"
		testID := harness.GetTestIDFromContext()
		Expect(createRegistryRepository(harness, "no-veto-enabled-"+testID, noVetoScope, endpoint.HostPort, endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
		// The disabled peers carry distinguishable credentials, CA and incompatible
		// transport, so honoring their delivery flag is the only way the render can
		// avoid both a credential tie and a transport conflict with the enabled supplier.
		Expect(createOCIRegistryRepository(harness, "no-veto-disabled-"+testID, v1beta1.OciRepoSpec{
			Registry: endpoint.HostPort, Namespace: lo.ToPtr(noVetoScope), AccessMode: lo.ToPtr(v1beta1.ReadWrite),
			Scheme: lo.ToPtr(v1beta1.Http), SkipServerVerification: lo.ToPtr(false),
			CaCrt:   lo.ToPtr(base64.StdEncoding.EncodeToString(caPEM)),
			OciAuth: alternateAuth, DevicePullAccess: lo.ToPtr(false),
		})).To(Succeed())
		Expect(createOCIRegistryRepository(harness, "no-veto-omitted-"+testID, v1beta1.OciRepoSpec{
			Registry: endpoint.HostPort, Namespace: lo.ToPtr(noVetoScope), AccessMode: lo.ToPtr(v1beta1.Read),
			Scheme: lo.ToPtr(v1beta1.Http), SkipServerVerification: lo.ToPtr(false),
			CaCrt:   lo.ToPtr(base64.StdEncoding.EncodeToString(caPEM)),
			OciAuth: alternateAuth,
		})).To(Succeed())

		By("Deploying the workload and waiting for it to run on the enabled supplier's credentials")
		app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		since := time.Now()
		Expect(harness.SetDeviceApplications(deviceID, &[]v1beta1.ApplicationProviderSpec{app})).To(Succeed())
		Expect(harness.WaitForApplicationStatus(deviceID, appName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())

		By("Verifying the enabled supplier delivered over verified HTTPS without a tie or conflict condition")
		Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, registryHTTPS)).To(Succeed())
		device, err := harness.GetDevice(deviceID)
		Expect(err).NotTo(HaveOccurred())
		specValid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		Expect(specValid).NotTo(BeNil())
		Expect(specValid.Status).To(Equal(v1beta1.ConditionStatusTrue), "disabled peers must not veto the enabled supplier")
		applied, err := e2e.GetRenderedVersion(device)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(BeNumerically(">", baseline))
	})
})

// registryAmbiguityCondition checks that the device reports the selection ambiguity naming
// both tied Repositories without exposing either credential value.
func registryAmbiguityCondition(firstName, secondName, firstPassword, secondPassword string) func(*v1beta1.Device) error {
	return func(device *v1beta1.Device) error {
		condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		if condition == nil || condition.Status != v1beta1.ConditionStatusFalse || condition.Reason != "Invalid" {
			return fmt.Errorf("device has no SpecValid=False rejection: %+v", condition)
		}
		if !strings.Contains(condition.Message, firstName) || !strings.Contains(condition.Message, secondName) {
			return fmt.Errorf("ambiguity message must name both Repositories %q and %q: %q", firstName, secondName, condition.Message)
		}
		if strings.Contains(condition.Message, firstPassword) || strings.Contains(condition.Message, secondPassword) {
			return fmt.Errorf("ambiguity message must not expose credential values: %q", condition.Message)
		}
		if !strings.Contains(condition.Message, "ambiguous credentials") {
			return fmt.Errorf("ambiguity message must describe the selection failure: %q", condition.Message)
		}
		return nil
	}
}

// registryTransportConflictCondition checks that the device reports the transport conflict
// naming the endpoint and both contributing Repositories.
func registryTransportConflictCondition(endpoint, firstName, secondName string) func(*v1beta1.Device) error {
	return func(device *v1beta1.Device) error {
		condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		if condition == nil || condition.Status != v1beta1.ConditionStatusFalse || condition.Reason != "Invalid" {
			return fmt.Errorf("device has no SpecValid=False rejection: %+v", condition)
		}
		if !strings.Contains(condition.Message, endpoint) {
			return fmt.Errorf("conflict message must name the endpoint %q: %q", endpoint, condition.Message)
		}
		if !strings.Contains(condition.Message, firstName) || !strings.Contains(condition.Message, secondName) {
			return fmt.Errorf("conflict message must name both Repositories %q and %q: %q", firstName, secondName, condition.Message)
		}
		if !strings.Contains(condition.Message, "conflicting transport settings") {
			return fmt.Errorf("conflict message must describe the transport failure: %q", condition.Message)
		}
		return nil
	}
}
