package registryauth_test

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/config"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/registryconfig"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/flightctl/flightctl/pkg/userutil"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Registry file recovery", Serial, func() {
	DescribeTable("When registry trust and auth are provisionally prepared",
		func(ctx SpecContext, failPull bool) {
			work := GinkgoT().TempDir()
			password := rand.Text()
			_, authEndpoint := startRegistry(ctx, work, password)
			ca, key := newTestCA()
			tlsEndpoint := startAnonymousRegistry(ctx, work, ca, key)
			configurePodman(work, authEndpoint)
			setStorage(work, "publisher")
			publishFixtures(ctx, executer.NewCommonExecuter(), work, authEndpoint, password, []string{applicationRepo})
			certs := filepath.Join(work, "publisher-certs")
			Expect(os.Mkdir(certs, 0o700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(certs, "ca.crt"), ca, 0o600)).To(Succeed())
			tlsImage := tlsEndpoint + "/" + trustRepo + ":latest"
			tlsSubject := tlsEndpoint + "/" + trustRepo + "@" + publishAnonymous(ctx, work, tlsImage, "--cert-dir", certs)

			logger := log.NewPrefixLogger("registry-recovery-it")
			backoff := poll.Config{BaseDelay: 20 * time.Millisecond, Factor: 1, MaxSteps: 1}
			podman, err := client.NewPodmanFactory(logger, backoff, fileio.NewReadWriterFactory(""))(v1beta1.CurrentProcessUsername)
			Expect(err).NotTo(HaveOccurred())
			account, err := userutil.LookupExecutionUser(v1beta1.CurrentProcessUsername)
			Expect(err).NotTo(HaveOccurred())
			root := filepath.Join(work, "device-root")
			for _, dir := range []string{account.HomeDir, dataDir, os.TempDir(), filepath.Dir(consts.ContainersRegistriesConfPath)} {
				Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
			}
			Expect(os.WriteFile(filepath.Join(root, consts.ContainersRegistriesConfPath), []byte("unqualified-search-registries = []\n"), 0o600)).To(Succeed())
			factory := fileio.NewReadWriterFactory(root)
			rw, err := factory(v1beta1.CurrentProcessUsername)
			Expect(err).NotTo(HaveOccurred())
			controller := config.NewController(rw, dataDir, logger)
			start := func() (registryconfig.Manager, dependency.PullConfigResolver) {
				mgr := registryconfig.NewManager(factory, dataDir)
				resolver := dependency.NewPullConfigResolver(logger, factory, dependency.WithGeneratedConfigSource(mgr))
				DeferCleanup(mgr.Cleanup)
				DeferCleanup(resolver.Cleanup)
				return mgr, resolver
			}
			mgr, resolver := start()
			authPath := filepath.Join(account.HomeDir, consts.ContainersAuthRelativePath)
			caPath := filepath.Join(consts.ContainersCertsDir, tlsEndpoint, "ca.crt")
			const rotatedHost = "rotated.example.com"
			rotatedPath := filepath.Join(consts.ContainersCertsDir, rotatedHost, "ca.crt")
			stablePath := filepath.Join(consts.ContainersCertsDir, "unchanged.example.com", "ca.crt")
			rotatedCA, _ := newTestCA()
			newDevice := func(version, password string, trust bool) *v1beta1.Device {
				resources := []v1beta1.ConfigResource{
					authResource(authEndpoint, password, nil),
					anonymousResource("unchanged.example.com", v1beta1.RegistrySchemeHTTPS, false, ca),
				}
				if trust {
					resources = append(resources, anonymousResource(tlsEndpoint, v1beta1.RegistrySchemeHTTPS, false, ca))
				}
				switch version {
				case "10":
					resources = append(resources, anonymousResource(rotatedHost, v1beta1.RegistrySchemeHTTPS, false, ca))
				case "11":
					resources = append(resources, anonymousResource(rotatedHost, v1beta1.RegistrySchemeHTTPS, false, rotatedCA))
				}
				files, err := config.FilesToProviderSpec([]v1beta1.FileSpec{{Path: ordinaryFile, Content: version}})
				Expect(err).NotTo(HaveOccurred())
				annotations := map[string]string{v1beta1.DeviceAnnotationRenderedVersion: version}
				return &v1beta1.Device{Metadata: v1beta1.ObjectMeta{Annotations: &annotations}, Spec: &v1beta1.DeviceSpec{ConfigResources: &resources, Config: files}}
			}
			apply := func(current, desired *v1beta1.DeviceSpec) {
				outputs, err := mgr.Sync(ctx, desired)
				Expect(err).NotTo(HaveOccurred())
				Expect(controller.Sync(ctx, current, desired, config.WithHandlerOutputPaths(outputs))).To(Succeed())
			}
			prepare := func(current, desired *v1beta1.DeviceSpec, wantStaged bool) string {
				resolver.BeforeUpdate(desired)
				Expect(mgr.BeforeUpdate(ctx, current, desired)).To(Succeed())
				path, ok := mgr.StagedPath(authPath)
				Expect(ok).To(Equal(wantStaged))
				if wantStaged {
					Expect(path).To(BeAnExistingFile())
				}
				return path
			}
			v10 := newDevice("10", rand.Text(), false)
			apply(&v1beta1.DeviceSpec{}, v10.Spec)
			stable, err := os.Stat(rw.PathFor(stablePath))
			Expect(err).NotTo(HaveOccurred())
			v11Password := password
			if failPull {
				v11Password = rand.Text()
			}
			v11 := newDevice("11", v11Password, true)
			orphan := prepare(v10.Spec, v11.Spec, true)
			Expect(rw.PathFor(caPath)).To(BeAnExistingFile())
			Expect(os.ReadFile(rw.PathFor(rotatedPath))).To(Equal(rotatedCA))
			committedAuth, err := rw.ReadFile(authPath)
			Expect(err).NotTo(HaveOccurred())

			By("preparing the saved spec after restart")
			mgr, resolver = start()
			selected := v11
			before, err := json.Marshal(selected)
			Expect(err).NotTo(HaveOccurred())
			stage := prepare(v10.Spec, selected.Spec, true)
			Expect(orphan).NotTo(BeAnExistingFile())
			ordinary, err := rw.ReadFile(ordinaryFile)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(ordinary)).To(Equal("10"))
			_, trustErr := client.ListRegistryReferrers(ctx, rw, tlsSubject)
			Expect(trustErr).NotTo(HaveOccurred())
			Expect(os.ReadFile(rw.PathFor(rotatedPath))).To(Equal(rotatedCA))

			setStorage(work, "preparation")
			pullOpts := resolver.Options(dependency.PullConfigSpec{
				Paths: registryconfig.ContainerAuthPaths(account.HomeDir), UseGenerated: true,
				OptionFn: func(path string) client.ClientOption {
					if stage == "" {
						Expect(path).To(Equal(authPath))
						path = rw.PathFor(path)
					} else {
						Expect(path).To(Equal(stage))
					}
					return client.WithPullSecret(path)
				},
			})()
			_, pullErr := podman.Pull(ctx, authEndpoint+"/"+applicationRepo+":latest", pullOpts...)
			if failPull {
				Expect(pullErr).To(MatchError(deviceerrors.ErrAuthenticationFailed))
				apply(selected.Spec, v10.Spec)
				Expect(mgr.Cleanup()).To(Succeed())
				Expect(rw.PathFor(caPath)).NotTo(BeAnExistingFile())
				Expect(os.ReadFile(rw.PathFor(rotatedPath))).To(Equal(ca))
				Expect(os.ReadFile(rw.PathFor(authPath))).To(Equal(committedAuth))
				Expect(os.ReadFile(rw.PathFor(ordinaryFile))).To(Equal([]byte("10")))
			} else {
				Expect(pullErr).NotTo(HaveOccurred())
				apply(v10.Spec, selected.Spec)
				Expect(mgr.AfterUpdate(ctx, selected.Spec)).To(Succeed())
			}
			if stage != "" {
				Expect(stage).NotTo(BeAnExistingFile())
			}
			unchanged, err := os.Stat(rw.PathFor(stablePath))
			Expect(err).NotTo(HaveOccurred())
			Expect(os.SameFile(stable, unchanged)).To(BeTrue())
			after, err := json.Marshal(selected)
			Expect(err).NotTo(HaveOccurred())
			Expect(after).To(Equal(before))
		},
		Entry("restart should resume and commit", false),
		Entry("failed preparation should restore committed files", true),
	)
})
