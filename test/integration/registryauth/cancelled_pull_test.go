package registryauth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/dependency"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/internal/agent/device/resource"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Cancelled image pulls", Serial, func() {
	It("When the desired images are dropped during a pull it should stop the pull and prefetch the next images", func(ctx SpecContext) {
		// The registry holds every request until the client gives up, and later knows no image.
		var holding atomic.Bool
		holding.Store(true)
		requests := make(chan struct{}, 100)
		aborted := make(chan struct{}, 100)
		registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests <- struct{}{}
			if holding.Load() {
				<-r.Context().Done()
				aborted <- struct{}{}
				return
			}
			http.NotFound(w, r)
		}))
		DeferCleanup(registry.Close)
		endpoint := strings.TrimPrefix(registry.URL, "http://")
		work := GinkgoT().TempDir()
		configurePodman(work, endpoint)
		setStorage(work, "device")

		logger := log.NewPrefixLogger("cancelled-pull-it")
		factory := fileio.NewReadWriterFactory("")
		rw, err := factory(v1beta1.CurrentProcessUsername)
		Expect(err).NotTo(HaveOccurred())
		backoff := poll.Config{BaseDelay: 20 * time.Millisecond, Factor: 1, MaxSteps: 1}
		prefetch := dependency.NewPrefetchManager(logger, client.NewPodmanFactory(logger, backoff, factory), client.NewSkopeoFactory(logger, factory),
			nil, rw, util.Duration(time.Minute), resource.NewManager(logger, nil, v1beta1.OsModeImage), backoff)
		workerCtx, cancel := context.WithCancel(ctx)
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			prefetch.Run(workerCtx)
		}()
		DeferCleanup(func() {
			prefetch.Cleanup()
			cancel()
			Eventually(workerDone, "10s").Should(BeClosed())
		})
		desire := func(images ...string) {
			prefetch.RegisterOCICollector(&appCollector{collect: func(context.Context, *v1beta1.DeviceSpec) (*dependency.OCICollection, error) {
				var targets dependency.OCIPullTargetsByUser
				for _, image := range images {
					targets = targets.Add(v1beta1.CurrentProcessUsername, dependency.OCIPullTarget{Type: dependency.OCITypePodmanImage, Reference: endpoint + "/" + image + ":latest"})
				}
				return &dependency.OCICollection{Targets: targets}, nil
			}})
		}
		beforeUpdate := func() error { return prefetch.BeforeUpdate(ctx, &v1beta1.DeviceSpec{}, &v1beta1.DeviceSpec{}) }

		desire("pulling", "queued")
		Expect(beforeUpdate()).To(MatchError(deviceerrors.ErrPrefetchNotReady))
		Eventually(requests, "20s").Should(Receive())
		prefetch.Cleanup()
		Eventually(aborted, "10s").Should(Receive())
		Expect(prefetch.StatusMessage(ctx)).To(Equal("No images to prefetch"))
		Consistently(requests, "200ms", "20ms").ShouldNot(Receive(), "the queued image should not be pulled")

		holding.Store(false)
		desire("next")
		var pullErr error
		Eventually(func() bool {
			pullErr = beforeUpdate()
			return !errors.Is(pullErr, deviceerrors.ErrPrefetchNotReady)
		}, "20s", "50ms").Should(BeTrue())
		Expect(pullErr).To(MatchError(ContainSubstring(endpoint + "/next")))
		Expect(requests).To(Receive())
	})
})
