package agentlink_test

import (
	"fmt"
	"strings"
	"time"

	agentclient "github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/device/logs"
	"github.com/flightctl/flightctl/internal/agentlink/devicelogs"
	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Device log retrieval over the agent link", func() {
	Context("when the service asks a connected agent for a journal snapshot", func() {
		It("should return the rendered lines and reach the device with the requested filters", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("Nov 17 09:14:02 dev-01 agent[912]: syncing spec v42\n"+
				"Nov 17 09:14:03 dev-01 agent[912]: spec v42 applied\n", "", 0)

			since := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
			result := pair.request("req-filters", &devicelogs.Params{
				Source: devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{
					Units:     []string{"flightctl-agent.service", "crio.*"},
					Priority:  "warning",
					Boot:      "current",
					SinceTime: &since,
				},
			})

			Expect(result.result.GetCode()).To(Equal(protocol.CodeOK))
			Expect(result.content()).To(Equal(
				"Nov 17 09:14:02 dev-01 agent[912]: syncing spec v42\n" +
					"Nov 17 09:14:03 dev-01 agent[912]: spec v42 applied\n"))

			// The filters are data in an argv array, never a shell string, and
			// the priority travels as its syslog number rather than by name.
			args := pair.journalctl.argsOf(0)
			Expect(args).To(ContainElements("-u", "flightctl-agent.service"))
			Expect(args).To(ContainElements("-u", "crio.*"))
			Expect(args).To(ContainElements("-p", "4"))
			Expect(args).To(ContainElements("-b", "0"))
			Expect(args).To(ContainElement("--since"))
			Expect(args).To(ContainElement("2026-11-17 09:00:00.000000 UTC"))
			Expect(args).To(ContainElement("--quiet"))
		})

		It("should page the result in rendered lines rather than journal entries", func() {
			pair := newLinkPair()
			// One entry rendering to three lines, which is why a journalctl
			// entry budget cannot implement the window on its own.
			pair.journalctl.answerWith("a-1\nb-1\nb-2\nb-3\nc-1\n", "", 0)

			tail := func(tailLines int64, offset *int64) outcome {
				return pair.request(fmt.Sprintf("req-page-%d-%v", tailLines, offset), &devicelogs.Params{
					Source:     devicelogs.SourceJournal,
					Journal:    &devicelogs.JournalParams{},
					TailLines:  tailLines,
					LineOffset: offset,
				})
			}

			two := int64(2)
			Expect(tail(2, nil).content()).To(Equal("b-3\nc-1\n"))
			Expect(tail(2, &two).content()).To(Equal("b-1\nb-2\n"))

			head := pair.request("req-head", &devicelogs.Params{
				Source:     devicelogs.SourceJournal,
				Journal:    &devicelogs.JournalParams{},
				LineOffset: &two,
			})
			Expect(head.result.GetCode()).To(Equal(protocol.CodeOK))
			Expect(head.content()).To(Equal("b-2\nb-3\nc-1\n"))
		})

		It("should split a large snapshot across messages without changing its content", func() {
			pair := newLinkPair()

			var source strings.Builder
			for i := 0; i < 6000; i++ {
				fmt.Fprintf(&source, "%06d %s\n", i, strings.Repeat("y", 80))
			}
			pair.journalctl.answerWith(source.String(), "", 0)

			result := pair.request("req-large", journalParams())

			Expect(result.result.GetCode()).To(Equal(protocol.CodeOK))
			Expect(len(result.payloads)).To(BeNumerically(">", 1),
				"a snapshot this size must cross the agent's chunk bound")
			Expect(result.content()).To(Equal(source.String()))
		})

		It("should answer an empty selection with a success carrying no data message", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("", "", 0)

			result := pair.request("req-empty", journalParams())

			Expect(result.result.GetCode()).To(Equal(protocol.CodeOK))
			Expect(result.payloads).To(BeEmpty())
		})
	})

	Context("when the retrieval cannot succeed", func() {
		It("should report an absent boot distinctly from a device fault", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("", "Failed to look up boot -1: No such boot ID in journal", 1)

			result := pair.request("req-boot", &devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{Boot: "previous"},
			})

			Expect(result.result.GetCode()).To(Equal(protocol.CodeBootUnavailable))
			Expect(result.payloads).To(BeEmpty())
		})

		It("should report the agent's own scan budget as a device timeout and send no partial page", func() {
			pair := newLinkPair(logs.WithScanBudget(100 * time.Millisecond))
			release := pair.journalctl.blockUntilReleased()
			DeferCleanup(release)

			result := pair.request("req-budget", journalParams())

			Expect(result.result.GetCode()).To(Equal(protocol.CodeDeviceTimeout))
			Expect(result.payloads).To(BeEmpty(),
				"a budget reached before the page was assembled fails loudly rather than returning what it had")
		})

		It("should fail a request whose parameters it will not act on, leaving the link usable", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("never-read\n", "", 0)

			// '[' and ']' are outside the accepted unit charset, so a
			// character-class pattern is refused rather than passed through to
			// match literally and silently return nothing.
			bad := pair.request("req-bad-unit", &devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{Units: []string{"crio[0-9].service"}},
			})
			Expect(bad.result.GetCode()).To(Equal(protocol.CodeRetrievalFailed))
			Expect(bad.result.GetMessage()).To(ContainSubstring("unsupported character"))
			Expect(bad.payloads).To(BeEmpty())
			Expect(pair.journalctl.argsOf(0)).To(BeNil(), "a refused request must start no source work")

			// The refusal was request-scoped: the link carries on.
			good := pair.request("req-after-bad", journalParams())
			Expect(good.result.GetCode()).To(Equal(protocol.CodeOK))
			Expect(good.content()).To(Equal("never-read\n"))
		})

		It("should follow the journal from the cursor the backlog reported", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("backlog-1\nbacklog-2\n"+
				agentclient.JournalCursorPrefix+"s=abc;i=2\n", "", 0)
			pair.journalctl.followReturns("live-1\nlive-2\n")

			follow := pair.request("req-follow", &devicelogs.Params{
				Source:   devicelogs.SourceJournal,
				Journal:  &devicelogs.JournalParams{},
				Follow:   true,
				MaxLines: 3,
			})

			// Reaching the line cap is how a follow ends successfully, which
			// is what lets this spec assert a whole session without depending
			// on wall-clock timing.
			Expect(follow.result.GetCode()).To(Equal(protocol.CodeOK))
			Expect(follow.content()).To(Equal("backlog-1\nbacklog-2\nlive-1\n"))
			Expect(follow.content()).ToNot(ContainSubstring(agentclient.JournalCursorPrefix))

			// Exactly one empty record marks the transition, and it carries
			// no content of its own.
			var markers int
			for _, p := range follow.payloads {
				if p.BacklogComplete {
					markers++
					Expect(p.Content).To(BeEmpty())
				}
			}
			Expect(markers).To(Equal(1))
			Expect(follow.payloads[len(follow.payloads)-1].Truncated).To(BeTrue())

			// The live read resumes after the entry the backlog ended at. It
			// carries no lower time bound, which journalctl refuses alongside
			// a cursor.
			live := strings.Join(pair.journalctl.liveArgsOf(0), " ")
			Expect(live).To(ContainSubstring("--after-cursor=s=abc;i=2"))
			Expect(live).To(ContainSubstring("-f"))
			Expect(live).ToNot(ContainSubstring("--since"))
		})

		It("should fail a follow whose backlog reported no cursor to resume after", func() {
			pair := newLinkPair()
			// Entries with no cursor behind them: no position to resume from
			// at all, which is the one case the agent can observe and refuse.
			pair.journalctl.answerWith("backlog-1\n", "", 0)

			follow := pair.request("req-no-cursor", &devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{},
				Follow:  true,
			})

			Expect(follow.result.GetCode()).To(Equal(protocol.CodeRetrievalFailed))
			Expect(follow.result.GetMessage()).To(ContainSubstring("cursor"))
			Expect(follow.payloads).To(BeEmpty())
			Expect(pair.journalctl.liveCallCount()).To(Equal(0))
		})

		It("should announce an empty journal at once and keep the session open", func() {
			pair := newLinkPair()
			pair.journalctl.answerWith("", "", 0)

			session := pair.begin("req-empty", &devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{},
				Follow:  true,
			})

			// The marker is sent before anything has been written to the
			// journal, so a caller is told the backlog is complete rather
			// than left unable to tell an empty source from a slow one.
			Eventually(session.payloadCount, 30*time.Second, 10*time.Millisecond).Should(Equal(1))
			Expect(session.payloadAt(0).BacklogComplete).To(BeTrue())
			pair.journalctl.awaitLive()

			// No cursor exists, so the live read starts at the head of the
			// filtered set rather than resuming after an entry.
			Expect(strings.Join(pair.journalctl.liveArgsOf(0), " ")).ToNot(ContainSubstring("--after-cursor"))

			// A quiet session stays open: nothing ends it but the caller.
			Consistently(session.finished, 300*time.Millisecond, 50*time.Millisecond).Should(BeFalse())

			session.cancel()
			result := session.await()
			Expect(result.result.GetCode()).To(Equal(protocol.CodeCancelled))
		})
	})

	Context("when a method is not implemented in the role the request asks for", func() {
		It("should refuse a log request asked of the service, which would read control-plane host logs", func() {
			pair := newLinkPair()

			logReq, err := devicelogs.EncodeRequest(journalParams())
			Expect(err).ToNot(HaveOccurred())

			// The allowlist is per endpoint. This is the same arm in the other
			// direction, and the service implements no arm at all, so the
			// refusal is a property of which endpoint was asked rather than of
			// the request.
			originated, err := pair.agent.Originate("ag-logs-1", &wirepb.Request{
				Kind: &wirepb.Request_Log{Log: logReq}})
			Expect(err).ToNot(HaveOccurred())
			result := drain(originated)

			Expect(result.result.GetCode()).To(Equal(protocol.CodeMethodNotSupported))
			Expect(result.payloads).To(BeEmpty())

			// The link is untouched: a request in the direction that is
			// implemented still works.
			pair.journalctl.answerWith("still-here\n", "", 0)
			Expect(pair.request("req-after-unknown", journalParams()).result.GetCode()).To(Equal(protocol.CodeOK))
		})
	})

	Context("when several requests share one link", func() {
		It("should run them concurrently and give each its own result", func() {
			pair := newLinkPair()
			// Each reply names the unit it was asked for, so neither request
			// can be satisfied by the other's answer.
			pair.journalctl.answerFrom(func(args []string) (string, string, int) {
				for i, arg := range args {
					if arg == "-u" && i+1 < len(args) {
						return "logs for " + args[i+1] + "\n", "", 0
					}
				}
				return "", "no unit", 1
			})
			release := pair.journalctl.blockUntilReleased()

			first := pair.originate("req-a", &devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{Units: []string{"a.service"}},
			})
			second := pair.originate("req-b", &devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{Units: []string{"b.service"}},
			})

			// Both are in flight on the one link before either can finish.
			Eventually(pair.journalctl.callCount, eventTimeout).Should(Equal(2))
			release()

			firstResult, secondResult := drain(first), drain(second)
			Expect(firstResult.result.GetCode()).To(Equal(protocol.CodeOK))
			Expect(secondResult.result.GetCode()).To(Equal(protocol.CodeOK))
			Expect(firstResult.content()).To(Equal("logs for a.service\n"))
			Expect(secondResult.content()).To(Equal("logs for b.service\n"))
		})

		It("should stop only the cancelled request's device work and leave its siblings running", func() {
			pair := newLinkPair()
			pair.journalctl.answerFrom(func(args []string) (string, string, int) {
				for i, arg := range args {
					if arg == "-u" && i+1 < len(args) {
						return "logs for " + args[i+1] + "\n", "", 0
					}
				}
				return "", "no unit", 1
			})
			release := pair.journalctl.blockUntilReleased()
			DeferCleanup(release)

			cancelled := pair.originate("req-cancelled", &devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{Units: []string{"doomed.service"}},
			})
			survivor := pair.originate("req-survivor", &devicelogs.Params{
				Source:  devicelogs.SourceJournal,
				Journal: &devicelogs.JournalParams{Units: []string{"kept.service"}},
			})
			Eventually(pair.journalctl.callCount, eventTimeout).Should(Equal(2))

			Expect(cancelled.Cancel("Cancelled", "client disconnected")).To(Succeed())

			// The cancel reached the device and stopped that invocation. The
			// sibling's is still blocked, so exactly one was abandoned.
			Eventually(func() int64 { return pair.journalctl.abandoned.Load() }, eventTimeout).Should(Equal(int64(1)))
			Expect(drain(cancelled).result.GetCode()).To(Equal(protocol.CodeCancelled))

			release()
			survived := drain(survivor)
			Expect(survived.result.GetCode()).To(Equal(protocol.CodeOK))
			Expect(survived.content()).To(Equal("logs for kept.service\n"))
		})
	})

	Context("when the link ends under a running request", func() {
		It("should fail that request explicitly rather than leave it waiting", func() {
			pair := newLinkPair()
			release := pair.journalctl.blockUntilReleased()
			DeferCleanup(release)

			running := pair.originate("req-interrupted", journalParams())
			Eventually(pair.journalctl.callCount, eventTimeout).Should(Equal(1))

			// The agent goes away. Its ordered shutdown finishes or fails each
			// running request while the connection is still writable and sends
			// the Close frame last.
			pair.stopAgent()

			result := drain(running)
			Expect(result.result).ToNot(BeNil(), "a request's end is never inferred from the connection closing")
			// Which non-OK reason arrives depends on whether the agent's own
			// result won the race with the link ending. Both are correct and
			// neither is a success: a clean Close is never a request's OK.
			Expect(result.result.GetCode()).ToNot(Equal(protocol.CodeOK))
			Expect(result.payloads).To(BeEmpty())

			Eventually(pair.agentEnded, eventTimeout).Should(Receive())
		})
	})
})
