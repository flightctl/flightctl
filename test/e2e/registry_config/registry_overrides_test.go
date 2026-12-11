package registry_config_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"
	"github.com/opencontainers/go-digest"
)

var _ = Describe("Registry configuration with authored auth", Label(registryLabel, "agent", "rootless"), func() {
	const (
		user        = "registry-app"
		home        = "/var/home/registry-app"
		rootlessApp = "private-rootless"
	)
	var harness *e2e.Harness
	var deviceID, scope string

	BeforeEach(func(ctx SpecContext) {
		harness = e2e.GetWorkerHarness()
		Expect(provisionRegistryUser(harness, user, home)).To(Succeed())
		var err error
		deviceID, scope, err = enrollRegistryDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
	})

	DescribeTable("uses authored auth without falling back to generated credentials", func(ctx SpecContext, source string) {
		rootlessAuth := filepath.Join(home, consts.ContainersAuthRelativePath)
		Expect(harness.PathDoesNotExistOnDevice(rootlessAuth)).To(Succeed())
		baseline, err := harness.GetCurrentDeviceRenderedVersion(deviceID)
		Expect(err).NotTo(HaveOccurred())

		By("Publishing separate private workloads and preparing two revisions of the authored auth file")
		rootScope, rootlessScope := scope+"/root", scope+"/rootless"
		endpoint := registry.Authenticated
		for name, namespace := range map[string]string{"root": rootScope, "rootless": rootlessScope} {
			Expect(createRegistryRepository(harness, name+"-"+harness.GetTestIDFromContext(), namespace, endpoint.HostPort,
				endpoint.Username, endpoint.Password, v1beta1.Read, true)).To(Succeed())
		}
		rootImage, err := publishAuthOverrideImage(ctx, harness, rootScope+"/initial", rootUser)
		Expect(err).NotTo(HaveOccurred())
		rootlessImage, err := publishAuthOverrideImage(ctx, harness, rootlessScope+"/app", user)
		Expect(err).NotTo(HaveOccurred())
		staleImage, err := publishAuthOverrideImage(ctx, harness, rootScope+"/new", rootUser)
		Expect(err).NotTo(HaveOccurred())
		Expect(staleImage.checkFixtureCredentials(harness, endpoint)).To(Succeed())

		authScope := endpoint.HostPort + "/" + rootScope
		validAuth := authoredRegistryAuth(authScope, endpoint.AlternateUsername, endpoint.AlternatePassword)
		staleAuth := authoredRegistryAuth(authScope, endpoint.AlternateUsername, "wrong-"+endpoint.AlternatePassword)
		validConfig, staleConfig, err := sourceRegistryAuth(ctx, harness, source, validAuth, staleAuth)
		Expect(err).NotTo(HaveOccurred())
		rootApp, err := e2e.NewContainerApplicationSpec(appName, rootImage.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		otherApp, err := e2e.NewContainerApplicationSpecWithRunAs(rootlessApp, rootlessImage.reference(), nil, nil, nil, nil, user)
		Expect(err).NotTo(HaveOccurred())

		By("Verifying that root uses the authored principal while the independent user uses generated auth")
		since := time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, func(device *v1beta1.Device) {
			setRegistryApps(rootApp, otherApp)(device)
			e2e.SetDeviceConfig(validConfig)(device)
		})).To(Succeed())
		applied := waitForAuthoredRegistryUpdate(ctx, harness, deviceID, baseline, false)
		Expect(harness.WaitForApplicationStatus(deviceID, appName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
		Expect(harness.WaitForApplicationStatus(deviceID, rootlessApp, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
		Expect(rootImage.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.AlternateUsername, "https")).To(Succeed())
		Expect(rootlessImage.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, "https")).To(Succeed())
		authoredDigest, err := guestFileSHA256(ctx, harness, authFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(authoredDigest).To(Equal(digest.FromString(validAuth).Encoded()), "authored auth bytes changed")
		_, err = harness.VM.RunSSHContext(ctx, []string{"sudo", "grep", "-Fq", "--", `'"` + endpoint.HostPort + `/` + rootlessScope + `"'`, rootlessAuth}, nil)
		Expect(err).NotTo(HaveOccurred(), "the generated auth file should include the rootless scope")
		generatedDigest, err := guestFileSHA256(ctx, harness, rootlessAuth)
		Expect(err).NotTo(HaveOccurred())

		By("Updating to a fresh root image with stale authored auth while keeping the enabled Repositories and rootless app")
		staleApp, err := e2e.NewContainerApplicationSpec(appName, staleImage.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		since = time.Now()
		Expect(harness.UpdateDeviceWithRetries(deviceID, func(device *v1beta1.Device) {
			setRegistryApps(staleApp, otherApp)(device)
			e2e.SetDeviceConfig(staleConfig)(device)
		})).To(Succeed())
		waitForAuthoredRegistryUpdate(ctx, harness, deviceID, applied, true)

		By("Checking ordinary pull failure with no working fallback and no disruption to the rootless workload")
		requests, err := endpoint.Requests(ctx, staleImage.repository, since)
		Expect(err).NotTo(HaveOccurred())
		Expect(requests).To(ContainElement(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
			"Method": Equal(http.MethodGet), "Path": Equal(staleImage.manifestPath()),
			"Username": Equal(endpoint.AlternateUsername), "Status": Equal(http.StatusUnauthorized),
		})))
		for _, request := range requests {
			if request.Method == http.MethodGet {
				Expect(request.Status).To(BeNumerically(">=", http.StatusBadRequest), "unexpected registry response: %+v", request)
				Expect(request.Username).NotTo(Equal(endpoint.Username), "unexpected generated credential attempt: %+v", request)
			}
		}
		Expect(staleImage.checkAbsent(harness)).To(Succeed())
		Expect(harness.WaitForApplicationStatus(deviceID, rootlessApp, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
		out, err := harness.RunShellAsUserOnVM(user, "podman ps -q --filter 'ancestor="+rootlessImage.reference()+"'")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).NotTo(BeEmpty(), "the unchanged rootless image should still be running")
		currentDigest, err := guestFileSHA256(ctx, harness, rootlessAuth)
		Expect(err).NotTo(HaveOccurred())
		Expect(currentDigest).To(Equal(generatedDigest), "generated auth bytes changed after the failed update")
	},
		Entry("from Inline config", "inline"),
		Entry("from Git config", "git"),
		Entry("from HTTP config", "http"),
	)
})

// publishAuthOverrideImage pushes a private fixture, registers its cleanup, and checks the workload user's image cache.
func publishAuthOverrideImage(ctx SpecContext, harness *e2e.Harness, repository, user string) (registryImage, error) {
	image, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, repository, registry.URL+"/"+workloadBase, repository, "sleep", "3600")
	if err != nil {
		return registryImage{}, err
	}
	DeferCleanup(image.remove, registry.URL)
	return image, image.checkAbsentAsUser(harness, user)
}

// authoredRegistryAuth builds auth.json content with credentials for a single registry scope.
func authoredRegistryAuth(scope, user, password string) string {
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	return fmt.Sprintf("{\n  \"auths\": {\n    %q: { \"auth\": %q }\n  }\n}\n", scope, auth)
}

// sourceRegistryAuth prepares valid and stale auth configurations from the same Inline, Git, or HTTP source type.
func sourceRegistryAuth(ctx SpecContext, harness *e2e.Harness, source, valid, stale string) (validConfig, staleConfig v1beta1.ConfigProviderSpec, err error) {
	const configName = "registry-auth"
	name := "auth-" + harness.GetTestIDFromContext()
	var configs [2]v1beta1.ConfigProviderSpec
	switch source {
	case "inline":
		for i, content := range []string{valid, stale} {
			config, err := util.BuildInlineConfigSpec(configName, authFile, content, rootUser)
			if err != nil {
				return validConfig, staleConfig, err
			}
			configs[i] = config
		}
	case "git":
		services, err := auxiliary.StartServices(ctx, []auxiliary.Service{auxiliary.ServiceGitServer})
		if err != nil {
			return validConfig, staleConfig, err
		}
		git := services.GitServer
		server := e2e.GitServerConfig{Host: git.Host, Port: git.Port, User: "user"}
		keyPath, err := git.GetGitSSHPrivateKeyPath()
		if err != nil {
			return validConfig, staleConfig, err
		}
		DeferCleanup(os.RemoveAll, filepath.Dir(string(keyPath)))
		key, err := git.GetGitSSHPrivateKey()
		if err != nil {
			return validConfig, staleConfig, err
		}
		const directory = "configuration"
		file := filepath.Join(directory, strings.TrimPrefix(authFile, "/"))
		DeferCleanup(harness.DeleteGitRepositoryOnServer, server, keyPath, name)
		if err := harness.CreateGitRepositoryOnServer(server, keyPath, name); err != nil {
			return validConfig, staleConfig, err
		}
		for i, content := range []string{valid, stale} {
			if err := harness.PushContentToGitServerRepo(server, keyPath, name, file, content, "Set fixture auth"); err != nil {
				return validConfig, staleConfig, err
			}
			sha, err := harness.GetRemoteHeadSHA(server, keyPath, name, "main")
			if err != nil {
				return validConfig, staleConfig, err
			}
			config, err := util.BuildGitConfigSpec(configName, name, sha, "/"+directory)
			if err != nil {
				return validConfig, staleConfig, err
			}
			configs[i] = config
		}
		if err := harness.CreateRepositoryWithValidE2ECredentials(git.InternalHost, git.InternalPort, name, key); err != nil {
			return validConfig, staleConfig, err
		}
	case "http":
		services, err := auxiliary.StartServices(ctx, []auxiliary.Service{auxiliary.ServiceFileServer})
		if err != nil {
			return validConfig, staleConfig, err
		}
		server := services.FileServer
		DeferCleanup(os.RemoveAll, filepath.Join(server.DataDir, name))
		for i, content := range []string{valid, stale} {
			repo := name + "-" + strconv.Itoa(i+1)
			_, err := harness.SetupHTTPRepoWithContent(e2e.HTTPRepoSetupOpts{
				FileServer: server, RepoName: repo, FilePath: filepath.Join(name, strconv.Itoa(i+1)+".json"), Content: content,
			})
			if err != nil {
				return validConfig, staleConfig, err
			}
			config, err := util.BuildHTTPConfigSpec(configName, repo, authFile, nil)
			if err != nil {
				return validConfig, staleConfig, err
			}
			configs[i] = config
		}
	default:
		return validConfig, staleConfig, fmt.Errorf("unsupported authored registry auth source: %s", source)
	}
	return configs[0], configs[1], nil
}

// waitForAuthoredRegistryUpdate confirms the expected apply or prefetch failure
// using status and version checks that keep inline auth contents out of test diffs.
func waitForAuthoredRegistryUpdate(ctx SpecContext, harness *e2e.Harness, deviceID string, baseline int, failure bool) int {
	GinkgoHelper()
	var applied int
	Eventually(ctx, func(g Gomega) {
		device, err := harness.GetDevice(deviceID)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(device.Status).NotTo(BeNil())
		desired, err := strconv.Atoi(device.Version())
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(desired).To(BeNumerically(">", baseline))
		valid := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceSpecValid)
		g.Expect(valid != nil && valid.Status == v1beta1.ConditionStatusTrue).To(BeTrue(), "desired spec should render successfully")
		applied, err = e2e.GetRenderedVersion(device)
		g.Expect(err).NotTo(HaveOccurred())
		if failure {
			condition := v1beta1.FindStatusCondition(device.Status.Conditions, v1beta1.ConditionTypeDeviceUpdating)
			g.Expect(condition != nil && condition.Status == v1beta1.ConditionStatusFalse && condition.Reason == string(v1beta1.UpdateStateError)).To(BeTrue(), "expected an update failure")
			g.Expect(strings.Contains(condition.Message, "prefetch failed") || strings.Contains(condition.Message, "authentication failed")).To(BeTrue(), "expected a registry pull failure")
			g.Expect(applied).To(Equal(baseline))
			g.Expect(device.Status.Summary.Status).To(Equal(v1beta1.DeviceSummaryStatusOnline))
		} else {
			g.Expect(applied).To(Equal(desired))
		}
	}).WithTimeout(util.DURATION_TIMEOUT).WithPolling(util.POLLING).Should(Succeed())
	return applied
}

// guestFileSHA256 hashes a file on the guest so callers can compare it without reading its contents.
func guestFileSHA256(ctx SpecContext, harness *e2e.Harness, path string) (string, error) {
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "sha256sum", path}, nil)
	if err != nil {
		return "", err
	}
	hash, _, _ := strings.Cut(out.String(), " ")
	if err := digest.SHA256.Validate(hash); err != nil {
		return "", fmt.Errorf("invalid SHA-256 for %s: %w", path, err)
	}
	return hash, nil
}
