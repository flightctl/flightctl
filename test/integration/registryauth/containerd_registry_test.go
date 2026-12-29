package registryauth_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/agent/device/resource"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/test/harness/containers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	containerdImage    = "docker.io/kindest/node:v1.34.0@sha256:7416a61b42b1662ca6ca89f02028ac133a309a2a30ba309614e8ec94d976dc5a"
	containerdRoot     = "/etc/containerd/flightctl-certs.d"
	containerdConfig   = "/etc/containerd/config.toml"
	containerdTestHost = "registry.test"
	containerdEndpoint = containerdTestHost + ":5000"
)

var containerdBackoff = poll.Config{BaseDelay: 20 * time.Millisecond, Factor: 1, MaxSteps: 1}

var _ = Describe("Containerd registry configuration", Serial, func() {
	It("should prefetch private workload images with updated trust and roll back native files", func(ctx SpecContext) {
		f := newContainerdDevice(ctx, "configured")
		wrongCA, _ := newTestCA()
		badTrust := f.spec(wrongCA, f.password)
		goodTrust := f.spec(f.ca, f.password)
		badAuth := f.spec(f.ca, "")
		empty := &v1beta1.DeviceSpec{}
		dir := filepath.Join(containerdRoot, containerdEndpoint)
		caFile, hostsFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "hosts.toml")

		Expect(f.rw.PathFor(hostsFile)).NotTo(BeAnExistingFile())
		Expect(f.prefetch(ctx, empty, badTrust, f.publish(ctx, "wrong-ca"))).To(MatchError(ContainSubstring("x509")))
		Expect(f.prefetch(ctx, empty, badAuth, f.publish(ctx, "missing-auth"))).To(MatchError(ContainSubstring("no basic auth credentials")))
		Expect(f.prefetch(ctx, empty, goodTrust, f.publish(ctx, "ready"))).To(Succeed())
		stagedAuth, ok := f.manager.StagedPath(consts.RootContainersAuthPath)
		Expect(ok).To(BeTrue())
		Expect(stagedAuth).To(BeAnExistingFile())
		Expect(f.rw.PathFor(consts.RootContainersAuthPath)).NotTo(BeAnExistingFile())
		Expect(f.rw.PathFor(ordinaryFile)).NotTo(BeAnExistingFile())
		Expect(f.apply(ctx, empty, goodTrust)).To(ConsistOf(caFile, hostsFile, consts.RootContainersAuthPath))
		Expect(stagedAuth).NotTo(BeAnExistingFile())
		Expect(f.rw.PathFor(ordinaryFile)).To(BeAnExistingFile())
		original, err := os.Stat(f.rw.PathFor(hostsFile))
		Expect(err).NotTo(HaveOccurred())
		Expect(f.prefetch(ctx, goodTrust, badTrust, f.publish(ctx, "reject-rotation"))).To(MatchError(ContainSubstring("x509")))

		f.restartAgentSide()
		Expect(f.apply(ctx, badTrust, goodTrust)).To(ConsistOf(caFile, hostsFile, consts.RootContainersAuthPath))
		Expect(f.prefetch(ctx, goodTrust, goodTrust, f.publish(ctx, "after-rollback"))).To(Succeed())
		reused, err := os.Stat(f.rw.PathFor(hostsFile))
		Expect(err).NotTo(HaveOccurred())
		Expect(os.SameFile(original, reused)).To(BeTrue())

		defaultTrust := f.spec(nil, f.password)
		Expect(f.prefetch(ctx, goodTrust, defaultTrust, f.publish(ctx, "default-trust"))).To(MatchError(ContainSubstring("x509")))
		Expect(f.rw.PathFor(dir)).NotTo(BeADirectory())
		Expect(f.apply(ctx, goodTrust, empty)).To(BeEmpty())
		Expect(f.rw.PathFor(dir)).NotTo(BeADirectory())
		f.expectOperatorFiles()
	})

	It("should use delivered plain HTTP transport for a private workload image", func(ctx SpecContext) {
		f := newContainerdDevice(ctx, "http")
		desired := f.spec(nil, f.password)
		Expect(f.prefetch(ctx, &v1beta1.DeviceSpec{}, desired, f.publish(ctx, "plain-http"))).To(Succeed())
		f.expectOperatorFiles()
	})

	DescribeTable("should return an ordinary pull error when generated trust is outside effective lookup",
		func(ctx SpecContext, lookup string) {
			f := newContainerdDevice(ctx, lookup)
			desired := f.spec(f.ca, f.password)
			Expect(f.prefetch(ctx, &v1beta1.DeviceSpec{}, desired, f.publish(ctx, "needs-ca"))).To(MatchError(ContainSubstring("x509")))
			Expect(f.rw.PathFor(filepath.Join(containerdRoot, containerdEndpoint, "hosts.toml"))).To(BeAnExistingFile())
			f.expectOperatorFiles()
		},
		Entry("the daemon is configured for another root", "missing"),
		Entry("the daemon finds an operator directory with higher priority", "shadowed"),
	)
})

type containerdDevice struct {
	work, socket, password, publisherEndpoint string
	ca                                        []byte
	plainHTTP                                 bool
	configBytes                               []byte
	shadowPath                                string
	factory                                   fileio.ReadWriterFactory
	rw                                        fileio.ReadWriter
	cri                                       *client.CRI
	manager                                   registryconfig.Manager
	resolver                                  dependency.PullConfigResolver
	logger                                    *log.PrefixLogger
}

func newContainerdDevice(ctx SpecContext, lookup string) *containerdDevice {
	f := &containerdDevice{work: GinkgoT().TempDir(), password: rand.Text(), plainHTTP: lookup == "http", logger: log.NewPrefixLogger("containerd-it")}
	containers.ConfigureDockerHost()
	net, err := network.New(ctx)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(net.Remove)
	if f.plainHTTP {
		_, f.publisherEndpoint = startPrivateRegistryOnNetwork(ctx, f.work, f.password, nil, nil, net.Name, containerdTestHost)
		configurePodman(f.work, f.publisherEndpoint)
	} else {
		ca, key := newTestCA()
		f.ca = ca
		_, f.publisherEndpoint = startPrivateRegistryOnNetwork(ctx, f.work, f.password, ca, key, net.Name, containerdTestHost)
		certDir := filepath.Join(f.work, "publisher-certs")
		Expect(os.Mkdir(certDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(certDir, "ca.crt"), ca, 0o600)).To(Succeed())
	}
	setStorage(f.work, "publisher")

	root := filepath.Join(f.work, "device")
	for _, dir := range []string{dataDir, "/root", "/etc/containerd/certs.d", containerdRoot, os.TempDir()} {
		Expect(os.MkdirAll(filepath.Join(root, dir), 0o755)).To(Succeed())
	}
	f.factory = fileio.NewReadWriterFactory(root)
	f.rw, err = f.factory(v1beta1.CurrentProcessUsername)
	Expect(err).NotTo(HaveOccurred())
	Expect(f.rw.WriteFile("/etc/containerd/certs.d/operator", []byte("operator trust"), 0o644)).To(Succeed())
	configPath := containerdRoot
	if lookup == "missing" {
		configPath = "/etc/containerd/certs.d"
	}
	if lookup == "shadowed" {
		f.shadowPath = filepath.Join(containerdRoot, containerdTestHost+"_5000_", "hosts.toml")
		Expect(f.rw.MkdirAll(filepath.Dir(f.shadowPath), 0o755)).To(Succeed())
		Expect(f.rw.WriteFile(f.shadowPath, []byte(`server = "https://registry.test:5000"`), 0o644)).To(Succeed())
	}
	f.configBytes = fmt.Appendf(nil, `version = 3
root = "/var/lib/flightctl-fixture"
state = "/run/flightctl-fixture"
[grpc]
  address = "/run/fixture/containerd.sock"
[plugins."io.containerd.cri.v1.images".containerd]
  snapshotter = "native"
[plugins."io.containerd.cri.v1.images".registry]
  config_path = %q
`, configPath)
	Expect(f.rw.WriteFile(containerdConfig, f.configBytes, 0o644)).To(Succeed())
	socketDir, err := os.MkdirTemp("", "flightctl-cri-")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(os.RemoveAll, socketDir)
	f.socket = filepath.Join(socketDir, "containerd.sock")
	d, err := containers.GenericStart(ctx, testcontainers.ContainerRequest{
		Image:      containerdImage,
		Entrypoint: []string{"/usr/local/bin/containerd"},
		Cmd:        []string{"--config", containerdConfig},
		Networks:   []string{net.Name},
		HostConfigModifier: func(hc *container.HostConfig) {
			hc.Privileged = true
			hc.Binds = []string{f.rw.PathFor("/etc/containerd") + ":/etc/containerd:ro,z", socketDir + ":/run/fixture:rw,z"}
		},
		// The private socket directory limits access even when rootful runtimes map the daemon to a different UID.
		WaitingFor: wait.ForExec([]string{"/bin/sh", "-ec", "/usr/local/bin/crictl --runtime-endpoint unix:///run/fixture/containerd.sock info && chmod 0666 /run/fixture/containerd.sock"}).WithPollInterval(containerPollInterval).WithStartupTimeout(40 * time.Second),
	}, false)
	if d != nil {
		// The image's stop signal targets systemd, so containerd ignores it and
		// would hold every teardown for the whole stop timeout. Kill it instead.
		DeferCleanup(func(ctx SpecContext) error { return d.Terminate(ctx, testcontainers.StopTimeout(0)) })
	}
	Expect(err).NotTo(HaveOccurred())
	// Copy through the bind mount: streaming this large binary through the
	// container API and the race detector takes much longer.
	code, output, err := d.Exec(ctx, []string{"cp", "/usr/local/bin/crictl", "/run/fixture/crictl"})
	Expect(err).NotTo(HaveOccurred())
	message, err := io.ReadAll(output)
	Expect(err).NotTo(HaveOccurred())
	Expect(code).To(BeZero(), "copy crictl: %s", message)
	crictl := filepath.Join(socketDir, "crictl")
	f.cri = client.NewCRI(f.logger, &fixtureCRIExecuter{Executer: executer.NewCommonExecuter(), binary: crictl, rw: f.rw}, fixtureCRIReadWriter{ReadWriter: f.rw, root: root}, containerdBackoff)
	f.restartAgentSide()
	return f
}

func (f *containerdDevice) restartAgentSide() {
	f.manager = registryconfig.NewManager(f.factory, dataDir, registryconfig.WithCRIRuntime(dependency.NewCRIRuntimeResolver(f.logger, f.factory, f.cri), nil, f.logger))
	f.resolver = dependency.NewPullConfigResolver(f.logger, f.factory, dependency.WithGeneratedConfigSource(f.manager))
	DeferCleanup(f.manager.Cleanup)
	DeferCleanup(f.resolver.Cleanup)
}

func (f *containerdDevice) publish(ctx context.Context, tag string) string {
	auth := publisherAuthFile(f.work, f.publisherEndpoint, f.password)
	args := []string{"--authfile", auth}
	if !f.plainHTTP {
		args = append(args, "--cert-dir", filepath.Join(f.work, "publisher-certs"))
	}
	publishTestImage(ctx, f.work, f.publisherEndpoint+"/"+applicationRepo+":"+tag, args...)
	return containerdEndpoint + "/" + applicationRepo + ":" + tag
}

func (f *containerdDevice) spec(ca []byte, password string) *v1beta1.DeviceSpec {
	res, err := authResource(containerdEndpoint, password, nil).AsRegistryConfigResource()
	Expect(err).NotTo(HaveOccurred())
	res.Access[0].Consumers[0].Type = v1beta1.HelmImage
	if password == "" {
		res.Access[0].Authentication = nil
	}
	if !f.plainHTTP {
		res.Scheme = v1beta1.RegistrySchemeHTTPS
		if len(ca) != 0 {
			res.CaCrt = lo.ToPtr(base64.StdEncoding.EncodeToString(ca))
		}
	}
	var typed v1beta1.ConfigResource
	Expect(typed.FromRegistryConfigResource(res)).To(Succeed())
	files, err := config.FilesToProviderSpec([]v1beta1.FileSpec{
		{Path: client.DefaultCRIConfigPath, Content: "runtime-endpoint: unix://" + f.socket + "\n"},
		{Path: ordinaryFile, Content: "after approval"},
	})
	Expect(err).NotTo(HaveOccurred())
	return &v1beta1.DeviceSpec{Config: files, ConfigResources: &[]v1beta1.ConfigResource{typed}}
}

func (f *containerdDevice) prefetch(ctx context.Context, current, desired *v1beta1.DeviceSpec, image string) error {
	f.resolver.BeforeUpdate(desired)
	Expect(f.manager.BeforeUpdate(ctx, current, desired)).To(Succeed())
	hostFactory := fileio.NewReadWriterFactory("")
	podmanFactory := client.NewPodmanFactory(f.logger, containerdBackoff, hostFactory)
	skopeoFactory := client.NewSkopeoFactory(f.logger, hostFactory)
	fetcher := dependency.NewPrefetchManager(f.logger, podmanFactory, skopeoFactory, client.NewCLIClients(client.WithCRIClient(f.cri)), f.rw,
		util.Duration(20*time.Second), resource.NewManager(f.logger, nil, v1beta1.OsModeImage), containerdBackoff)
	// The fixture supplies the discovered Helm workload image without a Kubernetes API.
	options := f.resolver.Options(dependency.CRIConfigSpec(), dependency.PullConfigSpec{
		Paths: registryconfig.ContainerAuthPaths("/root"), OptionFn: client.WithPullSecret,
		UseDeliveredRegistryConfig: true, User: v1beta1.RootUsername,
	})
	fetcher.RegisterOCICollector(&appCollector{collect: func(context.Context, *v1beta1.DeviceSpec) (*dependency.OCICollection, error) {
		return &dependency.OCICollection{Targets: dependency.OCIPullTargetsByUser{}.Add(v1beta1.CurrentProcessUsername, dependency.OCIPullTarget{
			Type: dependency.OCITypeCRIImage, Reference: image, PullPolicy: v1beta1.PullIfNotPresent, ClientOptsFn: options,
		})}, nil
	}})
	worker, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fetcher.Run(worker)
	}()
	defer func() {
		fetcher.Cleanup()
		cancel()
		Eventually(done).Should(BeClosed())
	}()
	var result error
	Eventually(func() bool {
		result = fetcher.BeforeUpdate(ctx, current, desired)
		return !errors.Is(result, deviceerrors.ErrPrefetchNotReady)
	}, 30*time.Second, 50*time.Millisecond).Should(BeTrue(), "CRI prefetch should complete")
	if result == nil {
		metadata, err := f.cri.ImageMetadata(ctx, image, options()...)
		Expect(err).NotTo(HaveOccurred())
		Expect(metadata.ID).NotTo(BeEmpty())
		// Start each new pull with an empty CRI image store.
		Expect(f.cri.RemoveImage(ctx, image, options()...)).To(Succeed())
	}
	return result
}

func (f *containerdDevice) apply(ctx context.Context, current, desired *v1beta1.DeviceSpec) []string {
	outputs, err := f.manager.Sync(ctx, desired)
	Expect(err).NotTo(HaveOccurred())
	controller := config.NewController(f.rw, dataDir, f.logger)
	Expect(controller.Sync(ctx, current, desired, config.WithHandlerOutputPaths(outputs))).To(Succeed())
	Expect(f.manager.AfterUpdate(ctx, desired)).To(Succeed())
	return outputs
}

func (f *containerdDevice) expectOperatorFiles() {
	data, err := f.rw.ReadFile(containerdConfig)
	Expect(err).NotTo(HaveOccurred())
	Expect(data).To(Equal(f.configBytes))
	files, err := os.ReadDir(f.rw.PathFor("/etc/containerd/certs.d"))
	Expect(err).NotTo(HaveOccurred())
	Expect(files).To(HaveLen(1))
	Expect(files[0].Name()).To(Equal("operator"))
	if f.shadowPath != "" {
		data, err := f.rw.ReadFile(f.shadowPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal(`server = "https://registry.test:5000"`))
	}
}

// CRI config lookups use device paths; staged auth is already a host path.
type fixtureCRIReadWriter struct {
	fileio.ReadWriter
	root string
}

func (f fixtureCRIReadWriter) PathExists(path string, opts ...fileio.PathExistsOption) (bool, error) {
	return f.ReadWriter.PathExists(strings.TrimPrefix(path, f.root+"/"), opts...)
}

func (f fixtureCRIReadWriter) ReadFile(path string) ([]byte, error) {
	return f.ReadWriter.ReadFile(strings.TrimPrefix(path, f.root+"/"))
}

type fixtureCRIExecuter struct {
	executer.Executer
	binary string
	rw     fileio.ReadWriter
}

func (e *fixtureCRIExecuter) ExecuteWithContext(ctx context.Context, command string, args ...string) (string, string, int) {
	return e.ExecuteWithContextFromDir(ctx, "", command, args)
}

func (e *fixtureCRIExecuter) ExecuteWithContextFromDir(ctx context.Context, dir, command string, args []string, env ...string) (string, string, int) {
	if command == "crictl" {
		command = e.binary
		if i := slices.Index(args, "--config"); i >= 0 && i+1 < len(args) {
			args = slices.Clone(args)
			args[i+1] = e.rw.PathFor(args[i+1])
		}
	}
	return e.Executer.ExecuteWithContextFromDir(ctx, dir, command, args, env...)
}
