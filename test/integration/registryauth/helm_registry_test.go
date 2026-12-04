package registryauth_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/applications/provider"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
)

const (
	chartRepo = "private/charts"
	chartName = "registry-auth-chart"
)

var _ = Describe("Helm registry configuration", Serial, func() {
	It("When preparing charts it should add a delivered CA and preserve host trust", func(ctx SpecContext) {
		f := newChartDevice()
		ca, key := newTestCA()
		password := rand.Text()
		registry, endpoint := startPrivateRegistry(ctx, GinkgoT().TempDir(), password, ca, key)
		ref := f.publish(ctx, endpoint, password, ca, "1.0.0", "")
		broken := f.publish(ctx, endpoint, password, ca, "1.0.1", "@missing")

		empty := &v1beta1.DeviceSpec{}
		untrusted := chartRegistrySpec(endpoint, password, "", nil)
		f.prepare(ctx, empty, untrusted)
		Expect(f.resolve(ctx, ref)).To(MatchError(ContainSubstring("x509")))
		Expect(f.helm.IsResolved(ref)).To(BeFalse())

		desired := chartRegistrySpec(endpoint, password, "", ca)
		f.prepare(ctx, empty, desired)
		stage, ok := f.manager.StagedPath(consts.HelmRegistryConfigPath)
		Expect(ok).To(BeTrue())
		info, err := os.Stat(stage)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
		Expect(f.rw.PathFor(consts.HelmRegistryConfigPath)).NotTo(BeAnExistingFile())
		before := readRegistryLogs(ctx, registry)
		Expect(f.resolve(ctx, ref)).To(Succeed())
		assertAuthorizedPull(registryPullLogs(ctx, registry, before), "/v2/"+chartRepo+"/"+chartName+"/manifests/1.0.0")
		Expect(f.helm.IsResolved(ref)).To(BeTrue())
		Expect(f.runner.chartCommands[len(f.runner.chartCommands)-1]).To(Equal("dependency"))
		count := len(f.runner.chartCommands)
		Expect(f.helm.Resolve(ctx, ref)).To(Succeed())
		Expect(f.runner.chartCommands).To(HaveLen(count))

		Expect(f.resolve(ctx, broken)).To(MatchError(ContainSubstring("update dependencies")))
		Expect(f.helm.IsResolved(broken)).To(BeFalse())
		Expect(f.rw.PathFor(filepath.Join(f.helm.GetChartPath(broken), "charts", "child", "Chart.yaml"))).To(BeAnExistingFile())

		hostCA, hostKey := newTestCA()
		_, hostEndpoint := startPrivateRegistry(ctx, GinkgoT().TempDir(), password, hostCA, hostKey)
		hostRef := f.publish(ctx, hostEndpoint, password, hostCA, "1.0.0", "")
		Expect(os.WriteFile(filepath.Join(f.hostCertDir, "host.crt"), hostCA, 0o600)).To(Succeed())
		// The Repository CA is distinct from the CA that signed this registry's certificate.
		f.prepare(ctx, empty, chartRegistrySpec(hostEndpoint, password, "", ca))
		Expect(f.resolve(ctx, hostRef)).To(Succeed())
		Expect(f.helm.IsResolved(hostRef)).To(BeTrue())
	})

	DescribeTable("When a chart requires explicit registry transport", func(ctx SpecContext, scheme v1beta1.RegistryConfigResourceScheme, skipTLS bool) {
		f := newChartDevice()
		password := rand.Text()
		var ca []byte
		var key *ecdsa.PrivateKey
		if scheme == v1beta1.RegistrySchemeHTTPS {
			ca, key = newTestCA()
		}
		registry, endpoint := startPrivateRegistry(ctx, GinkgoT().TempDir(), password, ca, key)
		ref := f.publish(ctx, endpoint, password, ca, "1.0.0", "")
		desired := chartRegistrySpec(endpoint, password, "", nil)
		resource := &(*desired.ConfigResources)[0]
		reg, err := resource.AsRegistryConfigResource()
		Expect(err).NotTo(HaveOccurred())
		reg.Scheme = scheme
		reg.SkipServerVerification = &skipTLS
		Expect(resource.FromRegistryConfigResource(reg)).To(Succeed())
		f.prepare(ctx, &v1beta1.DeviceSpec{}, desired)
		before := readRegistryLogs(ctx, registry)
		Expect(f.resolve(ctx, ref)).To(Succeed())
		Expect(f.helm.IsResolved(ref)).To(BeTrue())
		assertAuthorizedPull(registryPullLogs(ctx, registry, before), "/v2/"+chartRepo+"/"+chartName+"/manifests/1.0.0")
	},
		Entry("it should prepare a private chart over plain HTTP", v1beta1.RegistrySchemeHTTP, false),
		Entry("it should prepare a private chart over HTTPS with verification skipped", v1beta1.RegistrySchemeHTTPS, true),
	)

	It("When auth changes it should honor authored files and withdraw only managed chart credentials at sync", func(ctx SpecContext) {
		f := newChartDevice()
		ca, key := newTestCA()
		password := rand.Text()
		registry, endpoint := startPrivateRegistry(ctx, GinkgoT().TempDir(), password, ca, key)
		Expect(os.WriteFile(filepath.Join(f.hostCertDir, "host.crt"), ca, 0o600)).To(Succeed())
		var refs []string
		for i := range 5 {
			refs = append(refs, f.publish(ctx, endpoint, password, ca, fmt.Sprintf("1.0.%d", i), ""))
		}
		empty := &v1beta1.DeviceSpec{}
		managed := chartRegistrySpec(endpoint, password, password, nil)
		f.prepare(ctx, empty, managed)
		f.sync(ctx, empty, managed)
		liveHelm, liveRoot := f.rw.PathFor(consts.HelmRegistryConfigPath), f.rw.PathFor(consts.RootContainersAuthPath)
		Expect(liveHelm).To(BeAnExistingFile())
		Expect(liveRoot).To(BeAnExistingFile())
		containerAuth, err := os.ReadFile(liveRoot)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(containerAuth)).To(ContainSubstring(endpoint + "/private"))
		helmAuth, err := os.ReadFile(liveHelm)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(helmAuth)).NotTo(ContainSubstring(endpoint + "/private"))

		withdrawn := chartRegistrySpec(endpoint, "", password, nil)
		f.prepare(ctx, managed, withdrawn)
		_, staged := f.manager.StagedPath(consts.HelmRegistryConfigPath)
		Expect(staged).To(BeFalse())
		Expect(f.resolve(ctx, refs[0])).To(Succeed())
		Expect(liveHelm).To(BeAnExistingFile())
		f.sync(ctx, managed, withdrawn)
		Expect(liveHelm).NotTo(BeAnExistingFile())
		Expect(liveRoot).To(BeAnExistingFile())
		assertUnauthorized := func(ref string) {
			before := readRegistryLogs(ctx, registry)
			Expect(f.resolve(ctx, ref)).To(MatchError(ContainSubstring("helm pull")))
			Expect(registryPullLogs(ctx, registry, before)).To(ContainElement(SatisfyAll(
				ContainSubstring("/v2/"+chartRepo+"/"+chartName+"/manifests/"), ContainSubstring("invalid authorization credential"),
			)))
		}
		f.prepare(ctx, withdrawn, withdrawn)
		assertUnauthorized(refs[1])
		Expect(f.helm.IsResolved(refs[1])).To(BeFalse())
		f.sync(ctx, withdrawn, empty)

		// The same path is eligible after it becomes a genuinely unmanaged file.
		Expect(f.rw.WriteFile(consts.RootContainersAuthPath, helmAuth, 0o600)).To(Succeed())
		f.prepare(ctx, empty, empty)
		Expect(f.resolve(ctx, refs[1])).To(Succeed())
		Expect(os.Remove(liveRoot)).To(Succeed())

		// Populate Docker's config to verify an authored miss stays isolated from that file.
		dockerConfig := filepath.Join(f.dockerDir, "config.json")
		Expect(os.WriteFile(dockerConfig, helmAuth, 0o600)).To(Succeed())
		_, stderr, code := f.runner.Executer.ExecuteWithContext(ctx, "helm", "pull", refs[2], "--destination", GinkgoT().TempDir())
		Expect(code).To(BeZero(), "Helm should use the ambient Docker credentials: %s", stderr)
		authored := chartRegistrySpec(endpoint, password, "", nil)
		authored.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{
			{Path: consts.HelmRegistryConfigPath, Content: `{"auths":{}}`},
			{Path: consts.RootContainersAuthPath, Content: string(helmAuth)},
		})
		Expect(err).NotTo(HaveOccurred())
		f.prepare(ctx, empty, authored)
		assertUnauthorized(refs[2])
		Expect(f.helm.IsResolved(refs[2])).To(BeFalse())
		Expect(os.Remove(dockerConfig)).To(Succeed())

		rootOnly := chartRegistrySpec(endpoint, rand.Text(), "", nil)
		rootOnly.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: consts.RootContainersAuthPath, Content: string(helmAuth)}})
		Expect(err).NotTo(HaveOccurred())
		f.prepare(ctx, empty, rootOnly)
		Expect(f.resolve(ctx, refs[3])).To(Succeed())

		helmOnly := chartRegistrySpec(endpoint, rand.Text(), "", nil)
		helmOnly.Config, err = config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: consts.HelmRegistryConfigPath, Content: string(helmAuth)}})
		Expect(err).NotTo(HaveOccurred())
		f.prepare(ctx, empty, helmOnly)
		Expect(f.resolve(ctx, refs[4])).To(Succeed())
	})
})

type chartDevice struct {
	hostCertDir, dockerDir string
	factory                fileio.ReadWriterFactory
	rw                     fileio.ReadWriter
	manager                registryconfig.Manager
	resolver               dependency.PullConfigResolver
	helm                   *client.Helm
	runner                 *deviceHelmExecuter
	logger                 *log.PrefixLogger
	desired                *v1beta1.DeviceSpec
}

func newChartDevice() *chartDevice {
	work := GinkgoT().TempDir()
	configurePodmanPolicy(work, "")
	hostCertDir, dockerDir := filepath.Join(work, "host-certs"), filepath.Join(work, "docker")
	root := filepath.Join(work, "device-root")
	bins := filepath.Join(work, "bin")
	for _, dir := range []string{bins, hostCertDir, dockerDir, filepath.Join(root, dataDir), filepath.Join(root, os.TempDir()), filepath.Join(root, "/root")} {
		Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
	}
	// Chart target collection checks for Kubernetes tools; this fixture never runs them.
	for _, name := range []string{"kubectl", "crictl"} {
		Expect(os.WriteFile(filepath.Join(bins, name), []byte("#!/bin/sh\nexit 1\n"), 0o700)).To(Succeed()) //nolint:gosec // The test dependency probes require owner-executable files.
	}
	GinkgoT().Setenv("PATH", bins+string(os.PathListSeparator)+os.Getenv("PATH"))
	for key, path := range map[string]string{
		"HELM_REGISTRY_CONFIG":   filepath.Join(work, "helm", "registry.json"),
		"HELM_REPOSITORY_CONFIG": filepath.Join(work, "helm", "repositories.yaml"),
		"HELM_REPOSITORY_CACHE":  filepath.Join(work, "helm", "cache"),
		"DOCKER_CONFIG":          dockerDir,
		"SSL_CERT_DIR":           hostCertDir,
	} {
		GinkgoT().Setenv(key, path)
	}
	factory := fileio.NewReadWriterFactory(root)
	rw, err := factory(v1beta1.CurrentProcessUsername)
	Expect(err).NotTo(HaveOccurred())
	logger := log.NewPrefixLogger("helm-registry-it")
	manager := registryconfig.NewManager(factory, dataDir)
	DeferCleanup(manager.Cleanup)
	resolver := dependency.NewPullConfigResolver(logger, factory, dependency.WithGeneratedConfigSource(manager))
	DeferCleanup(resolver.Cleanup)
	runner := &deviceHelmExecuter{Executer: executer.NewCommonExecuter(), rw: rw}
	helm := client.NewHelm(logger, runner, deviceHelmFiles{ReadWriter: rw, root: root}, filepath.Join(dataDir, "charts"), poll.Config{BaseDelay: 20 * time.Millisecond, Factor: 1, MaxSteps: 1})
	return &chartDevice{hostCertDir: hostCertDir, dockerDir: dockerDir, factory: factory, rw: rw, manager: manager, resolver: resolver, helm: helm, runner: runner, logger: logger}
}

func (f *chartDevice) prepare(ctx context.Context, current, desired *v1beta1.DeviceSpec) {
	Expect(f.manager.BeforeUpdate(ctx, current, desired)).To(Succeed())
	f.resolver.BeforeUpdate(desired)
	f.desired = desired
}

func (f *chartDevice) sync(ctx context.Context, current, desired *v1beta1.DeviceSpec) {
	paths, err := f.manager.Sync(ctx, desired)
	Expect(err).NotTo(HaveOccurred())
	controller := config.NewController(f.rw, dataDir, f.logger)
	Expect(controller.Sync(ctx, current, desired, config.WithHandlerOutputPaths(paths))).To(Succeed())
	Expect(f.manager.AfterUpdate(ctx, desired)).To(Succeed())
}

func (f *chartDevice) resolve(ctx context.Context, ref string) error {
	app := v1beta1.HelmApplication{AppType: v1beta1.AppTypeHelm, Name: lo.ToPtr(chartName)}
	Expect(app.FromImageApplicationProviderSpec(v1beta1.ImageApplicationProviderSpec{Image: ref})).To(Succeed())
	var appSpec v1beta1.ApplicationProviderSpec
	Expect(appSpec.FromHelmApplication(app)).To(Succeed())
	spec := *f.desired
	spec.Applications = &[]v1beta1.ApplicationProviderSpec{appSpec}
	clients := client.NewCLIClients(client.WithHelmClient(f.helm))
	podman := client.NewPodmanFactory(f.logger, poll.Config{}, f.factory)
	collection, err := provider.CollectOCITargets(ctx, f.logger, podman, clients, f.factory, &spec, provider.WithPullConfigResolver(f.resolver))
	Expect(err).NotTo(HaveOccurred())
	targets := collection.Targets[v1beta1.CurrentProcessUsername]
	Expect(targets).To(HaveLen(1))
	Expect(targets[0].Reference).To(Equal(ref))
	Expect(targets[0].Type).To(Equal(dependency.OCITypeHelmChart))
	return f.helm.Resolve(ctx, ref, targets[0].ClientOptsFn()...)
}

func (f *chartDevice) publish(ctx context.Context, endpoint, password string, ca []byte, version, repository string) string {
	work := GinkgoT().TempDir()
	chart := filepath.Join(work, chartName)
	child := filepath.Join(chart, "charts", "child")
	Expect(os.MkdirAll(child, 0o700)).To(Succeed())
	metadata := fmt.Sprintf("apiVersion: v2\nname: %s\nversion: %s\ndependencies:\n- name: child\n  version: 0.1.0\n  repository: %q\n", chartName, version, repository)
	Expect(os.WriteFile(filepath.Join(chart, "Chart.yaml"), []byte(metadata), 0o600)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(child, "Chart.yaml"), []byte("apiVersion: v2\nname: child\nversion: 0.1.0\n"), 0o600)).To(Succeed())
	transport := []string{"--plain-http"}
	if len(ca) > 0 {
		caFile := filepath.Join(work, "ca.crt")
		Expect(os.WriteFile(caFile, ca, 0o600)).To(Succeed())
		transport = []string{"--ca-file", caFile}
	}
	run := func(args ...string) {
		_, stderr, code := f.runner.Executer.ExecuteWithContext(ctx, "helm", args...)
		Expect(code).To(BeZero(), "helm %s: %s", args[0], stderr)
	}
	run("package", chart, "--destination", work)
	run(append([]string{"push", filepath.Join(work, chartName+"-"+version+".tgz"), "oci://" + endpoint + "/" + chartRepo, "--registry-config", publisherAuthFile(work, endpoint, password)}, transport...)...)
	return "oci://" + endpoint + "/" + chartRepo + "/" + chartName + ":" + version
}

func chartRegistrySpec(endpoint, chartPassword, containerPassword string, ca []byte) *v1beta1.DeviceSpec {
	entry := func(consumer v1beta1.RegistryConfigConsumerType, scope, password string) v1beta1.RegistryConfigAccess {
		access := v1beta1.RegistryConfigAccess{Scope: &scope, Consumers: []v1beta1.RegistryConfigConsumer{{Type: consumer}}}
		if password != "" {
			var auth v1beta1.OciAuth
			Expect(auth.FromDockerAuth(v1beta1.DockerAuth{AuthType: v1beta1.Docker, Username: registryUser, Password: password})).To(Succeed())
			access.Authentication = &auth
		}
		return access
	}
	reg := v1beta1.RegistryConfigResource{
		Name: "registry:" + endpoint, Registry: endpoint, Type: v1beta1.Registry,
		Scheme: v1beta1.RegistrySchemeHTTPS, SkipServerVerification: lo.ToPtr(false),
		Access: []v1beta1.RegistryConfigAccess{entry(v1beta1.HelmChart, "", chartPassword)},
	}
	if containerPassword != "" {
		reg.Access = append(reg.Access, entry(v1beta1.Container, "private", containerPassword))
	}
	if ca != nil {
		reg.CaCrt = lo.ToPtr(base64.StdEncoding.EncodeToString(ca))
	}
	var resource v1beta1.ConfigResource
	Expect(resource.FromRegistryConfigResource(reg)).To(Succeed())
	return &v1beta1.DeviceSpec{ConfigResources: &[]v1beta1.ConfigResource{resource}}
}

// Registry stages already have host-visible paths; live files and chart cache paths use the simulated device root.
type deviceHelmFiles struct {
	fileio.ReadWriter
	root string
}

func (f deviceHelmFiles) PathExists(path string, opts ...fileio.PathExistsOption) (bool, error) {
	if strings.HasPrefix(path, f.root+"/") {
		return fileio.NewReader().PathExists(path, opts...)
	}
	return f.ReadWriter.PathExists(path, opts...)
}

type deviceHelmExecuter struct {
	executer.Executer
	rw            fileio.ReadWriter
	chartCommands []string
}

func (e *deviceHelmExecuter) ExecuteWithContext(ctx context.Context, command string, args ...string) (string, string, int) {
	return e.Executer.ExecuteWithContext(ctx, command, e.hostArgs(args)...)
}

func (e *deviceHelmExecuter) ExecuteWithContextFromDir(ctx context.Context, dir, command string, args []string, env ...string) (string, string, int) {
	return e.Executer.ExecuteWithContextFromDir(ctx, dir, command, e.hostArgs(args), env...)
}

func (e *deviceHelmExecuter) hostArgs(args []string) []string {
	args = slices.Clone(args)
	switch args[0] {
	case "pull", "dependency":
		e.chartCommands = append(e.chartCommands, args[0])
	}
	if args[0] == "dependency" {
		args[2] = e.rw.PathFor(args[2])
	}
	for i := 1; i < len(args)-1; i++ {
		switch {
		case args[i] == "--destination":
			args[i+1] = e.rw.PathFor(args[i+1])
		case args[i] == "--registry-config" && (args[i+1] == consts.HelmRegistryConfigPath || args[i+1] == consts.RootContainersAuthPath):
			args[i+1] = e.rw.PathFor(args[i+1])
		}
	}
	return args
}
