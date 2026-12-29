package registryauth_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/containers/image/v5/pkg/sysregistriesv2"
	"github.com/containers/image/v5/types"
	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/pkg/userutil"
	"github.com/flightctl/flightctl/test/harness/containers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const trustRepo = "public/app"

var (
	untrustedCA = ContainSubstring("certificate signed by unknown authority")
	httpRefused = ContainSubstring("server gave HTTP response to HTTPS client")
)

var _ = Describe("Container registry trust and policy", Serial, func() {
	It("When endpoints need a private CA or insecure transport it should pull with delivered settings and honor authored policy", func(ctx SpecContext) {
		work := GinkgoT().TempDir()
		ca, caKey := newTestCA()
		tlsEndpoint := startAnonymousRegistry(ctx, work, ca, caKey)
		httpEndpoint := startAnonymousRegistry(ctx, work, nil, nil)
		// Host Podman has no registries configuration for either endpoint.
		configurePodmanPolicy(work, "")
		setStorage(work, "publisher")
		publisherCerts := filepath.Join(work, "publisher-certs")
		Expect(os.MkdirAll(publisherCerts, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(publisherCerts, "ca.crt"), ca, 0o600)).To(Succeed())
		tlsImage, httpImage := tlsEndpoint+"/"+trustRepo+":latest", httpEndpoint+"/"+trustRepo+":latest"
		tlsSubject := tlsEndpoint + "/" + trustRepo + "@" + publishTestImage(ctx, work, tlsImage, "--cert-dir", publisherCerts)
		httpSubject := httpEndpoint + "/" + trustRepo + "@" + publishTestImage(ctx, work, httpImage, "--tls-verify=false")

		logger := log.NewPrefixLogger("registry-trust-it")
		backoff := poll.Config{BaseDelay: 20 * time.Millisecond, Factor: 1, MaxSteps: 1}
		hostFactory := fileio.NewReadWriterFactory("")
		podman, err := client.NewPodmanFactory(logger, backoff, hostFactory)(v1beta1.CurrentProcessUsername)
		Expect(err).NotTo(HaveOccurred())
		var skopeo *client.Skopeo
		if _, err := exec.LookPath("skopeo"); err == nil {
			skopeo, err = client.NewSkopeoFactory(logger, hostFactory)(v1beta1.CurrentProcessUsername)
			Expect(err).NotTo(HaveOccurred())
		}

		root := filepath.Join(work, "device-root")
		account, err := userutil.LookupExecutionUser(v1beta1.CurrentProcessUsername)
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{account.HomeDir, dataDir, os.TempDir(), "/etc/containers"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o755)).To(Succeed())
		}
		const operatorMain = "unqualified-search-registries = []\n"
		Expect(os.WriteFile(filepath.Join(root, consts.ContainersRegistriesConfPath), []byte(operatorMain), 0o600)).To(Succeed())
		factory := fileio.NewReadWriterFactory(root)
		rw, err := factory(v1beta1.CurrentProcessUsername)
		Expect(err).NotTo(HaveOccurred())
		manager := registryconfig.NewManager(factory, dataDir)
		DeferCleanup(manager.Cleanup)
		resolver := dependency.NewPullConfigResolver(logger, factory, dependency.WithGeneratedConfigSource(manager))
		DeferCleanup(resolver.Cleanup)
		controller := config.NewController(rw, dataDir, logger)
		containerPull := dependency.PullConfigSpec{Paths: registryconfig.ContainerAuthPaths(account.HomeDir), OptionFn: client.WithPullSecret, UseDeliveredRegistryConfig: true}

		prepare := func(current, desired *v1beta1.DeviceSpec, store string) []client.ClientOption {
			setStorage(work, store)
			resolver.BeforeUpdate(desired)
			Expect(manager.BeforeUpdate(ctx, current, desired)).To(Succeed())
			return resolver.Options(containerPull)()
		}
		pull := func(image string, opts []client.ClientOption) error {
			if skopeo != nil {
				if _, err := skopeo.InspectDigest(ctx, image, opts...); err != nil {
					return err
				}
			}
			_, err := podman.Pull(ctx, image, opts...)
			return err
		}
		apply := func(current, desired *v1beta1.DeviceSpec) []string {
			outputs, err := manager.Sync(ctx, desired)
			Expect(err).NotTo(HaveOccurred())
			Expect(controller.Sync(ctx, current, desired, config.WithHandlerOutputPaths(outputs))).To(Succeed())
			Expect(manager.AfterUpdate(ctx, desired)).To(Succeed())
			return outputs
		}
		caPath := filepath.Join(consts.ContainersCertsDir, tlsEndpoint, "ca.crt")
		aggregate := consts.ContainersPolicyAggregatePath
		// Host Podman reads the host's certs.d, so native lookup against the
		// device root observes delivered trust in-process.
		nativeTrust := func() error {
			_, err := client.ListRegistryReferrers(ctx, rw, tlsSubject)
			return err
		}
		operatorDir := rw.PathFor(filepath.Dir(caPath))
		Expect(os.MkdirAll(operatorDir, 0o755)).To(Succeed())
		clientCert, clientKey := issueCertificate(ca, caKey, &x509.Certificate{
			SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "operator client"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		})
		Expect(os.WriteFile(filepath.Join(operatorDir, "client.cert"), clientCert, 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(operatorDir, "client.key"), clientKey, 0o600)).To(Succeed())

		By("failing without delivered settings")
		setStorage(work, "control")
		Expect(nativeTrust()).To(MatchError(untrustedCA))
		Expect(pull(httpImage, nil)).To(MatchError(httpRefused))

		By("installing the CA natively and passing insecure transport during preparation")
		delivered := &v1beta1.DeviceSpec{ConfigResources: &[]v1beta1.ConfigResource{
			anonymousResource(tlsEndpoint, v1beta1.RegistrySchemeHTTPS, false, ca),
			anonymousResource(httpEndpoint, v1beta1.RegistrySchemeHTTPS, true, nil),
		}}
		opts := prepare(&v1beta1.DeviceSpec{}, delivered, "delivered")
		provisional, err := rw.ReadFile(caPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(provisional).To(Equal(ca))
		Expect(nativeTrust()).To(Succeed(), "native lookup should combine the provisional CA with operator files")
		Expect(pull(httpImage, opts)).To(Succeed())
		Expect(rw.PathFor(aggregate)).NotTo(BeAnExistingFile())

		By("committing native trust and policy files")
		Expect(apply(&v1beta1.DeviceSpec{}, delivered)).To(ConsistOf(caPath, aggregate))
		installed, err := rw.ReadFile(caPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(installed).To(Equal(ca))
		Expect(nativeEndpointInsecure(rw, httpEndpoint)).To(BeTrue())
		Expect(nativeEndpointInsecure(rw, tlsEndpoint)).To(BeFalse())
		Expect(nativeTrust()).To(Succeed(), "native lookup should trust the committed CA")
		_, err = client.ListRegistryReferrers(ctx, rw, httpSubject)
		Expect(err).NotTo(HaveOccurred(), "native lookup should apply the committed insecure policy")

		By("withdrawing generated policy before pulls when policy is authored")
		const authoredPolicy = consts.ContainersRegistriesConfDir + "/10-local.conf"
		withPolicy := *delivered
		withPolicy.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: authoredPolicy, Content: "[[registry]]\nlocation = \"unrelated.example.com\"\n"}})
		Expect(err).NotTo(HaveOccurred())
		opts = prepare(delivered, &withPolicy, "authored-policy")
		Expect(rw.PathFor(aggregate)).NotTo(BeAnExistingFile())
		Expect(pull(httpImage, opts)).To(MatchError(httpRefused))
		Expect(nativeTrust()).To(Succeed())
		Expect(apply(delivered, &withPolicy)).To(ConsistOf(caPath))
		Expect(rw.PathFor(authoredPolicy)).To(BeAnExistingFile())
		Expect(rw.PathFor(aggregate)).NotTo(BeAnExistingFile())
		Expect(nativeEndpointInsecure(rw, httpEndpoint)).To(BeFalse())

		By("resuming generated policy after the authored policy is removed")
		prepare(&withPolicy, delivered, "resumed")
		Expect(apply(&withPolicy, delivered)).To(ConsistOf(caPath, aggregate))
		Expect(rw.PathFor(authoredPolicy)).NotTo(BeAnExistingFile())
		Expect(nativeEndpointInsecure(rw, httpEndpoint)).To(BeTrue())

		By("keeping verification when the endpoint no longer skips it")
		verified := &v1beta1.DeviceSpec{ConfigResources: &[]v1beta1.ConfigResource{
			anonymousResource(tlsEndpoint, v1beta1.RegistrySchemeHTTPS, false, ca),
			anonymousResource(httpEndpoint, v1beta1.RegistrySchemeHTTPS, false, nil),
		}}
		opts = prepare(delivered, verified, "verified")
		Expect(rw.PathFor(aggregate)).NotTo(BeAnExistingFile())
		Expect(pull(httpImage, opts)).To(MatchError(httpRefused))
		Expect(apply(delivered, verified)).To(ConsistOf(caPath))
		Expect(rw.PathFor(aggregate)).NotTo(BeAnExistingFile())

		By("removing trust with its last need")
		Expect(apply(verified, &v1beta1.DeviceSpec{})).To(BeEmpty())
		Expect(rw.PathFor(caPath)).NotTo(BeAnExistingFile())
		Expect(filepath.Join(operatorDir, "client.cert")).To(BeAnExistingFile())
		Expect(filepath.Join(operatorDir, "client.key")).To(BeAnExistingFile())
		main, err := rw.ReadFile(consts.ContainersRegistriesConfPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(main)).To(Equal(operatorMain))
	})
})

func anonymousResource(endpoint string, scheme v1beta1.RegistryConfigResourceScheme, skip bool, ca []byte) v1beta1.ConfigResource {
	reg := v1beta1.RegistryConfigResource{
		Name: "registry:" + endpoint, Registry: endpoint, Type: v1beta1.Registry, Scheme: scheme, SkipServerVerification: lo.ToPtr(skip),
		Access: []v1beta1.RegistryConfigAccess{{Scope: lo.ToPtr(""), Consumers: []v1beta1.RegistryConfigConsumer{{Type: v1beta1.Container}}}},
	}
	if ca != nil {
		reg.CaCrt = lo.ToPtr(base64.StdEncoding.EncodeToString(ca))
	}
	var resource v1beta1.ConfigResource
	Expect(resource.FromRegistryConfigResource(reg)).To(Succeed())
	return resource
}

// nativeEndpointInsecure reports the insecure setting containers/image
// resolves for endpoint from the registries configuration beneath rw's root.
func nativeEndpointInsecure(rw fileio.ReadWriter, endpoint string) bool {
	sysregistriesv2.InvalidateCache()
	reg, err := sysregistriesv2.FindRegistry(&types.SystemContext{
		SystemRegistriesConfPath:    rw.PathFor(consts.ContainersRegistriesConfPath),
		SystemRegistriesConfDirPath: rw.PathFor(consts.ContainersRegistriesConfDir),
	}, endpoint+"/"+trustRepo)
	Expect(err).NotTo(HaveOccurred())
	return reg != nil && reg.Insecure
}

func newTestCA() ([]byte, *ecdsa.PrivateKey) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "registry trust test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key
}

// startAnonymousRegistry starts a registry without authentication. With a CA it
// serves HTTPS using a certificate that CA signed; otherwise it serves only
// HTTP.
func startAnonymousRegistry(ctx context.Context, dir string, caPEM []byte, caKey *ecdsa.PrivateKey) string {
	req := testcontainers.ContainerRequest{
		Image:        "quay.io/flightctl/e2eregistry:2",
		ExposedPorts: []string{"5000/tcp"},
		WaitingFor:   wait.ForHTTP("/v2/").WithPort("5000/tcp").WithPollInterval(containerPollInterval),
	}
	if caPEM != nil {
		configureRegistryTLS(&req, dir, caPEM, caKey)
		req.WaitingFor = wait.ForHTTP("/v2/").WithPort("5000/tcp").WithTLS(true).WithAllowInsecure(true).WithPollInterval(containerPollInterval)
	}
	registry, err := containers.GenericStart(ctx, req, false)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(registry.Terminate)
	port, err := registry.MappedPort(ctx, "5000/tcp")
	Expect(err).NotTo(HaveOccurred())
	return "localhost:" + port.Port()
}

func configureRegistryTLS(req *testcontainers.ContainerRequest, dir string, ca []byte, key *ecdsa.PrivateKey, dnsNames ...string) {
	certPath, keyPath := serverCertificate(dir, ca, key, dnsNames...)
	if req.Env == nil {
		req.Env = make(map[string]string)
	}
	req.Env["REGISTRY_HTTP_TLS_CERTIFICATE"] = "/certs/registry.crt"
	req.Env["REGISTRY_HTTP_TLS_KEY"] = "/certs/registry.key"
	req.Files = append(req.Files,
		testcontainers.ContainerFile{HostFilePath: certPath, ContainerFilePath: "/certs/registry.crt", FileMode: 0o644},
		testcontainers.ContainerFile{HostFilePath: keyPath, ContainerFilePath: "/certs/registry.key", FileMode: 0o600},
	)
}

func serverCertificate(dir string, caPEM []byte, caKey *ecdsa.PrivateKey, dnsNames ...string) (string, string) {
	cert, key := issueCertificate(caPEM, caKey, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		DNSNames: append([]string{"localhost"}, dnsNames...), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	certPath, keyPath := filepath.Join(dir, "registry.crt"), filepath.Join(dir, "registry.key")
	Expect(os.WriteFile(certPath, cert, 0o600)).To(Succeed())
	Expect(os.WriteFile(keyPath, key, 0o600)).To(Succeed())
	return certPath, keyPath
}

// issueCertificate signs template with the CA and returns the PEM certificate
// and private key.
func issueCertificate(caPEM []byte, caKey *ecdsa.PrivateKey, template *x509.Certificate) ([]byte, []byte) {
	block, _ := pem.Decode(caPEM)
	caCert, err := x509.ParseCertificate(block.Bytes)
	Expect(err).NotTo(HaveOccurred())
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	der, err := x509.CreateCertificate(rand.Reader, template, caCert, &key.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// publishTestImage pushes a test image to ref and returns its manifest digest.
func publishTestImage(ctx context.Context, dir, ref string, transportArgs ...string) string {
	archivePath := filepath.Join(dir, "rootfs.tar")
	if _, err := os.Stat(archivePath); os.IsNotExist(err) {
		writeRootfsArchive(archivePath)
	}
	runner := executer.NewCommonExecuter()
	runPodman(ctx, runner, "import", archivePath, ref)
	digestFile, err := os.CreateTemp(dir, "digest-")
	Expect(err).NotTo(HaveOccurred())
	Expect(digestFile.Close()).To(Succeed())
	args := append([]string{"push", "--digestfile", digestFile.Name()}, transportArgs...)
	runPodman(ctx, runner, append(args, ref)...)
	digest, err := os.ReadFile(digestFile.Name())
	Expect(err).NotTo(HaveOccurred())
	return strings.TrimSpace(string(digest))
}
