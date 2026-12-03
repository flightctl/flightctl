package registryauth_test

import (
	"crypto/rand"
	"encoding/json"
	"errors"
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
		func(ctx SpecContext, supersede, failPull bool) {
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
			tlsSubject := tlsEndpoint + "/" + trustRepo + "@" + publishTestImage(ctx, work, tlsImage, "--cert-dir", certs)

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
			committedPassword := rand.Text()
			if supersede {
				committedPassword = password
			}
			v10 := newDevice("10", committedPassword, false)
			apply(&v1beta1.DeviceSpec{}, v10.Spec)
			stable, err := os.Stat(rw.PathFor(stablePath))
			Expect(err).NotTo(HaveOccurred())
			v11Password := password
			if failPull || supersede {
				v11Password = rand.Text()
			}
			v11 := newDevice("11", v11Password, true)
			orphan := prepare(v10.Spec, v11.Spec, true)
			Expect(rw.PathFor(caPath)).To(BeAnExistingFile())
			Expect(os.ReadFile(rw.PathFor(rotatedPath))).To(Equal(rotatedCA))
			committedAuth, err := rw.ReadFile(authPath)
			Expect(err).NotTo(HaveOccurred())

			By("preparing the saved or newly selected spec after restart")
			mgr, resolver = start()
			selected := v11
			if supersede {
				v12Password := password
				if failPull {
					v12Password = rand.Text()
				}
				selected = newDevice("12", v12Password, false)
			}
			before, err := json.Marshal(selected)
			Expect(err).NotTo(HaveOccurred())
			stage := prepare(v10.Spec, selected.Spec, !supersede || failPull)
			Expect(orphan).NotTo(BeAnExistingFile())
			ordinary, err := rw.ReadFile(ordinaryFile)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(ordinary)).To(Equal("10"))
			_, trustErr := client.ListRegistryReferrers(ctx, rw, tlsSubject)
			if supersede {
				Expect(trustErr).To(MatchError(untrustedCA))
				Expect(rw.PathFor(caPath)).NotTo(BeAnExistingFile())
				Expect(os.ReadFile(rw.PathFor(rotatedPath))).To(Equal(ca))
			} else {
				Expect(trustErr).NotTo(HaveOccurred())
				Expect(os.ReadFile(rw.PathFor(rotatedPath))).To(Equal(rotatedCA))
			}

			setStorage(work, "preparation")
			pullOpts := resolver.Options(dependency.PullConfigSpec{
				Paths: registryconfig.ContainerAuthPaths(account.HomeDir), UseDeliveredRegistryConfig: true,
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

			if !supersede && !failPull {
				By("reconciling version 12 after version 11 has committed")
				v12 := newDevice("12", password, false)
				prepare(v11.Spec, v12.Spec, false)
				Expect(rw.PathFor(caPath)).To(BeAnExistingFile(), "committed trust remains until ordinary commit")
				apply(v11.Spec, v12.Spec)
				Expect(mgr.AfterUpdate(ctx, v12.Spec)).To(Succeed())
				Expect(rw.PathFor(caPath)).NotTo(BeAnExistingFile())
			}
		},
		Entry("restart should resume and then commit in order", false, false),
		Entry("failed preparation should restore committed files", false, true),
		Entry("supersession should reconcile trust before the selected version pulls", true, false),
		Entry("the selected version can fail and roll back to the committed set", true, true),
	)

	It("When live auth publication is interrupted the next selected anonymous pull should not reuse it", func(ctx SpecContext) {
		work := GinkgoT().TempDir()
		password := rand.Text()
		_, endpoint := startRegistry(ctx, work, password)
		configurePodman(work, endpoint)
		setStorage(work, "publisher")
		publishFixtures(ctx, executer.NewCommonExecuter(), work, endpoint, password, []string{applicationRepo})

		logger := log.NewPrefixLogger("registry-auth-recovery")
		backoff := poll.Config{BaseDelay: 20 * time.Millisecond, Factor: 1, MaxSteps: 1}
		podman, err := client.NewPodmanFactory(logger, backoff, fileio.NewReadWriterFactory(""))(v1beta1.CurrentProcessUsername)
		Expect(err).NotTo(HaveOccurred())
		account, err := userutil.LookupExecutionUser(v1beta1.CurrentProcessUsername)
		Expect(err).NotTo(HaveOccurred())
		root := filepath.Join(work, "device-root")
		for _, dir := range []string{account.HomeDir, dataDir, os.TempDir(), filepath.Dir(consts.ContainersRegistriesConfPath)} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		factory := fileio.NewReadWriterFactory(root)
		rw, err := factory(v1beta1.CurrentProcessUsername)
		Expect(err).NotTo(HaveOccurred())
		paths := registryconfig.ContainerAuthPaths(account.HomeDir)
		interrupted := errors.New("interrupted after durable live auth replacement")
		breaking := registryconfig.NewManager(func(user v1beta1.Username) (fileio.ReadWriter, error) {
			rw, err := factory(user)
			return interruptedAuthWriter{ReadWriter: rw, path: paths[0], interruption: interrupted}, err
		}, dataDir)
		DeferCleanup(breaking.Cleanup)

		v10 := &v1beta1.DeviceSpec{}
		v11 := &v1beta1.DeviceSpec{ConfigResources: &[]v1beta1.ConfigResource{authResource(endpoint, password, nil)}}
		Expect(breaking.BeforeUpdate(ctx, v10, v11)).To(Succeed())
		_, err = breaking.Sync(ctx, v11)
		Expect(errors.Is(err, interrupted)).To(BeTrue())
		image := endpoint + "/" + applicationRepo + ":latest"
		setStorage(work, "before-recovery")
		_, err = podman.Pull(ctx, image, client.WithPullSecret(rw.PathFor(paths[0])))
		Expect(err).NotTo(HaveOccurred(), "the interrupted commit published a working credential")

		By("preparing the selected anonymous version after restarting")
		v12 := &v1beta1.DeviceSpec{ConfigResources: &[]v1beta1.ConfigResource{anonymousResource(endpoint, v1beta1.RegistrySchemeHTTP, false, nil)}}
		restarted := registryconfig.NewManager(factory, dataDir)
		resolver := dependency.NewPullConfigResolver(logger, factory, dependency.WithGeneratedConfigSource(restarted))
		DeferCleanup(restarted.Cleanup)
		DeferCleanup(resolver.Cleanup)
		resolver.BeforeUpdate(v12)
		Expect(restarted.BeforeUpdate(ctx, v10, v12)).To(Succeed())
		setStorage(work, "selected")
		options := resolver.Options(dependency.PullConfigSpec{
			Paths: paths, UseDeliveredRegistryConfig: true,
			OptionFn: func(path string) client.ClientOption {
				if path == paths[0] {
					path = rw.PathFor(path)
				}
				return client.WithPullSecret(path)
			},
		})()
		_, err = podman.Pull(ctx, image, options...)
		Expect(err).To(MatchError(deviceerrors.ErrAuthenticationFailed))
		Expect(rw.PathFor(paths[0])).NotTo(BeAnExistingFile())

		By("rolling back the failed preparation to the committed spec")
		outputs, err := restarted.Sync(ctx, v10)
		Expect(err).NotTo(HaveOccurred())
		Expect(outputs).To(BeEmpty())
		Expect(restarted.Cleanup()).To(Succeed())
		Expect(rw.PathFor(paths[0])).NotTo(BeAnExistingFile())
	})

	It("When a named account moves it should recover staging and withdraw the recorded destination", func(ctx SpecContext) {
		const oldHome, newHome = "/srv/old-workload", "/srv/new-workload"
		const uid, gid = 1, 1
		root := GinkgoT().TempDir()
		GinkgoT().Setenv("TMPDIR", "/tmp")
		for _, dir := range []string{oldHome, newHome, dataDir, "/tmp", filepath.Dir(consts.ContainersRegistriesConfPath)} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		for _, home := range []string{oldHome, newHome} {
			Expect(os.Chown(filepath.Join(root, home), uid, gid)).To(Succeed())
		}
		user := v1beta1.Username("workload")
		factory := fileio.NewReadWriterFactory(root)
		start := func(home string) registryconfig.Manager {
			mgr := registryconfig.NewManager(factory, dataDir, registryconfig.WithAccountLookup(func(name v1beta1.Username) (userutil.Account, error) {
				Expect(name).To(Equal(user))
				return userutil.Account{HomeDir: home, UID: uid, GID: gid}, nil
			}))
			DeferCleanup(mgr.Cleanup)
			return mgr
		}
		cfg := &v1beta1.DeviceSpec{ConfigResources: &[]v1beta1.ConfigResource{authResource("registry.example.com", rand.Text(), &user)}}
		_, err := start(oldHome).Sync(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		oldPath, newPath := filepath.Join(oldHome, consts.ContainersAuthRelativePath), filepath.Join(newHome, consts.ContainersAuthRelativePath)
		moving := start(newHome)
		Expect(moving.BeforeUpdate(ctx, cfg, cfg)).To(Succeed())
		orphan, ok := moving.StagedPath(newPath)
		Expect(ok).To(BeTrue())
		Expect(filepath.Join(root, oldPath)).NotTo(BeAnExistingFile())
		Expect(filepath.Join(root, newPath)).NotTo(BeAnExistingFile())
		restarted := start(newHome)
		Expect(restarted.BeforeUpdate(ctx, cfg, cfg)).To(Succeed())
		Expect(orphan).NotTo(BeAnExistingFile())
		outputs, err := restarted.Sync(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(outputs).To(ContainElement(newPath))
		Expect(restarted.AfterUpdate(ctx, cfg)).To(Succeed())
		Expect(filepath.Join(root, oldPath)).NotTo(BeAnExistingFile())
		Expect(filepath.Join(root, newPath)).To(BeAnExistingFile())
	})
})

type interruptedAuthWriter struct {
	fileio.ReadWriter
	path         string
	interruption error
}

func (w interruptedAuthWriter) OpenAnchor(path string, opts fileio.DirOptions) (fileio.Anchor, error) {
	a, err := w.ReadWriter.OpenAnchor(path, opts)
	return interruptedAuthAnchor{Anchor: a, writer: w}, err
}

type interruptedAuthAnchor struct {
	fileio.Anchor
	writer interruptedAuthWriter
}

func (a interruptedAuthAnchor) OpenDir(name string, opts fileio.DirOptions) (fileio.Anchor, error) {
	dir, err := a.Anchor.OpenDir(name, opts)
	return interruptedAuthAnchor{Anchor: dir, writer: a.writer}, err
}

func (a interruptedAuthAnchor) ReplaceFileDurable(name string, data []byte, mode os.FileMode, opts ...fileio.ReplaceOption) error {
	if err := a.Anchor.ReplaceFileDurable(name, data, mode, opts...); err != nil {
		return err
	}
	if filepath.Join(a.Path(), name) == a.writer.path {
		return a.writer.interruption
	}
	return nil
}
