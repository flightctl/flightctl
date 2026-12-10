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

func testAuthoredRegistryAuth(ctx SpecContext, source string) {
	const (
		user        = "registry-app"
		home        = "/var/home/registry-app"
		rootlessApp = "private-rootless"
	)
	harness := e2e.GetWorkerHarness()
	Expect(provisionRegistryUser(harness, user, home)).To(Succeed())
	harness, deviceID, scope := enrollRegistryDevice(ctx)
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
	publish := func(repository, user string) registryImage {
		image, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, repository, registry.URL+"/"+workloadBase, repository, "sleep", "3600")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(image.remove, registry.URL)
		Expect(image.checkAbsentAsUser(harness, user)).To(Succeed())
		return image
	}
	rootImage := publish(rootScope+"/initial", rootUser)
	rootlessImage := publish(rootlessScope+"/app", user)
	staleImage := publish(rootScope+"/new", rootUser)
	Expect(staleImage.checkFixtureCredentials(harness, endpoint)).To(Succeed())

	authScope := endpoint.HostPort + "/" + rootScope
	validAuth := authoredRegistryAuth(authScope, endpoint.AlternateUsername, endpoint.AlternatePassword)
	staleAuth := authoredRegistryAuth(authScope, endpoint.AlternateUsername, "wrong-"+endpoint.AlternatePassword)
	validConfig, staleConfig := sourceRegistryAuth(ctx, harness, source, validAuth, staleAuth)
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
	Expect(guestFileSHA256(ctx, harness, authFile) == digest.FromString(validAuth).Encoded()).To(BeTrue(), "authored auth bytes changed")
	_, err = harness.VM.RunSSHContext(ctx, []string{"sudo", "grep", "-Fq", "--", `'"` + endpoint.HostPort + `/` + rootlessScope + `"'`, rootlessAuth}, nil)
	Expect(err).NotTo(HaveOccurred(), "the generated auth file should include the rootless scope")
	generatedDigest := guestFileSHA256(ctx, harness, rootlessAuth)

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
	Expect(guestFileSHA256(ctx, harness, rootlessAuth) == generatedDigest).To(BeTrue(), "generated auth bytes changed after the failed update")
}

func authoredRegistryAuth(scope, user, password string) string {
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	return fmt.Sprintf("{\n  \"auths\": {\n    %q: { \"auth\": %q }\n  }\n}\n", scope, auth)
}

func sourceRegistryAuth(ctx SpecContext, harness *e2e.Harness, source, valid, stale string) (v1beta1.ConfigProviderSpec, v1beta1.ConfigProviderSpec) {
	GinkgoHelper()
	const configName = "registry-auth"
	name := "auth-" + harness.GetTestIDFromContext()
	var configs [2]v1beta1.ConfigProviderSpec
	switch source {
	case "inline":
		for i, content := range []string{valid, stale} {
			config, err := util.BuildInlineConfigSpec(configName, authFile, content, rootUser)
			Expect(err).NotTo(HaveOccurred())
			configs[i] = config
		}
	case "git":
		services, err := auxiliary.StartServices(ctx, []auxiliary.Service{auxiliary.ServiceGitServer})
		Expect(err).NotTo(HaveOccurred())
		git := services.GitServer
		server := e2e.GitServerConfig{Host: git.Host, Port: git.Port, User: "user"}
		keyPath, err := git.GetGitSSHPrivateKeyPath()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, filepath.Dir(string(keyPath)))
		key, err := git.GetGitSSHPrivateKey()
		Expect(err).NotTo(HaveOccurred())
		const directory = "configuration"
		file := filepath.Join(directory, strings.TrimPrefix(authFile, "/"))
		DeferCleanup(harness.DeleteGitRepositoryOnServer, server, keyPath, name)
		Expect(harness.CreateGitRepositoryOnServer(server, keyPath, name)).To(Succeed())
		for i, content := range []string{valid, stale} {
			Expect(harness.PushContentToGitServerRepo(server, keyPath, name, file, content, "Set fixture auth")).To(Succeed())
			sha, err := harness.GetRemoteHeadSHA(server, keyPath, name, "main")
			Expect(err).NotTo(HaveOccurred())
			config, err := util.BuildGitConfigSpec(configName, name, sha, "/"+directory)
			Expect(err).NotTo(HaveOccurred())
			configs[i] = config
		}
		Expect(harness.CreateRepositoryWithValidE2ECredentials(git.InternalHost, git.InternalPort, name, key)).To(Succeed())
	case "http":
		services, err := auxiliary.StartServices(ctx, []auxiliary.Service{auxiliary.ServiceFileServer})
		Expect(err).NotTo(HaveOccurred())
		server := services.FileServer
		DeferCleanup(os.RemoveAll, filepath.Join(server.DataDir, name))
		for i, content := range []string{valid, stale} {
			repo := name + "-" + strconv.Itoa(i+1)
			_, err := harness.SetupHTTPRepoWithContent(e2e.HTTPRepoSetupOpts{
				FileServer: server, RepoName: repo, FilePath: filepath.Join(name, strconv.Itoa(i+1)+".json"), Content: content,
			})
			Expect(err).NotTo(HaveOccurred())
			config, err := util.BuildHTTPConfigSpec(configName, repo, authFile, nil)
			Expect(err).NotTo(HaveOccurred())
			configs[i] = config
		}
	default:
		Fail("unsupported authored registry auth source: " + source)
	}
	return configs[0], configs[1]
}

// Poll only status and versions so spec diffs cannot log inline auth contents.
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

func guestFileSHA256(ctx SpecContext, harness *e2e.Harness, path string) string {
	GinkgoHelper()
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "sha256sum", path}, nil)
	Expect(err).NotTo(HaveOccurred())
	hash, _, _ := strings.Cut(out.String(), " ")
	Expect(hash).To(HaveLen(64))
	return hash
}
