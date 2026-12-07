package device_logs_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/e2e/infra"
	"github.com/flightctl/flightctl/test/e2e/infra/setup"
	"github.com/flightctl/flightctl/test/harness/e2e"
	"github.com/flightctl/flightctl/test/login"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// nonAdminUser is the unprivileged account the shipped test environments
	// provision. Both role specs bind to it, which is why they are Serial:
	// run concurrently they would union each other's grants on one principal.
	nonAdminUser = "demouser1"

	// reasonDeviceUnreachable is the reason the API returns for a device that
	// is known but holds no link. It is asserted as a wire value because that
	// is what a client branches on.
	reasonDeviceUnreachable = "DeviceUnreachable"

	consoleMarker      = "device-logs-console-ok"
	forbiddenSubstring = "Forbidden"
	http403Substring   = "403"
	logRoot            = "/var/log"

	// serviceAccountSubjectKind is the subject kind the RBAC provider uses to
	// bind a service account rather than a user.
	serviceAccountSubjectKind = "ServiceAccount"
	// serviceAccountTokenTTL keeps a minted token short-lived; it only has to
	// outlast the spec that mints it.
	serviceAccountTokenTTL = 30 * time.Minute

	streamBound         = 2 * time.Minute
	requestBound        = time.Minute
	sshBound            = 2 * time.Minute
	journalIngestBound  = 2 * time.Minute
	journalIngestPoll   = 2 * time.Second
	authPropagateBound  = time.Minute
	authPropagatePoll   = 2 * time.Second
	linkTeardownBound   = 3 * time.Minute
	linkTeardownPolling = 5 * time.Second
	streamSettleBound   = 10 * time.Second
	streamPoll          = time.Second
)

var _ = Describe("Device logs", Label("device-logs", "sanity", "agent", "client"), func() {
	var (
		harness  *e2e.Harness
		deviceID string
		testID   string
	)

	BeforeEach(func() {
		harness = e2e.GetWorkerHarness()
		Expect(harness).ToNot(BeNil(), "worker harness is required")
		testID = harness.GetTestIDFromContext()
		Expect(testID).ToNot(BeEmpty(), "a test ID is required to isolate fixtures")
		deviceID, _ = harness.EnrollAndWaitForOnlineStatus()
		Expect(deviceID).ToNot(BeEmpty(), "device should enrol and come online")
	})

	Context("when a caller reads a snapshot from a connected device", func() {
		It("should return only the journal of the unit it was asked for", Label("device-logs-journal"), func() {
			// A transient unit gives the journal a field the API actually
			// filters on. A syslog tag would not: the units parameter selects
			// on the systemd unit, so a tag would match nothing and the empty
			// success would read as a pass.
			wanted := uniqueUnitName("wanted", testID)
			unwanted := uniqueUnitName("unwanted", testID)
			wantedLines := []string{"alpha-" + testID, "beta-" + testID}
			unwantedLine := "gamma-" + testID

			By("emitting a known baseline from two separately named transient units")
			Expect(runTransientUnit(harness, wanted, wantedLines)).To(Succeed())
			Expect(runTransientUnit(harness, unwanted, []string{unwantedLine})).To(Succeed())

			By("waiting for both baselines to be ingested")
			// The exclusion below is only meaningful once the unwanted unit's
			// entry is demonstrably in the journal. Awaiting it separately
			// removes the race where it is simply absent for both queries.
			awaitJournalContent(harness, deviceID, wanted, wantedLines[len(wantedLines)-1])
			awaitJournalContent(harness, deviceID, unwanted, unwantedLine)

			By("reading back the journal of one unit")
			res, err := getDeviceLogs(harness, deviceID, journalParams(wanted))
			Expect(err).ToNot(HaveOccurred())
			Expect(res.code).To(Equal(http.StatusOK))
			Expect(res.status).To(BeNil(), "a successful snapshot should carry no in-band failure")

			By("checking the output is that unit's lines, in order, and nothing else")
			for _, line := range wantedLines {
				Expect(res.content).To(ContainSubstring(line))
			}
			Expect(strings.Index(res.content, wantedLines[0])).
				To(BeNumerically("<", strings.Index(res.content, wantedLines[1])),
					"entries should keep their emission order")
			Expect(res.content).ToNot(ContainSubstring(unwantedLine),
				"a unit the caller did not ask for should not appear, and it is in the journal")
		})

		It("should return a file snapshot exactly as written and window it from the end", Label("device-logs-file"), func() {
			path := uniqueLogPath(testID, "snapshot")
			lines := []string{"one-" + testID, "two-" + testID, "three-" + testID}
			baseline := joinLines(lines)

			By("planting a file under the permitted log root")
			Expect(harness.WriteAgentFile(path, baseline)).To(Succeed())

			By("reading the whole file back")
			res, err := getDeviceLogs(harness, deviceID, fileParams(path))
			Expect(err).ToNot(HaveOccurred())
			Expect(res.code).To(Equal(http.StatusOK))
			Expect(res.status).To(BeNil())
			Expect(res.content).To(Equal(baseline), "a file snapshot should be returned byte for byte")

			By("reading only the last line")
			params := fileParams(path)
			params.TailLines = ptrTo(int64(1))
			res, err = getDeviceLogs(harness, deviceID, params)
			Expect(err).ToNot(HaveOccurred())
			Expect(res.code).To(Equal(http.StatusOK))
			Expect(res.status).To(BeNil())
			Expect(res.content).To(Equal(joinLines(lines[2:])), "tailLines should count from the end of the file")
		})

		It("should follow a file, mark the backlog boundary once, and stay open for content appended after it", Label("device-logs-follow"), func() {
			path := uniqueLogPath(testID, "follow")
			backlogLine := "backlog-" + testID
			liveLine := "live-" + testID

			By("planting a file that already has content")
			Expect(harness.WriteAgentFile(path, joinLines([]string{backlogLine}))).To(Succeed())

			By("opening a followed stream")
			// A followed stream has no end of its own, so the request carries
			// its own deadline and the body is closed on the way out.
			ctx, cancel := context.WithTimeout(harness.Context, streamBound)
			defer cancel()

			params := fileParams(path)
			params.Follow = ptrTo(true)

			resp, err := harness.Client.GetDeviceLogs(ctx, deviceID, params)
			Expect(err).ToNot(HaveOccurred())
			defer resp.Body.Close() //nolint:errcheck // teardown of a stream the spec cancels
			Expect(resp.StatusCode).To(Equal(http.StatusOK))

			collector := collectRecords(resp.Body)

			By("waiting for the backlog and its transition marker")
			Eventually(collector.sawBacklogComplete, requestBound, streamPoll).Should(BeTrue(),
				"a followed stream should announce the end of the backlog")
			Expect(collector.content()).To(ContainSubstring(backlogLine),
				"the backlog should carry the content the file already had")

			By("appending to the file while the stream is open")
			Expect(appendToAgentFile(harness, path, liveLine)).To(Succeed())

			By("waiting for the appended line to arrive on the open stream")
			Eventually(collector.content, requestBound, streamPoll).Should(ContainSubstring(liveLine),
				"content produced after the backlog should reach an open follower")

			By("checking the stream is still open and sound after delivering live content")
			// The stream must not have ended on its own: a follower that
			// closed after one live write would still have passed the check
			// above.
			Consistently(collector.ended, streamSettleBound, streamPoll).Should(BeFalse(),
				"a followed stream should stay open until the caller ends it")
			Expect(collector.err()).ToNot(HaveOccurred(), "the stream should not fail while following")
			Expect(collector.terminalStatus()).To(BeNil(), "the stream should carry no in-band failure")
			Expect(collector.backlogCompleteCount()).To(Equal(1),
				"the transition from backlog to live output should be marked once")

			By("cancelling the stream and letting the reader drain")
			cancel()
			Eventually(collector.done, requestBound, streamPoll).Should(BeClosed(),
				"cancelling the request should end the stream")
		})
	})

	Context("when the request cannot be served", func() {
		It("should separate a known device with no active link from a device that does not exist", Label("device-logs-unavailable"), func() {
			unknown := fmt.Sprintf("device-logs-absent-%s", testID)

			By("asking for a device that was never enrolled")
			res, err := getDeviceLogs(harness, unknown, journalParams(uniqueUnitName("any", testID)))
			Expect(err).ToNot(HaveOccurred())
			Expect(res.code).To(Equal(http.StatusNotFound),
				"a device the service does not know should be reported as not found")
			Expect(res.status).ToNot(BeNil(), "a refusal should carry a Status body")
			Expect(res.status.Message).To(ContainSubstring(unknown),
				"the refusal should name the device that was not found")

			By("stopping the agent so the enrolled device keeps no link")
			Expect(stopAgent(harness)).To(Succeed())

			By("asking the enrolled device for logs once its link is gone")
			var unreachable logsResponse
			Eventually(func() (int, error) {
				got, err := getDeviceLogs(harness, deviceID, journalParams(uniqueUnitName("any", testID)))
				unreachable = got
				return got.code, err
			}, linkTeardownBound, linkTeardownPolling).Should(Equal(http.StatusServiceUnavailable),
				"a known device with no link should be reported as unreachable, not as missing")

			// The two cases are only usefully distinct if they carry different
			// reasons, which is what a client branches on.
			Expect(unreachable.status).ToNot(BeNil())
			Expect(unreachable.status.Reason).To(Equal(reasonDeviceUnreachable))
			Expect(unreachable.status.Reason).ToNot(Equal(res.status.Reason),
				"an unreachable device and an unknown device should not share a reason")
		})
	})

	// RBAC is the one capability these specs need that not every deployment
	// provides, so it is the only Context that can skip. Keeping it separate
	// means an environment without RBAC still runs the retrieval coverage
	// above instead of skipping the whole suite.
	//
	// Serial because both specs bind a cluster role to the same shared
	// principal: run concurrently, one spec's grant would satisfy the other's
	// negative assertion.
	Context("when roles separate log access from console access", Serial, Label("device-logs-rbac", "rbac"), func() {
		var (
			rbac infra.RBACProvider
			// accounts is set only where the restricted principal has to be
			// a service account; namespace goes with it.
			accounts  infra.ServiceAccountProvider
			namespace string
		)

		BeforeEach(func() {
			providers := setup.GetDefaultProviders()
			Expect(providers).ToNot(BeNil(), "infra providers are required for RBAC specs")
			infra.SkipIfRBACNotSupported(providers.RBAC)
			rbac = providers.RBAC
			Expect(rbac).ToNot(BeNil())
			Expect(providers.Infra).ToNot(BeNil(), "an infra provider is required")

			accounts, namespace = nil, ""
			// Only a Kind deployment has no one to log in as. OpenShift and
			// Quadlet both authenticate a real user with a password, and the
			// Kubernetes provider serves OpenShift as well as Kind, so it is
			// the environment and not the provider type that decides.
			if providers.Infra.GetEnvironmentType() == infra.EnvironmentKind {
				var ok bool
				accounts, ok = rbac.(infra.ServiceAccountProvider)
				Expect(ok).To(BeTrue(),
					"a Kubernetes deployment must be able to provision a service account to act as a restricted principal")
				namespace = providers.Infra.GetExternalNamespace()
				Expect(namespace).ToNot(BeEmpty(),
					"the namespace the service reads role bindings from must be known")
			}
		})

		It("should let a logs-only role read a journal payload while refusing it a console", Label("device-logs-rbac-logs-only"), func() {
			unit := uniqueUnitName("rbac-logs", testID)
			line := "logsonly-" + testID

			By("emitting a journal baseline the authorized read will return")
			Expect(runTransientUnit(harness, unit, []string{line})).To(Succeed())
			awaitJournalContent(harness, deviceID, unit, line)

			By("signing in as a principal granted only log access")
			signInAsRestrictedPrincipal(harness, rbac, accounts, namespace, testID, "logs", []infra.Permission{
				{Resources: []string{"devices"}, Verbs: []string{"get", "list"}},
				{Resources: []string{"devices/logs"}, Verbs: []string{"get"}},
			})

			By("reading the journal as the logs-only principal")
			res := awaitAuthorized(func() (logsResponse, error) {
				return getDeviceLogs(harness, deviceID, journalParams(unit))
			})
			Expect(res.status).To(BeNil())
			Expect(res.content).To(ContainSubstring(line), "an authorized caller should get the payload")

			By("checking the same principal cannot open a console")
			out, err := harness.RunConsoleCommand(deviceID, []string{"--notty"}, "echo", consoleMarker)
			Expect(err).To(HaveOccurred(), "console access should be refused to a logs-only principal")
			Expect(out).To(Or(ContainSubstring(http403Substring), ContainSubstring(forbiddenSubstring)))
			Expect(out).ToNot(ContainSubstring(consoleMarker))
		})

		It("should let a console-only role open a console while refusing it logs", Label("device-logs-rbac-console-only"), func() {
			path := uniqueLogPath(testID, "rbac-console")
			Expect(harness.WriteAgentFile(path, joinLines([]string{"consoleonly-" + testID}))).To(Succeed())

			By("signing in as a principal granted only console access")
			signInAsRestrictedPrincipal(harness, rbac, accounts, namespace, testID, "console", []infra.Permission{
				{Resources: []string{"devices"}, Verbs: []string{"get", "list"}},
				{Resources: []string{"devices/console"}, Verbs: []string{"get"}},
			})

			By("checking the legitimate console still works")
			var out string
			Eventually(func() error {
				var err error
				out, err = harness.RunConsoleCommand(deviceID, []string{"--notty"}, "echo", consoleMarker)
				return err
			}, authPropagateBound, authPropagatePoll).Should(Succeed(),
				"console access should be allowed to a console-only principal")
			Expect(out).To(ContainSubstring(consoleMarker))

			By("checking the same principal cannot read logs")
			res, err := getDeviceLogs(harness, deviceID, fileParams(path))
			Expect(err).ToNot(HaveOccurred())
			Expect(res.code).To(Equal(http.StatusForbidden),
				"log access should be refused to a console-only principal")
			Expect(res.content).ToNot(ContainSubstring(testID),
				"a refused read should return no log payload")
		})
	})
})

// principalNames is the per-spec set of objects one grant creates, so that
// two specs never create, or delete, each other's.
type principalNames struct {
	account string
	role    string
	binding string
}

// principalFor builds the per-spec object names for one grant.
//
// Each is a DNS-1123 subdomain: lowercase, and short enough that the longest
// of them stays well inside the 253-character bound even if the test ID grows.
func principalFor(testID, kind string) principalNames {
	id := strings.ToLower(testID)
	if len(id) > 40 {
		id = id[:40]
	}
	return principalNames{
		account: fmt.Sprintf("dl-%s-sa-%s", kind, id),
		role:    fmt.Sprintf("dl-%s-role-%s", kind, id),
		binding: fmt.Sprintf("dl-%s-binding-%s", kind, id),
	}
}

// uniqueUnitName builds a transient systemd unit name that no other spec or
// parallel worker shares.
func uniqueUnitName(role, testID string) string {
	return fmt.Sprintf("device-logs-%s-%s", role, testID)
}

// uniqueLogPath builds a path inside the permitted log root that no other spec
// or parallel worker shares.
func uniqueLogPath(testID, kind string) string {
	return fmt.Sprintf("%s/device-logs-%s-%s.log", logRoot, kind, testID)
}

// joinLines renders lines as newline-terminated log content.
func joinLines(lines []string) string {
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

// ptrTo returns a pointer to v, for the optional query parameters.
func ptrTo[T any](v T) *T {
	return &v
}

// journalParams asks for the journal of one systemd unit.
func journalParams(unit string) *v1beta1.GetDeviceLogsParams {
	units := []string{unit + ".service"}
	return &v1beta1.GetDeviceLogsParams{
		Source: v1beta1.DeviceLogSourceJournal,
		Units:  &units,
	}
}

// fileParams asks for one file under the permitted log root.
func fileParams(path string) *v1beta1.GetDeviceLogsParams {
	return &v1beta1.GetDeviceLogsParams{
		Source: v1beta1.DeviceLogSourceFile,
		Path:   &path,
	}
}

// logsResponse is one complete answer from the log endpoint.
type logsResponse struct {
	code    int
	content string
	// status is the Status the answer carried: the body of a refusal, or the
	// terminal record of a stream that failed after its header was committed.
	status *v1beta1.Status
}

// getDeviceLogs issues one bounded log request and reconstitutes the answer.
//
// The generated typed helper is deliberately not used for the success path: a
// success is newline-delimited records that have to be read as a stream, and
// the typed helper decodes a body into a typed field only for the error
// statuses. A malformed record or a truncated body is returned as an error
// rather than being folded into the content.
func getDeviceLogs(harness *e2e.Harness, device string, params *v1beta1.GetDeviceLogsParams) (logsResponse, error) {
	ctx, cancel := context.WithTimeout(harness.Context, requestBound)
	defer cancel()

	resp, err := harness.Client.GetDeviceLogs(ctx, device, params)
	if err != nil {
		return logsResponse{}, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-only body on a finished request

	if resp.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(resp.Body)
		if readErr != nil {
			return logsResponse{code: resp.StatusCode}, readErr
		}
		var status v1beta1.Status
		if err := json.Unmarshal(body, &status); err != nil {
			return logsResponse{code: resp.StatusCode, content: string(body)},
				fmt.Errorf("refusal body is not a Status: %w", err)
		}
		return logsResponse{code: resp.StatusCode, content: string(body), status: &status}, nil
	}

	out := logsResponse{code: resp.StatusCode}
	var content strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		record, err := decodeRecord(scanner.Bytes())
		if err != nil {
			return out, err
		}
		if record.Content != nil {
			content.WriteString(*record.Content)
		}
		if record.Status != nil {
			out.status = record.Status
		}
	}
	out.content = content.String()
	if err := scanner.Err(); err != nil {
		return out, fmt.Errorf("reading the log stream: %w", err)
	}
	return out, nil
}

// awaitJournalContent waits until the journal of one unit carries a substring,
// so a later assertion about what that journal does or does not hold is not
// racing journald's ingestion.
func awaitJournalContent(harness *e2e.Harness, device, unit, want string) {
	GinkgoHelper()
	Eventually(func() (string, error) {
		res, err := getDeviceLogs(harness, device, journalParams(unit))
		return res.content, err
	}, journalIngestBound, journalIngestPoll).Should(ContainSubstring(want),
		"the journal of %s should carry its baseline", unit)
}

// decodeRecord reads one newline-delimited log record.
func decodeRecord(line []byte) (v1beta1.DeviceLogRecord, error) {
	var record v1beta1.DeviceLogRecord
	if err := json.Unmarshal(line, &record); err != nil {
		return record, fmt.Errorf("log record is not one JSON object: %w", err)
	}
	return record, nil
}

// runTransientUnit emits the given lines from a transient systemd unit of the
// given name and waits for that unit to finish, so the journal has settled
// content to filter on.
func runTransientUnit(harness *e2e.Harness, unit string, lines []string) error {
	var script strings.Builder
	for _, line := range lines {
		script.WriteString("echo " + shellQuote(line) + "; ")
	}
	command := fmt.Sprintf("sudo systemd-run --unit=%s --wait --collect /bin/sh -c %s",
		shellQuote(unit), shellQuote(script.String()))
	if _, err := runOnVM(harness, command); err != nil {
		return fmt.Errorf("running transient unit %s: %w", unit, err)
	}
	return nil
}

// appendToAgentFile adds one line to a file on the device without rewriting
// what is already there, so a follower sees an append rather than a rotation.
func appendToAgentFile(harness *e2e.Harness, path, line string) error {
	command := fmt.Sprintf("echo %s | sudo tee -a %s >/dev/null", shellQuote(line), shellQuote(path))
	if _, err := runOnVM(harness, command); err != nil {
		return fmt.Errorf("appending to %s: %w", path, err)
	}
	return nil
}

// stopAgent stops the agent so the device keeps no link to the service.
func stopAgent(harness *e2e.Harness) error {
	if _, err := runOnVM(harness, "sudo systemctl stop flightctl-agent"); err != nil {
		return fmt.Errorf("stopping the agent: %w", err)
	}
	return nil
}

// runOnVM runs one shell command on the device under a deadline. The harness's
// unbounded RunSSH is avoided so a wedged device fails the spec rather than
// hanging it.
func runOnVM(harness *e2e.Harness, command string) (string, error) {
	if harness == nil || harness.VM == nil {
		return "", errors.New("a device VM is required")
	}
	ctx, cancel := context.WithTimeout(harness.Context, sshBound)
	defer cancel()

	out, err := harness.VM.RunSSHContext(ctx, []string{"bash -lc " + shellQuote(command)}, nil)
	if err != nil {
		return "", err
	}
	if out == nil {
		return "", nil
	}
	return out.String(), nil
}

// signInAsRestrictedPrincipal provisions a principal holding exactly the
// given permissions and moves the session, and both clients it drives, to it.
//
// Where a real user can log in, that user is granted a cluster role exactly
// as the other RBAC suites grant one. Where the deployment authenticates
// against Kubernetes with no user to log in as, accounts is set and the
// principal is a per-spec service account instead: the role is namespaced and
// lives in the namespace the service reads role bindings from, which is also
// the namespace it asks about when it checks access, so one Role and one
// RoleBinding make the account both known to the service and permitted, and
// nothing cluster-wide is created.
//
// Cleanup for each object is registered the moment that object exists, so a
// failure part-way through still removes what was made. Administrator rights
// are restored last to register and therefore first to run, because every
// deletion above needs them.
func signInAsRestrictedPrincipal(harness *e2e.Harness, rbac infra.RBACProvider, accounts infra.ServiceAccountProvider, namespace, testID, kind string, permissions []infra.Permission) {
	GinkgoHelper()
	names := principalFor(testID, kind)
	cleanupCtx := e2e.GetWorkerContext()

	// The role is named for the spec, so it is never the administrator role
	// the service treats as unrestricted.
	Expect(names.role).ToNot(Equal(v1beta1.ExternalRoleAdmin),
		"a restricted principal must not hold the administrator role")

	if accounts == nil {
		Expect(rbac.CreateClusterRole(cleanupCtx, &infra.RoleSpec{
			Name:        names.role,
			Permissions: permissions,
		})).To(Succeed(), "creating cluster role %s", names.role)
		DeferCleanup(func() {
			Expect(rbac.DeleteClusterRole(cleanupCtx, names.role)).
				To(Succeed(), "deleting cluster role %s", names.role)
		})

		Expect(rbac.CreateClusterRoleBinding(cleanupCtx, &infra.RoleBindingSpec{
			Name:     names.binding,
			RoleName: names.role,
			Subject:  nonAdminUser,
		})).To(Succeed(), "creating cluster role binding %s", names.binding)
		DeferCleanup(func() {
			Expect(rbac.DeleteClusterRoleBinding(cleanupCtx, names.binding)).
				To(Succeed(), "deleting cluster role binding %s", names.binding)
		})

		DeferCleanup(restoreAdministrator, harness)
		Expect(login.Login(harness, nonAdminUser, nonAdminUser)).To(Succeed())
		Expect(harness.RefreshClient()).To(Succeed())
		return
	}

	Expect(accounts.CreateServiceAccount(cleanupCtx, namespace, names.account)).
		To(Succeed(), "creating service account %s", names.account)
	DeferCleanup(func() {
		Expect(accounts.DeleteServiceAccount(cleanupCtx, namespace, names.account)).
			To(Succeed(), "deleting service account %s", names.account)
	})

	Expect(rbac.CreateRole(cleanupCtx, &infra.RoleSpec{
		Name:        names.role,
		Namespace:   namespace,
		Permissions: permissions,
	})).To(Succeed(), "creating role %s", names.role)
	DeferCleanup(func() {
		Expect(rbac.DeleteRole(cleanupCtx, namespace, names.role)).
			To(Succeed(), "deleting role %s", names.role)
	})

	Expect(rbac.CreateRoleBinding(cleanupCtx, &infra.RoleBindingSpec{
		Name:             names.binding,
		Namespace:        namespace,
		RoleName:         names.role,
		Subject:          names.account,
		SubjectKind:      serviceAccountSubjectKind,
		SubjectNamespace: namespace,
	})).To(Succeed(), "creating role binding %s", names.binding)
	DeferCleanup(func() {
		Expect(rbac.DeleteRoleBinding(cleanupCtx, namespace, names.binding)).
			To(Succeed(), "deleting role binding %s", names.binding)
	})

	DeferCleanup(restoreAdministrator, harness)

	// The token is a credential. It goes straight to the login helper and is
	// never logged, matched on, or named in a failure message.
	token, err := accounts.CreateServiceAccountToken(cleanupCtx, namespace, names.account, serviceAccountTokenTTL)
	Expect(err).ToNot(HaveOccurred(), "minting a token for service account %s", names.account)
	Expect(token).ToNot(BeEmpty(), "service account %s yielded no token", names.account)
	// LoginToFlightctl writes the CLI config and refreshes the generated
	// client, so the console command and the API client act as one principal.
	Expect(login.LoginToFlightctl(harness, token)).To(Succeed(),
		"signing in as service account %s", names.account)
}

// restoreAdministrator puts the session, and the clients it drives, back to
// the administrator so that the cleanups registered before it can run.
func restoreAdministrator(harness *e2e.Harness) {
	_, err := login.LoginToAPIWithToken(harness)
	Expect(err).ToNot(HaveOccurred(), "restoring administrator rights")
	Expect(harness.RefreshClient()).To(Succeed())
}

// awaitAuthorized issues a request that should be allowed, tolerating only
// the refusal a freshly created binding produces before the service has
// observed it. Any other answer is returned at once rather than retried, so a
// permanent refusal fails the spec immediately instead of at the bound.
func awaitAuthorized(call func() (logsResponse, error)) logsResponse {
	GinkgoHelper()
	var res logsResponse
	Eventually(func() (int, error) {
		got, err := call()
		if err != nil {
			return 0, StopTrying("log request failed").Wrap(err)
		}
		res = got
		if got.code == http.StatusForbidden {
			// The binding exists but the service has not picked it up yet.
			return got.code, nil
		}
		if got.code != http.StatusOK {
			reason := ""
			if got.status != nil {
				reason = got.status.Reason
			}
			return got.code, StopTrying(fmt.Sprintf(
				"log request answered %d (%s), which no delay will change", got.code, reason))
		}
		return got.code, nil
	}, authPropagateBound, authPropagatePoll).Should(Equal(http.StatusOK),
		"an authorized principal should be allowed to read logs")
	return res
}

// shellQuote renders s as a single-quoted shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// recordCollector reads log records off an open stream in the background so a
// spec can act on the device while the stream stays open.
type recordCollector struct {
	mu       sync.Mutex
	buf      strings.Builder
	backlogs int
	terminal *v1beta1.Status
	failure  error
	finished chan struct{}
}

// collectRecords starts reading records from body until the stream ends.
func collectRecords(body io.Reader) *recordCollector {
	c := &recordCollector{finished: make(chan struct{})}
	go func() {
		defer close(c.finished)
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
		for scanner.Scan() {
			record, err := decodeRecord(scanner.Bytes())
			if err != nil {
				c.record(nil, err)
				return
			}
			c.record(&record, nil)
		}
		// A stream the caller cancelled reports that cancellation; it is the
		// spec's own doing and not a fault of the stream.
		if err := scanner.Err(); err != nil && !errors.Is(err, context.Canceled) {
			c.record(nil, fmt.Errorf("reading the followed stream: %w", err))
		}
	}()
	return c
}

// record folds one decoded record, or one read failure, into the collector.
func (c *recordCollector) record(rec *v1beta1.DeviceLogRecord, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		if c.failure == nil {
			c.failure = err
		}
		return
	}
	if rec.Content != nil {
		c.buf.WriteString(*rec.Content)
	}
	if rec.BacklogComplete != nil && *rec.BacklogComplete {
		c.backlogs++
	}
	if rec.Status != nil {
		c.terminal = rec.Status
	}
}

// content returns everything the stream has carried so far.
func (c *recordCollector) content() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// backlogCompleteCount returns how many backlog transition markers arrived.
func (c *recordCollector) backlogCompleteCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.backlogs
}

// sawBacklogComplete reports whether the backlog boundary has been announced.
func (c *recordCollector) sawBacklogComplete() bool {
	return c.backlogCompleteCount() > 0
}

// terminalStatus returns the in-band failure the stream reported, if any.
func (c *recordCollector) terminalStatus() *v1beta1.Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.terminal
}

// err returns the first read or decode failure the stream produced.
func (c *recordCollector) err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failure
}

// ended reports whether the stream has closed.
func (c *recordCollector) ended() bool {
	select {
	case <-c.finished:
		return true
	default:
		return false
	}
}

// done is closed once the stream has ended.
func (c *recordCollector) done() chan struct{} {
	return c.finished
}
