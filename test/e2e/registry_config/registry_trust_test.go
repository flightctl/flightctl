package registry_config_test

import (
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/containers/image/v5/pkg/sysregistriesv2"
	"github.com/containers/image/v5/types"
	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/crypto"
	"github.com/flightctl/flightctl/test/e2e/infra/auxiliary"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/util"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/go-digest"
	"github.com/samber/lo"
)

const (
	curlTLSHandshakeFailure    = 35
	curlCertificateVerifyError = 60
)

func testRegistryTransport(ctx SpecContext) {
	harness, deviceID, scope := enrollRegistryDevice(ctx)
	cases := []struct {
		name, scheme string
		deliverCA    bool
		endpoint     auxiliary.AnonymousEndpoint
		image        registryImage
	}{
		{name: "custom-ca", scheme: "https", deliverCA: true},
		{name: "insecure-tls", scheme: "https"},
		{name: "insecure-http", scheme: "http"},
	}

	By("Starting scoped listeners and probing each one without changing guest trust")
	Expect(harness.PathDoesNotExistOnDevice(consts.ContainersPolicyAggregatePath)).To(Succeed())
	var apps []v1beta1.ApplicationProviderSpec
	var insecureEndpoints []string
	for i := range cases {
		tc := &cases[i]
		useTLS := tc.scheme == "https"
		endpoint, err := registry.StartAnonymousEndpoint(ctx, useTLS)
		Expect(err).NotTo(HaveOccurred(), "start the %s registry listener", tc.name)
		DeferCleanup(endpoint.Terminate)
		tc.endpoint = endpoint
		Expect(harness.PathDoesNotExistOnDevice(registryCAPath(endpoint.HostPort))).To(Succeed())
		if useTLS {
			probeRegistry(ctx, harness, "https://"+endpoint.HostPort, curlCertificateVerifyError, "")
			probeRegistry(ctx, harness, "https://"+endpoint.HostPort, 0, "200", "--insecure")
		} else {
			probeRegistry(ctx, harness, "https://"+endpoint.HostPort, curlTLSHandshakeFailure, "")
			probeRegistry(ctx, harness, "http://"+endpoint.HostPort, 0, "200")
		}

		repository := scope + "/" + tc.name
		image, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, repository, registry.URL+"/"+workloadBase, repository, "sleep", "3600")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(image.remove, registry.URL)
		image.endpoint = endpoint.HostPort
		tc.image = image
		Expect(image.checkAbsent(harness)).To(Succeed())
		spec := v1beta1.OciRepoSpec{
			Registry: endpoint.HostPort, Repository: &repository, AccessMode: lo.ToPtr(v1beta1.Read),
			Scheme: lo.ToPtr(v1beta1.Https), SkipServerVerification: lo.ToPtr(!tc.deliverCA), DevicePullAccess: lo.ToPtr(true),
		}
		if tc.deliverCA {
			spec.CaCrt = lo.ToPtr(base64.StdEncoding.EncodeToString(endpoint.CA))
		} else {
			insecureEndpoints = append(insecureEndpoints, endpoint.HostPort)
		}
		Expect(createOCIRegistryRepository(harness, tc.name+"-"+harness.GetTestIDFromContext(), spec)).To(Succeed())
		app, err := e2e.NewContainerApplicationSpec(tc.name, image.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		apps = append(apps, app)
	}

	By("Applying all three uncached workloads in a single update")
	since := time.Now()
	Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, setRegistryApps(apps...))).To(Succeed())

	By("Verifying anonymous device downloads over the expected transports and committed native files")
	for _, tc := range cases {
		Expect(harness.WaitForApplicationStatus(deviceID, tc.name, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
		Expect(tc.image.checkPull(ctx, tc.endpoint.RegistryEndpoint, since, "", tc.scheme)).To(Succeed())
		caPath := registryCAPath(tc.endpoint.HostPort)
		if tc.deliverCA {
			verifyDeliveredRegistryCA(ctx, harness, tc.endpoint)
			probeRegistry(ctx, harness, "https://"+tc.endpoint.HostPort, curlCertificateVerifyError, "")
			probeRegistry(ctx, harness, "https://"+tc.endpoint.HostPort, 0, "200", "--cacert", caPath)
		} else {
			Expect(harness.PathDoesNotExistOnDevice(caPath)).To(Succeed())
		}
	}
	verifyInsecurePolicy(ctx, harness, insecureEndpoints...)
	Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
}

func testAuthoredRegistryPolicy(ctx SpecContext) {
	harness, deviceID, scope := enrollRegistryDevice(ctx)
	endpoint := registry.Authenticated
	const authoredPath = consts.ContainersRegistriesConfDir + "/10-test.conf"
	const authoredPolicy = "[[registry]]\nlocation = \"unused.example.test\"\nblocked = true\n"
	Expect(harness.PathDoesNotExistOnDevice(authoredPath)).To(Succeed())
	Expect(harness.PathDoesNotExistOnDevice(consts.ContainersPolicyAggregatePath)).To(Succeed())

	By("Establishing generated insecure policy and auth on a TLS endpoint the guest already trusts")
	probeRegistry(ctx, harness, "https://"+endpoint.HostPort, 0, "401")
	auth, err := dockerRegistryAuth(endpoint.Username, endpoint.Password)
	Expect(err).NotTo(HaveOccurred())
	Expect(createOCIRegistryRepository(harness, "policy-"+harness.GetTestIDFromContext(), v1beta1.OciRepoSpec{
		Registry: endpoint.HostPort, Namespace: &scope, OciAuth: auth, AccessMode: lo.ToPtr(v1beta1.Read),
		Scheme: lo.ToPtr(v1beta1.Https), SkipServerVerification: lo.ToPtr(true), DevicePullAccess: lo.ToPtr(true),
	})).To(Succeed())

	for _, phase := range []string{"generated", "authored"} {
		repository := scope + "/" + phase
		image, err := publishRegistryImage(ctx, GinkgoT().TempDir(), registry, repository, registry.URL+"/"+workloadBase, repository, "sleep", "3600")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(image.remove, registry.URL)
		Expect(image.checkAbsent(harness)).To(Succeed())
		app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		update := setRegistryApps(app)
		if phase == "authored" {
			By("Adding an unrelated authored drop-in and updating to a fresh digest in the same Repository scope")
			config, err := util.BuildInlineConfigSpec("registry-policy", authoredPath, authoredPolicy, rootUser)
			Expect(err).NotTo(HaveOccurred())
			update = func(device *v1beta1.Device) {
				setRegistryApps(app)(device)
				device.Spec.Config = &[]v1beta1.ConfigProviderSpec{config}
			}
		}
		since := time.Now()
		Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, update)).To(Succeed())
		Expect(harness.WaitForApplicationStatus(deviceID, appName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
		Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, "https")).To(Succeed())
		out, err := harness.RunShellAsUserOnVM(rootUser, "podman ps -q --filter 'ancestor="+image.reference()+"'")
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(out)).NotTo(BeEmpty(), "the app should run the new image")
		_, err = harness.VM.RunSSHContext(ctx, []string{"sudo", "test", "-f", authFile}, nil)
		Expect(err).NotTo(HaveOccurred(), "generated auth should remain independent of policy")
		if phase == "generated" {
			verifyInsecurePolicy(ctx, harness, endpoint.HostPort)
		} else {
			out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "cat", authoredPath}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(out.String()).To(Equal(authoredPolicy))
			Expect(harness.PathDoesNotExistOnDevice(consts.ContainersPolicyAggregatePath)).To(Succeed())
		}
	}
}

func registryCAPath(endpoint string) string {
	return filepath.Join(consts.ContainersCertsDir, endpoint, "ca.crt")
}

func verifyDeliveredRegistryCA(ctx SpecContext, harness *e2e.Harness, endpoint auxiliary.AnonymousEndpoint) {
	GinkgoHelper()
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "cat", registryCAPath(endpoint.HostPort)}, nil)
	Expect(err).NotTo(HaveOccurred())
	delivered, err := crypto.ParseCertificatePEM(out.Bytes())
	Expect(err).NotTo(HaveOccurred())
	fixture, err := crypto.ParseCertificatePEM(endpoint.CA)
	Expect(err).NotTo(HaveOccurred())
	Expect(digest.FromBytes(delivered.Raw)).To(Equal(digest.FromBytes(fixture.Raw)))
}

// probeRegistry checks transport using only /v2/, leaving the image cache untouched.
func probeRegistry(ctx SpecContext, harness *e2e.Harness, url string, exitCode int, statusCode string, options ...string) {
	GinkgoHelper()
	args := []string{"sudo", "curl", "-q", "--silent", "--show-error", "--noproxy", "'*'", "--max-time", "10", "--output", "/dev/null", "--write-out", "'%{http_code}'"}
	args = append(args, options...)
	out, err := harness.VM.RunSSHContext(ctx, append(args, "'"+url+"/v2/'"), nil)
	if exitCode == 0 {
		Expect(err).NotTo(HaveOccurred())
		Expect(out.String()).To(Equal(statusCode))
		return
	}
	var exit *exec.ExitError
	Expect(errors.As(err, &exit)).To(BeTrue(), "expected curl failure for %s, got %v", url, err)
	Expect(exit.ExitCode()).To(Equal(exitCode), "unexpected curl failure for %s: %v", url, err)
}

func verifyInsecurePolicy(ctx SpecContext, harness *e2e.Harness, endpoints ...string) {
	GinkgoHelper()
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "cat", consts.ContainersPolicyAggregatePath}, nil)
	Expect(err).NotTo(HaveOccurred())
	dir := GinkgoT().TempDir()
	path := filepath.Join(dir, "registries.conf")
	Expect(os.WriteFile(path, out.Bytes(), 0600)).To(Succeed())
	entries, err := sysregistriesv2.GetRegistries(&types.SystemContext{SystemRegistriesConfPath: path, SystemRegistriesConfDirPath: dir})
	Expect(err).NotTo(HaveOccurred())
	var insecure []string
	for _, entry := range entries {
		Expect(entry.Insecure).To(BeTrue(), "registry %s in generated policy", entry.Location)
		insecure = append(insecure, entry.Location)
	}
	Expect(insecure).To(ConsistOf(endpoints))
}
