package registry_config_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

var _ = Describe("Registry trust and transport", Label(registryLabel, "agent"), func() {
	var deviceID, scope string

	BeforeEach(func(ctx SpecContext) {
		var err error
		deviceID, scope, err = enrollRegistryDevice(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
	})

	It("pulls anonymously with a delivered CA, insecure TLS, and HTTP fallback", func(ctx SpecContext) {
		cases := []struct {
			name, scheme string
			deliverCA    bool
			endpoint     auxiliary.AnonymousEndpoint
			image        registryImage
		}{
			{name: "custom-ca", scheme: registryHTTPS, deliverCA: true},
			{name: "insecure-tls", scheme: registryHTTPS},
			{name: "insecure-http", scheme: registryHTTP},
		}

		By("Starting scoped listeners and probing each one without changing guest trust")
		Expect(harness.PathDoesNotExistOnDevice(consts.ContainersPolicyAggregatePath)).To(Succeed())
		var apps []v1beta1.ApplicationProviderSpec
		var insecureEndpoints []string
		for i := range cases {
			tc := &cases[i]
			endpoint, err := registry.StartAnonymousEndpoint(ctx, tc.scheme == registryHTTPS)
			Expect(err).NotTo(HaveOccurred(), "start the %s registry listener", tc.name)
			DeferCleanup(endpoint.Terminate)
			tc.endpoint = endpoint
			Expect(harness.PathDoesNotExistOnDevice(registryCAPath(endpoint.HostPort))).To(Succeed())
			Expect(checkInitialRegistryTransport(ctx, harness, endpoint.HostPort, tc.scheme)).To(Succeed())

			repository := scope + "/" + tc.name
			image, err := publishRegistryWorkload(ctx, repository)
			Expect(err).NotTo(HaveOccurred())
			image.endpoint = endpoint.HostPort
			tc.image = image
			Expect(checkPodmanImageOnVM(harness, rootUser, image.reference(), false)).To(Succeed())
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
		Expect(harness.SetDeviceApplications(deviceID, &apps)).To(Succeed())

		By("Verifying anonymous device downloads over the expected transports and committed native files")
		for _, tc := range cases {
			Expect(harness.WaitForApplicationStatus(deviceID, tc.name, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(tc.image.checkPull(ctx, tc.endpoint.RegistryEndpoint, since, "", tc.scheme)).To(Succeed())
			caPath := registryCAPath(tc.endpoint.HostPort)
			if tc.deliverCA {
				Expect(checkDeliveredRegistryCA(ctx, harness, tc.endpoint)).To(Succeed())
				url := registryHTTPS + "://" + tc.endpoint.HostPort
				Expect(probeRegistry(ctx, harness, url, curlCertificateVerifyError, 0)).To(Succeed())
				Expect(probeRegistry(ctx, harness, url, 0, http.StatusOK, "--cacert", caPath)).To(Succeed())
			} else {
				Expect(harness.PathDoesNotExistOnDevice(caPath)).To(Succeed())
			}
		}
		configuredEndpoints, err := insecurePolicyEndpoints(ctx, harness)
		Expect(err).NotTo(HaveOccurred())
		Expect(configuredEndpoints).To(ConsistOf(insecureEndpoints))
		Expect(harness.PathDoesNotExistOnDevice(authFile)).To(Succeed())
	})

	It("withdraws generated registry policy when an authored drop-in is added", func(ctx SpecContext) {
		endpoint := registry.Authenticated
		const authoredPath = consts.ContainersRegistriesConfDir + "/10-test.conf"
		const authoredPolicy = "[[registry]]\nlocation = \"unused.example.test\"\nblocked = true\n"
		Expect(harness.PathDoesNotExistOnDevice(authoredPath)).To(Succeed())
		Expect(harness.PathDoesNotExistOnDevice(consts.ContainersPolicyAggregatePath)).To(Succeed())

		By("Establishing generated insecure policy and auth on a TLS endpoint the guest already trusts")
		Expect(probeRegistry(ctx, harness, registryHTTPS+"://"+endpoint.HostPort, 0, http.StatusUnauthorized)).To(Succeed())
		auth, err := dockerRegistryAuth(endpoint.Username, endpoint.Password)
		Expect(err).NotTo(HaveOccurred())
		Expect(createOCIRegistryRepository(harness, "policy-"+harness.GetTestIDFromContext(), v1beta1.OciRepoSpec{
			Registry: endpoint.HostPort, Namespace: &scope, OciAuth: auth, AccessMode: lo.ToPtr(v1beta1.Read),
			Scheme: lo.ToPtr(v1beta1.Https), SkipServerVerification: lo.ToPtr(true), DevicePullAccess: lo.ToPtr(true),
		})).To(Succeed())

		for _, phase := range []string{"generated", "authored"} {
			repository := scope + "/" + phase
			image, err := publishRegistryWorkload(ctx, repository)
			Expect(err).NotTo(HaveOccurred())
			Expect(checkPodmanImageOnVM(harness, rootUser, image.reference(), false)).To(Succeed())
			app, err := e2e.NewContainerApplicationSpec(appName, image.reference(), nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			update := setRegistryApps(app)
			if phase == "authored" {
				By("Adding an unrelated authored drop-in and updating to a fresh digest in the same Repository scope")
				config, err := util.BuildInlineConfigSpec("registry-policy", authoredPath, authoredPolicy, rootUser)
				Expect(err).NotTo(HaveOccurred())
				authoredUpdate := registryDeviceUpdate{apps: []v1beta1.ApplicationProviderSpec{app}, config: config}
				update = authoredUpdate.apply
			}
			since := time.Now()
			Expect(harness.UpdateDeviceAndWaitForVersion(deviceID, update)).To(Succeed())
			Expect(harness.WaitForApplicationStatus(deviceID, appName, v1beta1.ApplicationStatusRunning, util.TIMEOUT, util.POLLING)).To(Succeed())
			Expect(image.checkPull(ctx, endpoint.RegistryEndpoint, since, endpoint.Username, registryHTTPS)).To(Succeed())
			Expect(checkPodmanContainersRunning(harness, rootUser, image.reference(), true)).To(Succeed(), "the app should run the new image")
			Expect(harness.PathExistsOnDevice(authFile)).To(Succeed(), "generated auth should remain independent of policy")
			if phase == "generated" {
				configuredEndpoints, err := insecurePolicyEndpoints(ctx, harness)
				Expect(err).NotTo(HaveOccurred())
				Expect(configuredEndpoints).To(ConsistOf(endpoint.HostPort))
			} else {
				out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "cat", authoredPath}, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(out.String()).To(Equal(authoredPolicy))
				Expect(harness.PathDoesNotExistOnDevice(consts.ContainersPolicyAggregatePath)).To(Succeed())
			}
		}
	})
})

// registryCAPath is the guest's native CA bundle path for the registry endpoint.
func registryCAPath(endpoint string) string {
	return filepath.Join(consts.ContainersCertsDir, endpoint, "ca.crt")
}

// checkDeliveredRegistryCA compares the guest's scoped CA with the fixture's certificate.
func checkDeliveredRegistryCA(ctx SpecContext, harness *e2e.Harness, endpoint auxiliary.AnonymousEndpoint) error {
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "cat", registryCAPath(endpoint.HostPort)}, nil)
	if err != nil {
		return err
	}
	delivered, err := crypto.ParseCertificatePEM(out.Bytes())
	if err != nil {
		return err
	}
	fixture, err := crypto.ParseCertificatePEM(endpoint.CA)
	if err != nil {
		return err
	}
	if got, want := digest.FromBytes(delivered.Raw), digest.FromBytes(fixture.Raw); got != want {
		return fmt.Errorf("registry %s CA fingerprint: got %s, want %s", endpoint.HostPort, got, want)
	}
	return nil
}

// checkInitialRegistryTransport confirms that the anonymous listener is reachable but requires the intended policy.
func checkInitialRegistryTransport(ctx SpecContext, harness *e2e.Harness, endpoint, scheme string) error {
	httpsURL := registryHTTPS + "://" + endpoint
	if scheme == registryHTTPS {
		if err := probeRegistry(ctx, harness, httpsURL, curlCertificateVerifyError, 0); err != nil {
			return err
		}
		return probeRegistry(ctx, harness, httpsURL, 0, http.StatusOK, "--insecure")
	}
	if err := probeRegistry(ctx, harness, httpsURL, curlTLSHandshakeFailure, 0); err != nil {
		return err
	}
	return probeRegistry(ctx, harness, registryHTTP+"://"+endpoint, 0, http.StatusOK)
}

// probeRegistry checks transport using only /v2/, leaving the image cache untouched.
// The expected HTTP status is used only when curl should exit successfully.
func probeRegistry(ctx SpecContext, harness *e2e.Harness, url string, exitCode, statusCode int, options ...string) error {
	args := []string{"sudo", "curl", "-q", "--silent", "--show-error", "--noproxy", "'*'", "--max-time", "10", "--output", "/dev/null", "--write-out", "'%{http_code}'"}
	args = append(args, options...)
	out, err := harness.VM.RunSSHContext(ctx, append(args, "'"+url+"/v2/'"), nil)
	if exitCode == 0 {
		if err != nil {
			return err
		}
		if out.String() != strconv.Itoa(statusCode) {
			return fmt.Errorf("registry %s returned HTTP %q, want %d", url, out.String(), statusCode)
		}
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != exitCode {
		return fmt.Errorf("registry %s: expected curl exit %d, got %v", url, exitCode, err)
	}
	return nil
}

// insecurePolicyEndpoints reads the generated policy and requires every listed endpoint to be insecure.
func insecurePolicyEndpoints(ctx SpecContext, harness *e2e.Harness) ([]string, error) {
	out, err := harness.VM.RunSSHContext(ctx, []string{"sudo", "cat", consts.ContainersPolicyAggregatePath}, nil)
	if err != nil {
		return nil, err
	}
	dir := GinkgoT().TempDir()
	path := filepath.Join(dir, "registries.conf")
	if err := os.WriteFile(path, out.Bytes(), 0600); err != nil {
		return nil, err
	}
	entries, err := sysregistriesv2.GetRegistries(&types.SystemContext{SystemRegistriesConfPath: path, SystemRegistriesConfDirPath: dir})
	if err != nil {
		return nil, err
	}
	var insecure []string
	for _, entry := range entries {
		if !entry.Insecure {
			return nil, fmt.Errorf("registry %s in generated policy is not insecure", entry.Location)
		}
		insecure = append(insecure, entry.Location)
	}
	return insecure, nil
}
