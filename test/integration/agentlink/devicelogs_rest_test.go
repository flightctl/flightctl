// This file covers the whole retrieval path, from an HTTP request to a
// journalctl invocation or a contained file open and back.
//
// Everything between the two ends is the production code: the real REST
// handler, the real service, the real dispatcher against a real Redis, a real
// WebSocket carrying real envelopes, and the agent's real method handler and
// journal scan. Only the two ends are stood in for -- the device lookup, which
// would otherwise pull a database into a test about logs, and journalctl,
// because a build container has no populated journal and a test that read one
// would assert nothing repeatable.
//
// What it establishes that the unit tests cannot is that the pieces compose:
// that a query string becomes the filters journalctl is actually invoked with,
// that the records come back through the dispatcher in order, and that the
// error-timing rule holds across the whole chain rather than only against a
// hand-fed channel.
package agentlink_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	agentclient "github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/logs"
	"github.com/flightctl/flightctl/internal/agentlink"
	wire "github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	convert "github.com/flightctl/flightctl/internal/api/convert/v1beta1"
	"github.com/flightctl/flightctl/internal/api/server"
	"github.com/flightctl/flightctl/internal/auth"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/kvstore"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	devicelogsservice "github.com/flightctl/flightctl/internal/service/devicelogs"
	transportv1beta1 "github.com/flightctl/flightctl/internal/transport/v1beta1"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
)

// knownDevices answers the one lookup the log service makes. Every other
// method is unimplemented and panics, so a retrieval that reached for the
// database for any other reason would fail loudly rather than silently
// acquiring a dependency this endpoint is not supposed to have.
type knownDevices struct {
	deviceservice.Service
	known map[string]bool
	// versions is what each device reports as its agent version. A device
	// absent from it reports no status at all, which is the ordinary case
	// here and is read as an unknown version rather than an old one.
	versions map[string]string
}

func (d *knownDevices) GetDevice(_ context.Context, _ uuid.UUID, name string) (*domain.Device, domain.Status) {
	if !d.known[name] {
		return nil, domain.StatusResourceNotFound("Device", name)
	}
	device := &domain.Device{Metadata: domain.ObjectMeta{Name: &name}}
	if version, reported := d.versions[name]; reported {
		device.Status = &api.DeviceStatus{
			SystemInfo: api.DeviceSystemInfo{AgentVersion: version},
		}
	}
	return device, domain.StatusOK()
}

// grantOnly authorizes exactly one resource and operation and refuses every
// other. It stands for a principal a deployment's own authorization backend
// may define: every shipped role that holds console access also holds log
// access, so the console-only direction has no built-in role to express it.
type grantOnly struct {
	resource string
	op       string
}

func (g grantOnly) CheckPermission(_ context.Context, resource, op string) (bool, error) {
	return resource == g.resource && op == g.op, nil
}

func (g grantOnly) GetUserPermissions(context.Context) (*api.PermissionList, error) {
	return nil, nil
}

// streamRecorder is a response writer a spec may read while the handler is
// still writing to it.
//
// httptest.ResponseRecorder cannot be read that way: its body is a plain
// buffer, so watching a stream in progress through one is a data race. Every
// spec that ends a request mid-flight needs to know the request really was
// mid-flight, and this is what lets it wait for that rather than assume it.
type streamRecorder struct {
	mu     sync.Mutex
	header http.Header
	code   int
	body   strings.Builder
}

func newStreamRecorder() *streamRecorder {
	return &streamRecorder{header: make(http.Header), code: http.StatusOK}
}

func (s *streamRecorder) Header() http.Header { return s.header }

func (s *streamRecorder) WriteHeader(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.code = code
}

func (s *streamRecorder) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.body.Write(p)
}

// Flush is what the transport asks for after every record, so implementing it
// keeps the delivery pattern the same as the server's.
func (s *streamRecorder) Flush() {}

func (s *streamRecorder) status() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.code
}

func (s *streamRecorder) written() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.body.String()
}

var _ = Describe("Device logs over the REST endpoint", Ordered, func() {
	var (
		kv      kvstore.KVStore
		cleanup func()
		logger  *logrus.Logger
	)

	BeforeAll(func() {
		redisCtx := testutil.InitSuiteTracerForGinkgo("Device Logs REST Suite")
		Expect(integrationstack.EnsureRunning(redisCtx)).To(Succeed())

		host, port, password, done, err := testdb.CreateTestRedis(redisCtx, flightlog.InitLogs())
		Expect(err).ToNot(HaveOccurred())
		cleanup = done

		kv, err = kvstore.NewKVStore(redisCtx, flightlog.InitLogs(), host, port, password)
		Expect(err).ToNot(HaveOccurred())

		logger = logrus.New()
		logger.SetOutput(io.Discard)
	})

	AfterAll(func() {
		if kv != nil {
			kv.Close()
		}
		if cleanup != nil {
			cleanup()
		}
	})

	// serveUnder brings up one device whose link this replica holds, under a
	// given service line cap and reporting the given agent versions, and
	// returns a function that serves one HTTP request against it into a
	// writer the caller supplies, under a context the caller owns.
	//
	// Owning both is what lets a spec watch a stream while it is still open
	// and end it the way a client that walks away ends one. Almost nothing
	// needs that, so endpointFor below supplies a recorder and a context of
	// its own, and is what the specs use.
	//
	// A device named in versions reports that string; one that is not
	// reports no status at all, which is how an agent that has not sent a
	// status yet presents and is read as an unknown version.
	// guard, when set, wraps the mounted router the way the server wraps it
	// with its middlewares, so a spec can exercise the route as it is
	// actually reached rather than rebuilding the chain beside it.
	serveUnder := func(pair *linkPair, device string, versions map[string]string, maxLines int64, guard func(http.Handler) http.Handler) func(ctx context.Context, w http.ResponseWriter, device, query string) {
		GinkgoHelper()

		ctx := context.Background()
		orgID := uuid.New()
		replicaID := "replica-" + uuid.NewString()
		linkID := "link-" + uuid.NewString()

		registry := agentlink.NewRegistry(kv, replicaID, logger)
		lease, err := registry.Register(ctx, orgID, device, linkID)
		Expect(err).ToNot(HaveOccurred())
		// Released against a fresh context so cleanup still runs when the
		// spec's own context is already cancelled. The error is reported
		// rather than asserted: after the final spec of this Ordered
		// container, AfterAll closes the KV store before these cleanups run,
		// so the release fails on a closed client as a matter of teardown
		// order. Reporting keeps a genuine failure visible without turning
		// that expected shutdown into a failed spec.
		DeferCleanup(func() {
			if err := lease.Release(context.Background()); err != nil {
				GinkgoWriter.Printf("releasing agent link lease for %s during cleanup: %v\n", device, err)
			}
		})

		holder := agentlink.NewHolder()
		DeferCleanup(holder.Add(orgID, device, linkID, pair.service))

		dispatcher := agentlink.NewDispatcher(kv, registry, holder, replicaID, logger)
		known := map[string]bool{device: true}
		for name := range versions {
			known[name] = true
		}
		logs, err := devicelogsservice.NewServiceHandler(
			&knownDevices{known: known, versions: versions}, dispatcher, maxLines, logger)
		Expect(err).ToNot(HaveOccurred())

		handler := transportv1beta1.NewTransportHandler(
			nil, nil, nil, devicelogsservice.WrapWithTracing(logs), nil, nil, nil, nil, nil, nil,
			nil, nil, nil, nil, nil, convert.NewConverter(), nil, nil, nil, nil)

		// Routed through the generated wrapper rather than called directly, so
		// the query string is bound by the same code that binds it in the
		// server.
		var entry http.Handler = server.HandlerWithOptions(handler, server.ChiServerOptions{})
		if guard != nil {
			entry = guard(entry)
		}

		return func(ctx context.Context, w http.ResponseWriter, device, query string) {
			target := fmt.Sprintf("/devices/%s/logs?%s", url.PathEscape(device), query)
			r := httptest.NewRequest(http.MethodGet, target, nil)
			r = r.WithContext(context.WithValue(ctx, consts.OrganizationIDCtxKey, orgID))
			entry.ServeHTTP(w, r)
		}
	}

	// endpointFor is serveUnder with a recorder and a context per request, so
	// a call returns when the answer is complete. It is what every spec that
	// is not about watching or ending a live stream uses.
	endpointFor := func(pair *linkPair, device string, versions map[string]string, maxLines int64, guard func(http.Handler) http.Handler) func(device, query string) *httptest.ResponseRecorder {
		GinkgoHelper()
		serve := serveUnder(pair, device, versions, maxLines, guard)
		return func(device, query string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			serve(context.Background(), w, device, query)
			return w
		}
	}

	// endpointReporting is the same thing under the default cap, for a device
	// reporting the given agent versions: the cap is then never the thing
	// under test.
	endpointReporting := func(pair *linkPair, device string, versions map[string]string) func(device, query string) *httptest.ResponseRecorder {
		GinkgoHelper()
		return endpointFor(pair, device, versions, wire.DefaultMaxLines, nil)
	}

	// endpointWithLineCap is the same thing under a given cap, for a device
	// that reports no agent version: the capability check is then never the
	// thing under test.
	endpointWithLineCap := func(pair *linkPair, device string, maxLines int64) func(device, query string) *httptest.ResponseRecorder {
		GinkgoHelper()
		return endpointFor(pair, device, nil, maxLines, nil)
	}

	// endpoint is the same thing under the default cap for a device that
	// reports no agent version, which is what almost every spec wants:
	// neither the cap nor the capability check is then the thing under test.
	endpoint := func(pair *linkPair, device string) func(device, query string) *httptest.ResponseRecorder {
		GinkgoHelper()
		return endpointFor(pair, device, nil, wire.DefaultMaxLines, nil)
	}

	// records splits a JSONL body, asserting each line is one JSON object.
	records := func(body string) []api.DeviceLogRecord {
		GinkgoHelper()
		var out []api.DeviceLogRecord
		scanner := bufio.NewScanner(strings.NewReader(body))
		for scanner.Scan() {
			var record api.DeviceLogRecord
			Expect(json.Unmarshal(scanner.Bytes(), &record)).To(Succeed(), "line is not one JSON object: %s", scanner.Text())
			out = append(out, record)
		}
		Expect(scanner.Err()).ToNot(HaveOccurred())
		return out
	}

	// status decodes an error body.
	status := func(body string) api.Status {
		GinkgoHelper()
		var s api.Status
		Expect(json.Unmarshal([]byte(body), &s)).To(Succeed())
		return s
	}

	Context("when a caller asks a connected device for its journal", func() {
		It("should return the rendered lines and reach journalctl with the requested filters", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith(
				"Nov 17 09:14:02 dev-01 agent[912]: syncing spec v42\n"+
					"Nov 17 09:14:03 dev-01 agent[912]: spec v42 applied\n", "", 0)

			call := endpoint(pair, "dev-01")
			w := call("dev-01", "source=journal&units=flightctl-agent.service&units=crio.*&priority=warning&boot=current&sinceTime=2026-11-17T09:00:00Z")

			Expect(w.Code).To(Equal(http.StatusOK))
			Expect(w.Header().Get("Content-Type")).To(Equal(transportv1beta1.ContentTypeJSONL))

			// Concatenating is all a reader does: how the agent chunked the
			// snapshot decides how many records arrive and never which lines
			// they contain.
			got := records(w.Body.String())
			var content strings.Builder
			for _, record := range got {
				Expect(record.Status).To(BeNil(), "a successful response carries no terminal record")
				content.WriteString(*record.Content)
			}
			Expect(content.String()).To(Equal(
				"Nov 17 09:14:02 dev-01 agent[912]: syncing spec v42\n" +
					"Nov 17 09:14:03 dev-01 agent[912]: spec v42 applied\n"))

			// Every filter crossed the whole chain as data in an argv array,
			// and the priority travelled as its syslog number.
			args := pair.journalctl.argsOf(0)
			Expect(args).To(ContainElements("-u", "flightctl-agent.service"))
			Expect(args).To(ContainElements("-u", "crio.*"))
			Expect(args).To(ContainElements("-p", "4"))
			Expect(args).To(ContainElements("-b", "0"))
			Expect(args).To(ContainElement("2026-11-17 09:00:00.000000 UTC"))
		})

		It("should page in rendered lines rather than journal entries", func() {
			pair := newLinkPair()
			// One entry rendering to three lines, which is why an entry budget
			// cannot implement the window on its own.
			pair.journalctl.answerWith("a-1\nb-1\nb-2\nb-3\nc-1\n", "", 0)
			call := endpoint(pair, "dev-page")

			content := func(query string) string {
				w := call("dev-page", query)
				Expect(w.Code).To(Equal(http.StatusOK))
				var b strings.Builder
				for _, record := range records(w.Body.String()) {
					Expect(record.Status).To(BeNil())
					b.WriteString(*record.Content)
				}
				return b.String()
			}

			Expect(content("source=journal&tailLines=2")).To(Equal("b-3\nc-1\n"))
			Expect(content("source=journal&tailLines=2&lineOffset=2")).To(Equal("b-1\nb-2\n"))
			Expect(content("source=journal&lineOffset=3")).To(Equal("b-3\nc-1\n"))
		})

		It("should truncate at the configured line cap and still succeed", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("a-1\na-2\na-3\na-4\na-5\n", "", 0)
			call := endpointWithLineCap(pair, "dev-cap", 2)

			w := call("dev-cap", "source=journal")

			// A cap reached is a success. The status stays 200, no terminal
			// record appears, and the final content record says what happened.
			Expect(w.Code).To(Equal(http.StatusOK))
			got := records(w.Body.String())
			Expect(got).ToNot(BeEmpty())

			var content strings.Builder
			for _, record := range got {
				Expect(record.Status).To(BeNil(), "a truncation is a success and carries no terminal record")
				content.WriteString(*record.Content)
			}
			Expect(content.String()).To(Equal("a-1\na-2\n"))
			Expect(*got[len(got)-1].Truncated).To(BeTrue())
		})

		It("should not mark a response truncated when the cap was not reached", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("a-1\na-2\n", "", 0)
			call := endpointWithLineCap(pair, "dev-uncapped", 5)

			w := call("dev-uncapped", "source=journal")

			Expect(w.Code).To(Equal(http.StatusOK))
			for _, record := range records(w.Body.String()) {
				Expect(*record.Truncated).To(BeFalse())
			}
		})

		It("should apply the cap to the window a caller paged to", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("a-1\na-2\na-3\na-4\na-5\na-6\n", "", 0)
			call := endpointWithLineCap(pair, "dev-cap-page", 2)

			// tailLines asks for more than the deployment returns, so the
			// window keeps its end and loses its oldest lines.
			w := call("dev-cap-page", "source=journal&tailLines=5")

			Expect(w.Code).To(Equal(http.StatusOK))
			got := records(w.Body.String())
			var content strings.Builder
			for _, record := range got {
				content.WriteString(*record.Content)
			}
			Expect(content.String()).To(Equal("a-5\na-6\n"))
			Expect(*got[len(got)-1].Truncated).To(BeTrue())
		})

		It("should refuse a byte-denominated parameter rather than ignoring it", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("a-1\n", "", 0)
			call := endpoint(pair, "dev-bytes")

			w := call("dev-bytes", "source=journal&limitBytes=1024")

			Expect(w.Code).To(Equal(http.StatusBadRequest))
			Expect(status(w.Body.String()).Reason).To(Equal(devicelogsservice.ReasonInvalidParameters))
			Expect(pair.journalctl.callCount()).To(Equal(0), "a refused request must reach no device")
		})

		It("should carry an entry's embedded newlines inside one record", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("Nov 17 09:14:02 dev-01 agent[912]: traceback\n", "", 0)
			call := endpoint(pair, "dev-multiline")

			w := call("dev-multiline", "source=journal")
			Expect(w.Code).To(Equal(http.StatusOK))
			Expect(strings.Count(w.Body.String(), "\n")).To(Equal(1), "the body must be one line of JSON")
		})

		It("should answer an empty journal with one empty record and no error", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("", "", 0)
			call := endpoint(pair, "dev-empty")

			w := call("dev-empty", "source=journal&units=nothing.service")

			Expect(w.Code).To(Equal(http.StatusOK))
			got := records(w.Body.String())
			Expect(got).To(HaveLen(1))
			Expect(*got[0].Content).To(BeEmpty())
			Expect(got[0].Status).To(BeNil(), "an empty result is a success, not a failure")
		})
	})

	Context("when the retrieval cannot be served", func() {
		It("should reject invalid parameters before the request reaches the device", func() {
			pair := newLinkPair()
			call := endpoint(pair, "dev-invalid")

			for query, expected := range map[string]string{
				"source=journal&units=fctl-%5Bab%5D%2A.service":                 "units",
				"source=journal&sinceSeconds=30&sinceTime=2026-11-17T09:00:00Z": "sinceTime",
				"source=journal&follow=true&lineOffset=0":                       "lineOffset",
				"source=journal&path=%2Fvar%2Flog%2Fmessages":                   "path",
				"source=file": "path",
			} {
				w := call("dev-invalid", query)
				Expect(w.Code).To(Equal(http.StatusBadRequest), "query %q", query)

				s := status(w.Body.String())
				Expect(s.Reason).To(Equal(devicelogsservice.ReasonInvalidParameters), "query %q", query)
				Expect(s.Message).To(ContainSubstring(expected), "query %q", query)
			}
			Expect(pair.journalctl.callCount()).To(BeZero(), "a rejected request must start no device work")
		})

		It("should refuse a path outside the permitted root as not permitted", func() {
			pair := newLinkPair()
			call := endpoint(pair, "dev-path")

			w := call("dev-path", "source=file&path=%2Fetc%2Fshadow")

			Expect(w.Code).To(Equal(http.StatusBadRequest))
			Expect(status(w.Body.String()).Reason).To(Equal(devicelogsservice.ReasonSourceNotPermitted))
			Expect(pair.journalctl.callCount()).To(BeZero())
		})

		It("should refuse a path the caller may not read with one reason whichever constraint it broke", func() {
			pair := newLinkPair()
			call := endpoint(pair, "dev-shape")

			// A supplied path that breaks any of the constraints is a
			// containment verdict, not a malformed parameter: the caller is
			// told the path is not permitted whichever one it was, and the
			// request reaches no device either way.
			for _, query := range []string{
				"source=file&path=%2Fetc%2Fshadow",
				"source=file&path=%2Fvar%2Flog%2Fsub%2F",
				"source=file&path=%2Fvar%2Flog%2F..%2F..%2Fetc%2Fshadow",
				"source=file&path=messages",
			} {
				w := call("dev-shape", query)
				Expect(w.Code).To(Equal(http.StatusBadRequest), "query %q", query)
				Expect(status(w.Body.String()).Reason).
					To(Equal(devicelogsservice.ReasonSourceNotPermitted), "query %q", query)
			}

			// Omission is the one path failure that is not a refusal: the
			// request is incomplete rather than reaching somewhere forbidden.
			w := call("dev-shape", "source=file")
			Expect(w.Code).To(Equal(http.StatusBadRequest))
			Expect(status(w.Body.String()).Reason).To(Equal(devicelogsservice.ReasonInvalidParameters))

			Expect(pair.journalctl.callCount()).To(BeZero(), "no refused path may start device work")
		})

		It("should report a device that does not exist as not found", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("a line\n", "", 0)
			call := endpoint(pair, "dev-known")

			// The device lookup is what separates a name that does not exist
			// from an enrolled device that cannot be reached. Without it both
			// would present as "no registration".
			Expect(call("dev-known", "source=journal").Code).To(Equal(http.StatusOK))

			missing := call("dev-absent", "source=journal")
			Expect(missing.Code).To(Equal(http.StatusNotFound))
			Expect(status(missing.Body.String()).Status).To(Equal("Failure"))
			Expect(pair.journalctl.callCount()).To(Equal(1), "the unknown device must start no device work")
		})

		It("should refuse an agent below the minimum version before reaching the device", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("a line\n", "", 0)
			call := endpointReporting(pair, "dev-old", map[string]string{"dev-old": "v1.4.0"})

			w := call("dev-old", "source=journal")

			Expect(w.Code).To(Equal(http.StatusNotImplemented))
			Expect(status(w.Body.String()).Reason).To(Equal(devicelogsservice.ReasonCapabilityUnsupported))
			// The point of checking the version is to not ask an agent that
			// cannot answer, so nothing may reach the device.
			Expect(pair.journalctl.callCount()).To(Equal(0))
		})

		It("should serve an agent at the minimum version", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("a line\n", "", 0)
			call := endpointReporting(pair, "dev-new", map[string]string{"dev-new": "v1.5.0"})

			Expect(call("dev-new", "source=journal").Code).To(Equal(http.StatusOK))
			Expect(pair.journalctl.callCount()).To(Equal(1))
		})

		It("should serve an agent whose version is a pre-release of the minimum", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("a line\n", "", 0)
			call := endpointReporting(pair, "dev-rc", map[string]string{"dev-rc": "v1.5.0-rc1-12-gabcdef123"})

			Expect(call("dev-rc", "source=journal").Code).To(Equal(http.StatusOK))
		})

		It("should not resolve an unknown version into a capability verdict", func() {
			// The rule V-4 fixes: a device that has reported no version and
			// has no link is unreachable, which is what is actually known
			// about it. It is never reported as too old, because nobody has
			// heard from it at all.
			//
			// This spec waits out the full acceptance budget, because that is
			// how long the dispatcher looks for a registration that will
			// never appear. One case is paid for here and the remaining
			// spellings of an unreadable version -- "unknown", a git branch
			// name, an empty string -- are covered against agentCapability
			// directly, where they cost nothing.
			pair := newLinkPair()
			call := endpointReporting(pair, "dev-linked", map[string]string{"dev-silent": ""})

			w := call("dev-silent", "source=journal")

			Expect(w.Code).To(Equal(http.StatusServiceUnavailable))
			Expect(status(w.Body.String()).Reason).To(Equal(devicelogsservice.ReasonDeviceUnreachable))
		})

		It("should report a device-side failure as a pre-header error with its own reason", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("", "Failed to look up boot: No such boot ID in journal", 1)
			call := endpoint(pair, "dev-boot")

			w := call("dev-boot", "source=journal&boot=previous")

			// The page is assembled before the first byte is sent, so a
			// device-side failure is always pre-header and keeps its own code.
			Expect(w.Code).To(Equal(http.StatusUnprocessableEntity))
			Expect(w.Header().Get("Content-Type")).To(ContainSubstring("application/json"))

			s := status(w.Body.String())
			Expect(s.Kind).To(Equal("Status"))
			Expect(s.Status).To(Equal("Failure"))
			Expect(s.Reason).To(Equal(devicelogsservice.ReasonBootUnavailable))
		})

		It("should stream a followed journal as backlog, a transition and live content", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("backlog-1\nbacklog-2\n"+
				agentclient.JournalCursorPrefix+"s=abc;i=2\n", "", 0)
			pair.journalctl.followReturns("live-1\nlive-2\n")

			// The cap is what ends a healthy follow, so the whole session is
			// observable through one synchronous call.
			call := endpointWithLineCap(pair, "dev-follow", 3)
			w := call("dev-follow", "source=journal&follow=true")

			Expect(w.Code).To(Equal(http.StatusOK))
			Expect(w.Header().Get("Content-Type")).To(Equal(transportv1beta1.ContentTypeJSONL))

			got := records(w.Body.String())
			var text strings.Builder
			var markers int
			for _, r := range got {
				// Every record has one shape, so a caller never has to tell a
				// missing flag from a false one.
				Expect(r.BacklogComplete).ToNot(BeNil())
				Expect(r.Truncated).ToNot(BeNil())
				Expect(r.Rotated).ToNot(BeNil())
				Expect(r.Status).To(BeNil(), "a successful follow carries no terminal record")
				if *r.BacklogComplete {
					markers++
					Expect(*r.Content).To(BeEmpty())
				}
				text.WriteString(*r.Content)
			}
			Expect(markers).To(Equal(1), "the transition is announced exactly once")
			Expect(text.String()).To(Equal("backlog-1\nbacklog-2\nlive-1\n"))
			Expect(text.String()).ToNot(ContainSubstring(agentclient.JournalCursorPrefix))
			Expect(*got[len(got)-1].Truncated).To(BeTrue())

			live := strings.Join(pair.journalctl.liveArgsOf(0), " ")
			Expect(live).To(ContainSubstring("--after-cursor=s=abc;i=2"))
		})

		It("should end a followed journal inside its backlog without announcing a transition", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("b-1\nb-2\nb-3\n"+
				agentclient.JournalCursorPrefix+"s=abc;i=3\n", "", 0)
			// Reached before the backlog runs out, so the session never gets
			// as far as live content.
			call := endpointWithLineCap(pair, "dev-follow-backlog-cap", 2)

			w := call("dev-follow-backlog-cap", "source=journal&follow=true")

			Expect(w.Code).To(Equal(http.StatusOK))
			got := records(w.Body.String())
			Expect(got).ToNot(BeEmpty())

			var text strings.Builder
			for _, r := range got {
				Expect(r.Status).To(BeNil(), "a cap reached is a success, whichever phase reaches it")
				Expect(*r.BacklogComplete).To(BeFalse(),
					"a stream that ends inside its backlog never reaches the transition, so it must not claim to")
				text.WriteString(*r.Content)
			}
			Expect(text.String()).To(Equal("b-1\nb-2\n"))
			Expect(*got[len(got)-1].Truncated).To(BeTrue())
		})

		It("should refuse a follow of a device with no link rather than opening a live read", func() {
			// Like the capability spec above, this waits out the acceptance
			// budget, because that is how long the dispatcher looks for a
			// registration that will never appear. It is paid once: a follow
			// has to be refused by the same lookup a snapshot is, before any
			// live read is opened, and nothing else establishes that.
			pair := newLinkPair()
			call := endpointReporting(pair, "dev-follow-linked", map[string]string{"dev-follow-unlinked": ""})

			w := call("dev-follow-unlinked", "source=journal&follow=true")

			Expect(w.Code).To(Equal(http.StatusServiceUnavailable))
			Expect(status(w.Body.String()).Reason).To(Equal(devicelogsservice.ReasonDeviceUnreachable))
			Expect(pair.journalctl.liveCallCount()).To(BeZero(),
				"an unreachable device must not have a live read opened for it")
			Expect(pair.journalctl.callCount()).To(BeZero())
		})

		It("should report a lost journal resume position as a retrieval failure before the header", func() {
			pair := newLinkPair()
			// Entries with no cursor behind them: nothing to resume after at
			// all, which is the one case the agent can observe and refuse.
			pair.journalctl.answerWith("backlog-1\n", "", 0)

			call := endpoint(pair, "dev-no-cursor")
			w := call("dev-no-cursor", "source=journal&follow=true")

			// Nothing was committed, so this is still an HTTP status rather
			// than an in-band terminal record.
			Expect(w.Code).To(Equal(http.StatusBadGateway))
			Expect(w.Header().Get("Content-Type")).To(ContainSubstring("application/json"))
			s := status(w.Body.String())
			Expect(s.Reason).To(Equal(devicelogsservice.ReasonRetrievalFailed))
			Expect(s.Message).To(ContainSubstring("cursor"))
		})

		It("should report a followed journal that ends on its own as an in-band failure after the header", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("backlog-1\n"+
				agentclient.JournalCursorPrefix+"s=abc;i=1\n", "", 0)
			// The live read ends by itself. A follow has no end of its own,
			// so the session fails -- after the header is already committed.
			pair.journalctl.followReturns("live-1\n")

			call := endpoint(pair, "dev-ends")
			w := call("dev-ends", "source=journal&follow=true")

			Expect(w.Code).To(Equal(http.StatusOK))
			got := records(w.Body.String())
			Expect(len(got)).To(BeNumerically(">=", 2))

			terminal := got[len(got)-1]
			Expect(terminal.Status).ToNot(BeNil(), "the failure is the stream's final record")
			Expect(terminal.Status.Reason).To(Equal(devicelogsservice.ReasonRetrievalFailed))
			Expect(terminal.Content).To(BeNil())
			Expect(terminal.Truncated).To(BeNil(), "a terminal record is never a truncation")
		})
	})

	Context("when a caller asks a connected device for a file", func() {
		// The agent reads only from the permitted root compiled into it, so
		// these are the outcomes whose result does not depend on a fixture
		// existing there. What a file's content and chunking look like is
		// settled against disposable fixture trees where the source is
		// tested; what this adds is that a file-specific reason survives the
		// whole chain -- the agent's result, the envelope decoder's closed
		// reason set, the dispatcher, and the status mapping -- rather than
		// arriving as the generic failure.
		It("should report a file that does not exist as not found", func() {
			pair := newLinkPair()
			call := endpoint(pair, "dev-file")

			w := call("dev-file", "source=file&path="+url.QueryEscape(
				logs.PermittedFileRoot+"/flightctl-absent-fixture-fcc1f0c3.log"))

			Expect(w.Code).To(Equal(http.StatusNotFound))
			Expect(status(w.Body.String()).Reason).To(Equal(devicelogsservice.ReasonSourceNotFound))
			Expect(pair.journalctl.callCount()).To(BeZero(), "a file request must not reach journalctl")
		})

		It("should report the permitted root itself as not a regular file", func() {
			if _, err := os.Stat(logs.PermittedFileRoot); err != nil {
				Skip("the permitted root is not present here: " + err.Error())
			}
			pair := newLinkPair()
			call := endpoint(pair, "dev-file-dir")

			w := call("dev-file-dir", "source=file&path="+url.QueryEscape(logs.PermittedFileRoot))

			Expect(w.Code).To(Equal(http.StatusUnprocessableEntity))
			Expect(status(w.Body.String()).Reason).To(Equal(devicelogsservice.ReasonSourceNotRegularFile))
		})

		It("should refuse a journal filter written with an empty value", func() {
			pair := newLinkPair()
			call := endpoint(pair, "dev-file-params")

			// "?priority=" names the parameter as surely as a value would.
			// Reading it as absence would quietly serve a file request
			// carrying a journal filter.
			w := call("dev-file-params", "source=file&path=%2Fvar%2Flog%2Fmessages&priority=")

			Expect(w.Code).To(Equal(http.StatusBadRequest))
			s := status(w.Body.String())
			Expect(s.Reason).To(Equal(devicelogsservice.ReasonInvalidParameters))
			Expect(s.Message).To(ContainSubstring("priority"))
			Expect(pair.journalctl.callCount()).To(BeZero())
		})
	})

	Context("when a caller pages through a snapshot", func() {
		// Lines are individually identifiable so that a page which repeated,
		// skipped or reordered content could not pass by coincidence. The
		// three l03 lines stand for one entry that renders as several lines,
		// and the first page boundary falls between l03-a and l03-b, inside
		// it: the window is denominated in rendered lines, so a boundary
		// landing inside such an entry has to be honoured rather than rounded
		// out to the entry.
		const pageSize = 3
		baseline := "l01\nl02\nl03-a\nl03-b\nl03-c\nl04\nl05\nl06\nl07\n"
		const totalLines = 9

		It("should stitch consecutive pages back into the whole with no gap or overlap", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith(baseline, "", 0)
			call := endpoint(pair, "dev-stitch")

			// With tailLines the window is the tailLines lines ending at the
			// offset, measured from the end, so walking the offset down from
			// the far end visits the pages in source order.
			var stitched strings.Builder
			var pages []string
			for offset := totalLines - pageSize; offset >= 0; offset -= pageSize {
				w := call("dev-stitch", fmt.Sprintf("source=journal&tailLines=%d&lineOffset=%d", pageSize, offset))
				Expect(w.Code).To(Equal(http.StatusOK))

				var page strings.Builder
				for _, record := range records(w.Body.String()) {
					Expect(record.Status).To(BeNil())
					page.WriteString(*record.Content)
				}
				Expect(strings.Count(page.String(), "\n")).To(Equal(pageSize),
					"a full page should carry exactly the number of lines asked for")
				pages = append(pages, page.String())
				stitched.WriteString(page.String())
			}

			Expect(pages).To(HaveLen(totalLines / pageSize))
			// Equality is the whole property: a gap, an overlap, a reordering
			// or a duplicated line would each break it.
			Expect(stitched.String()).To(Equal(baseline))
		})

		It("should give an offset past the end an empty success rather than the last page again", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith(baseline, "", 0)
			call := endpoint(pair, "dev-stitch-end")

			w := call("dev-stitch-end", fmt.Sprintf("source=journal&lineOffset=%d", totalLines))

			Expect(w.Code).To(Equal(http.StatusOK))
			got := records(w.Body.String())
			Expect(got).To(HaveLen(1))
			Expect(*got[0].Content).To(BeEmpty())
		})
	})

	Context("when the caller leaves before the answer is complete", func() {
		// A caller walking away is ordinary: a client closes a followed
		// stream, or a browser tab goes away mid-snapshot. What has to follow
		// from it is that the work stops on the device rather than only in
		// the service, that nothing is invented for the caller who left, and
		// that the link is still there for the next request. Nothing waits on
		// a clock here: each step waits for a signal the previous one
		// produced.
		type inflight struct {
			recorder *streamRecorder
			finished chan struct{}
		}

		begin := func(ctx context.Context, serve func(context.Context, http.ResponseWriter, string, string), device, query string) *inflight {
			GinkgoHelper()
			req := &inflight{recorder: newStreamRecorder(), finished: make(chan struct{})}
			go func() {
				defer GinkgoRecover()
				defer close(req.finished)
				serve(ctx, req.recorder, device, query)
			}()
			return req
		}

		It("should abandon a quiet snapshot on the device and leave the link usable", func() {
			pair := newLinkPair()
			serve := serveUnder(pair, "dev-leave-quiet", nil, wire.DefaultMaxLines, nil)

			// The read parks inside the device, so the request is provably in
			// flight and has produced nothing.
			release := pair.journalctl.blockUntilReleased()
			DeferCleanup(release)

			ctx, cancel := context.WithCancel(context.Background())
			req := begin(ctx, serve, "dev-leave-quiet", "source=journal")
			Eventually(pair.journalctl.callCount, eventTimeout).Should(Equal(1),
				"the request must reach the device before the caller leaves")

			cancel()
			Eventually(req.finished, eventTimeout).Should(BeClosed(),
				"the handler must return once its caller is gone")

			// The departure stopped the work rather than only the waiting for
			// it: the parked invocation ended by cancellation.
			Eventually(pair.journalctl.abandoned.Load, eventTimeout).Should(BeNumerically("==", 1))
			// Nothing had been committed, so nothing is written -- not a body
			// and not a status, because there is no longer anyone to read one.
			Expect(req.recorder.written()).To(BeEmpty())

			// The link carried one request that ended badly; it must still
			// carry the next one.
			release()
			pair.journalctl.answerWith("after-the-departure\n", "", 0)

			reused := newStreamRecorder()
			serve(context.Background(), reused, "dev-leave-quiet", "source=journal")
			Expect(reused.status()).To(Equal(http.StatusOK))

			var text strings.Builder
			for _, r := range records(reused.written()) {
				Expect(r.Status).To(BeNil())
				text.WriteString(*r.Content)
			}
			Expect(text.String()).To(Equal("after-the-departure\n"))
		})

		It("should end a followed stream the caller left without inventing an outcome", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("backlog-1\n"+
				agentclient.JournalCursorPrefix+"s=abc;i=1\n", "", 0)
			// The live read is left unset, so it stays open until its context
			// ends, which is what a healthy follow on a quiet journal does.
			serve := serveUnder(pair, "dev-leave-live", nil, wire.DefaultMaxLines, nil)

			ctx, cancel := context.WithCancel(context.Background())
			req := begin(ctx, serve, "dev-leave-live", "source=journal&follow=true")

			// Waiting for the backlog to be written is what makes this a
			// departure from an open stream rather than from a request that
			// had not answered yet.
			pair.journalctl.awaitLive()
			Eventually(func() string { return req.recorder.written() }, eventTimeout).
				Should(ContainSubstring("backlog-1"))

			cancel()
			Eventually(req.finished, eventTimeout).Should(BeClosed())

			Expect(req.recorder.status()).To(Equal(http.StatusOK),
				"the header was committed before the caller left")
			got := records(req.recorder.written())
			Expect(got).ToNot(BeEmpty())
			for _, r := range got {
				Expect(r.Status).To(BeNil(),
					"a caller who leaves is not a failure of the stream, so no terminal record is written")
			}
			Expect(pair.journalctl.liveCallCount()).To(Equal(1),
				"the departure must not have been answered by opening another live read")
		})
	})

	Context("when the route is reached through the authorization middleware", func() {
		// endpointGuardedBy is the same fixture as every other spec here,
		// mounted behind the real authorization middleware. What it adds is
		// the composition: the route the server mounts, the resource that route
		// declares, the middleware's decision, and -- when that decision is
		// allow -- the real retrieval behind it. Tested apart, a middleware
		// proven against a stub handler and a route proven without a
		// middleware leave exactly this seam uncovered.
		endpointGuardedBy := func(pair *linkPair, device string, authZ auth.AuthZMiddleware) func(device, query string) *httptest.ResponseRecorder {
			GinkgoHelper()
			return endpointFor(pair, device, nil, wire.DefaultMaxLines, auth.CreateAuthZMiddleware(authZ, logger))
		}

		It("should serve a principal holding log access the content the device actually returned", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("authorized-line\n", "", 0)
			call := endpointGuardedBy(pair, "dev-authz-allow", grantOnly{resource: "devices/logs", op: "get"})

			w := call("dev-authz-allow", "source=journal")

			Expect(w.Code).To(Equal(http.StatusOK))
			got := records(w.Body.String())
			Expect(got).ToNot(BeEmpty())
			var content strings.Builder
			for _, record := range got {
				Expect(record.Status).To(BeNil())
				content.WriteString(*record.Content)
			}
			Expect(content.String()).To(Equal("authorized-line\n"))
			// An allow that never reached the device would be a stub, not a
			// retrieval.
			Expect(pair.journalctl.callCount()).To(Equal(1))
		})

		It("should refuse a principal holding console access instead, and do no work on the device", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("never-read\n", "", 0)
			call := endpointGuardedBy(pair, "dev-authz-refuse", grantOnly{resource: "devices/console", op: "get"})

			w := call("dev-authz-refuse", "source=journal")

			Expect(w.Code).To(Equal(http.StatusForbidden))
			Expect(w.Body.String()).ToNot(ContainSubstring("never-read"))
			// The refusal has to happen ahead of the device, not after it.
			Expect(pair.journalctl.callCount()).To(BeZero())
		})
	})
})
