package registryauth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	"github.com/flightctl/flightctl/internal/agent/device/delta"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	osprovider "github.com/flightctl/flightctl/internal/agent/device/os"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/agent/device/resource"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/container"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/samber/lo"
	"github.com/testcontainers/testcontainers-go"
	"go.uber.org/mock/gomock"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
)

const (
	osTargetRepo = "systems/target"
	osDeltaRepo  = "updates/delta"
	osSource     = "localhost/systems/source:v1"
)

var osSourceDigest = digest.FromString(osSource)

type osPullCase struct {
	deltaTag     string
	appliesDelta bool
	authored     bool
}

var _ = Describe("OS registry configuration", Serial, func() {
	DescribeTable("When an OS image needs preparation", func(ctx SpecContext, tc osPullCase) {
		_, err := exec.LookPath("skopeo")
		Expect(err).NotTo(HaveOccurred(), "OS registry integration requires Skopeo")
		work := GinkgoT().TempDir()
		tmpDir := filepath.Join(work, "tmp")
		Expect(os.Mkdir(tmpDir, 0o700)).To(Succeed())
		GinkgoT().Setenv("TMPDIR", tmpDir)
		configurePodmanPolicy(work, "")
		setStorage(work, "publisher")
		publisher := executer.NewCommonExecuter()
		ca, caKey := newTestCA()
		targetPassword := rand.Text()
		targetRegistry, targetEndpoint := startPrivateRegistry(ctx, work, targetPassword, ca, caKey)
		certDir := filepath.Join(work, "publisher-certs")
		Expect(os.Mkdir(certDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(certDir, "ca.crt"), ca, 0o600)).To(Succeed())
		authFile := publisherAuthFile(work, targetEndpoint, targetPassword)
		target := targetEndpoint + "/" + osTargetRepo + ":latest"
		targetDigest := publishTestImage(ctx, work, target, "--authfile", authFile, "--cert-dir", certDir)
		desired := &v1beta1.DeviceSpec{Os: &v1beta1.DeviceOsSpec{Image: target}}
		resources := []v1beta1.ConfigResource{osRegistryResource(targetEndpoint, osTargetRepo, targetPassword, ca)}
		if tc.deltaTag != "" {
			manifest, stderr, code := publisher.ExecuteWithContext(ctx, "skopeo", "inspect", "--raw", "docker://"+target, "--authfile", authFile, "--cert-dir", certDir)
			Expect(code).To(BeZero(), "%s", stderr)
			deltaPassword := rand.Text()
			deltaRegistry, endpoint := startRegistry(ctx, work, deltaPassword)
			repo := endpoint + "/" + osDeltaRepo
			publishOSDelta(ctx, repo, deltaPassword, ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageManifest, Digest: digest.Digest(targetDigest), Size: int64(len(manifest)),
			}, filepath.Join(work, "rootfs.tar"))
			resources = append(resources, osRegistryResource(endpoint, osDeltaRepo, deltaPassword, nil))
			desired.Os.DeltaImage = lo.ToPtr(repo + ":" + tc.deltaTag)
			before := readRegistryLogs(ctx, deltaRegistry)
			DeferCleanup(func(ctx SpecContext) {
				pullLogs := registryPullLogs(ctx, deltaRegistry, before)
				assertAuthorizedPull(pullLogs, "/v2/"+osDeltaRepo+"/manifests/"+tc.deltaTag)
				if tc.appliesDelta {
					assertAuthorizedPull(pullLogs, "/v2/"+osDeltaRepo+"/blobs/")
				}
			})
		}
		desired.ConfigResources = &resources
		if tc.authored {
			desired.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: consts.OSTreeAuthPath, Content: "{ \"auths\": {} }\n"}})
			Expect(err).NotTo(HaveOccurred())
		}
		before := readRegistryLogs(ctx, targetRegistry)
		setStorage(work, "device")
		prepareOSImage(ctx, work, desired, targetDigest, tc)
		if !tc.authored {
			assertAuthorizedPull(registryPullLogs(ctx, targetRegistry, before), "/v2/"+osTargetRepo+"/manifests/")
		}
	},
		Entry("it should pull the full image with scoped credentials and the delivered CA", osPullCase{}),
		Entry("it should download a separately hosted delta and stage it under the target registry name", osPullCase{deltaTag: "latest", appliesDelta: true}),
		Entry("it should fall back to the private full image when the hint is missing", osPullCase{deltaTag: "missing"}),
		Entry("it should fail without falling back when authored credentials are incomplete", osPullCase{authored: true}),
	)
})

func prepareOSImage(ctx SpecContext, work string, desired *v1beta1.DeviceSpec, targetDigest string, tc osPullCase) {
	logger := log.NewPrefixLogger("os-registry-it")
	backoff := poll.Config{BaseDelay: 20 * time.Millisecond, Factor: 1, MaxSteps: 1}
	hostFactory := fileio.NewReadWriterFactory("")
	hostRW, err := hostFactory(v1beta1.CurrentProcessUsername)
	Expect(err).NotTo(HaveOccurred())
	podmanFactory := client.NewPodmanFactory(logger, backoff, hostFactory)
	podman, err := podmanFactory(v1beta1.CurrentProcessUsername)
	Expect(err).NotTo(HaveOccurred())
	skopeoFactory := client.NewSkopeoFactory(logger, hostFactory)
	skopeo, err := skopeoFactory(v1beta1.CurrentProcessUsername)
	Expect(err).NotTo(HaveOccurred())

	root := filepath.Join(work, "device-root")
	for _, dir := range []string{dataDir, os.TempDir(), "/etc/containers"} {
		Expect(os.MkdirAll(filepath.Join(root, dir), 0o755)).To(Succeed())
	}
	factory := fileio.NewReadWriterFactory(root)
	rw, err := factory(v1beta1.CurrentProcessUsername)
	Expect(err).NotTo(HaveOccurred())
	// Expose the simulated device's native trust files through the host tools' isolated home lookup.
	home, err := os.UserHomeDir()
	Expect(err).NotTo(HaveOccurred())
	// Podman 5 looks beneath HOME and Podman 6 beneath XDG_CONFIG_HOME; configurePodmanPolicy isolates both.
	configRoots := []string{filepath.Join(home, ".config")}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" && xdg != configRoots[0] {
		configRoots = append(configRoots, xdg)
	}
	for _, dir := range configRoots {
		configDir := filepath.Join(dir, "containers")
		Expect(os.MkdirAll(configDir, 0o700)).To(Succeed())
		certsLink := filepath.Join(configDir, "certs.d")
		target := rw.PathFor(consts.ContainersCertsDir)
		if existing, err := os.Readlink(certsLink); err == nil && existing == target {
			continue
		}
		Expect(os.Symlink(target, certsLink)).To(Succeed())
	}
	registry := registryconfig.NewManager(factory, dataDir)
	DeferCleanup(registry.Cleanup)
	resolver := dependency.NewPullConfigResolver(logger, factory, dependency.WithGeneratedConfigSource(registry))
	DeferCleanup(resolver.Cleanup)
	manager := osManagerForPull(logger, resolver, hostRW, podman, skopeo, desired, targetDigest, tc)
	prefetch := dependency.NewPrefetchManager(logger, podmanFactory, skopeoFactory, nil, rw,
		util.Duration(25*time.Second), resource.NewManager(logger, nil, v1beta1.OsModeImage), backoff)
	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		prefetch.Run(workerCtx)
	}()
	DeferCleanup(func() {
		prefetch.Cleanup()
		cancel()
		Eventually(done).Should(BeClosed())
	})

	current := &v1beta1.DeviceSpec{}
	resolver.BeforeUpdate(desired)
	Expect(registry.BeforeUpdate(ctx, current, desired)).To(Succeed())
	Expect(manager.BeforeUpdate(ctx, current, desired)).To(Succeed())
	prefetch.RegisterOCICollector(manager)
	var pullErr error
	Eventually(func() bool {
		pullErr = prefetch.BeforeUpdate(ctx, current, desired)
		return !errors.Is(pullErr, deviceerrors.ErrPrefetchNotReady)
	}, 45*time.Second, 100*time.Millisecond).Should(BeTrue())
	live := rw.PathFor(consts.OSTreeAuthPath)
	Expect(live).NotTo(BeAnExistingFile())
	if tc.authored {
		Expect(pullErr).To(MatchError(deviceerrors.ErrAuthenticationFailed))
		Expect(podman.ImageExists(ctx, desired.Os.Image)).To(BeFalse())
		return
	}
	Expect(pullErr).NotTo(HaveOccurred())
	Expect(podman.ImageExists(ctx, desired.Os.Image)).To(Equal(!tc.appliesDelta))
	controller := config.NewController(rw, dataDir, logger)
	commitRegistry := func(current, desired *v1beta1.DeviceSpec) {
		outputs, err := registry.Sync(ctx, desired)
		Expect(err).NotTo(HaveOccurred())
		Expect(controller.Sync(ctx, current, desired, config.WithHandlerOutputPaths(outputs))).To(Succeed())
	}
	commitRegistry(current, desired)
	info, err := os.Stat(live)
	Expect(err).NotTo(HaveOccurred())
	Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
	Expect(registry.AfterUpdate(ctx, desired)).To(Succeed())
	Expect(manager.AfterUpdate(ctx, desired)).To(Succeed())
	Expect(manager.Reboot(ctx, desired)).To(Succeed())

	withdrawn := &v1beta1.DeviceSpec{Os: desired.Os}
	Expect(registry.BeforeUpdate(ctx, desired, withdrawn)).To(Succeed())
	Expect(live).To(BeAnExistingFile())
	commitRegistry(desired, withdrawn)
	Expect(live).NotTo(BeAnExistingFile())
}

func osManagerForPull(logger *log.PrefixLogger, resolver dependency.PullConfigResolver, hostRW fileio.ReadWriter, podman *client.Podman, skopeo *client.Skopeo, desired *v1beta1.DeviceSpec, targetDigest string, tc osPullCase) osprovider.Manager {
	ctrl := gomock.NewController(GinkgoT())
	bootc := osprovider.NewMockClient(ctrl)
	apply := executer.NewMockExecuter(ctrl)
	status := &osprovider.Status{}
	status.Status.Booted = container.ImageStatus{Image: container.ImageDetails{Image: container.ImageSpec{Image: osSource}, ImageDigest: osSourceDigest.String()}}
	staged := container.ImageStatus{Image: container.ImageDetails{Image: container.ImageSpec{Image: desired.Os.Image}, ImageDigest: targetDigest}}
	bootc.EXPECT().Status(gomock.Any()).Return(status, nil).AnyTimes()
	var layout string
	switch {
	case tc.appliesDelta:
		gomock.InOrder(
			apply.EXPECT().ExecuteWithContext(gomock.Any(), "oci-delta", "apply", "--ostree-repo", "/ostree/repo", gomock.Any(), gomock.Any()).
				Do(func(_ context.Context, _ string, args ...string) {
					Expect(args[3]).To(BeAnExistingFile())
					layout = strings.TrimPrefix(args[4], "oci:")
				}).Return("", "", 0),
			bootc.EXPECT().SwitchOCI(gomock.Any(), gomock.Any()).Do(func(_ context.Context, path string) { Expect(path).To(Equal(layout)) }),
			bootc.EXPECT().SwitchRegistry(gomock.Any(), desired.Os.Image).Do(func(context.Context, string) { status.Status.Staged = staged }),
			bootc.EXPECT().RebootStaged(gomock.Any()),
		)
	case !tc.authored:
		gomock.InOrder(
			bootc.EXPECT().Switch(gomock.Any(), desired.Os.Image).Do(func(context.Context, string) { status.Status.Staged = staged }),
			// AfterUpdate records the staged full image, so Reboot boots it
			// directly instead of applying the image again.
			bootc.EXPECT().RebootStaged(gomock.Any()),
		)
	}
	caps := osprovider.Capabilities{DeltaEligible: tc.deltaTag != "", BootcVersion: "bootc 1.15.0"}
	// The OS manager uses the host file view for the temporary archive Skopeo writes.
	return osprovider.NewManager(logger, bootc, caps, hostRW, podman, resolver,
		client.NewOCIDelta(logger, apply, time.Minute), skopeo, time.Minute)
}

func osRegistryResource(endpoint, scope, password string, ca []byte) v1beta1.ConfigResource {
	var authentication v1beta1.OciAuth
	Expect(authentication.FromDockerAuth(v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: registryUser, Password: password})).To(Succeed())
	resource := v1beta1.RegistryConfigResource{
		Name: "registry:" + endpoint, Registry: endpoint, Type: v1beta1.Registry, Scheme: v1beta1.RegistrySchemeHTTP, SkipServerVerification: lo.ToPtr(false),
		Access: []v1beta1.RegistryConfigAccess{{Scope: &scope, Authentication: &authentication, Consumers: []v1beta1.RegistryConfigConsumer{{Type: v1beta1.Os}}}},
	}
	if ca != nil {
		resource.Scheme = v1beta1.RegistrySchemeHTTPS
		resource.CaCrt = lo.ToPtr(base64.StdEncoding.EncodeToString(ca))
	}
	var wrapped v1beta1.ConfigResource
	Expect(wrapped.FromRegistryConfigResource(resource)).To(Succeed())
	return wrapped
}

func publishOSDelta(ctx context.Context, ref, password string, subject ocispec.Descriptor, layerPath string) {
	repo, err := remote.NewRepository(ref)
	Expect(err).NotTo(HaveOccurred())
	repo.PlainHTTP = true
	repo.Client = &auth.Client{Credential: auth.StaticCredential(repo.Reference.Host(), auth.Credential{Username: registryUser, Password: password})}

	layer, err := os.ReadFile(layerPath)
	Expect(err).NotTo(HaveOccurred())
	layerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, layer)
	cfg, err := json.Marshal(ocispec.Image{
		Platform: ocispec.Platform{OS: "linux", Architecture: runtime.GOARCH},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layerDesc.Digest}},
	})
	Expect(err).NotTo(HaveOccurred())
	cfgDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, cfg)
	Expect(repo.Blobs().Push(ctx, layerDesc, bytes.NewReader(layer))).To(Succeed())
	Expect(repo.Blobs().Push(ctx, cfgDesc, bytes.NewReader(cfg))).To(Succeed())
	manifest, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest,
		ArtifactType: delta.ArtifactType, Subject: &subject, Config: cfgDesc, Layers: []ocispec.Descriptor{layerDesc},
		Annotations: map[string]string{delta.SourceAnnotation: osSourceDigest.String()},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(repo.PushReference(ctx, content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifest), bytes.NewReader(manifest), "latest")).To(Succeed())
}

func registryPullLogs(ctx context.Context, registry testcontainers.Container, before string) []string {
	logs := readRegistryLogs(ctx, registry)
	Expect(logs).To(HavePrefix(before))
	return strings.Split(strings.TrimPrefix(logs, before), "\n")
}

func assertAuthorizedPull(logs []string, path string) {
	Expect(logs).To(ContainElement(SatisfyAll(
		ContainSubstring(`msg="authorized request"`), ContainSubstring("http.request.method=GET"), ContainSubstring(path),
	)))
}
