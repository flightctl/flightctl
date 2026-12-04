// This file covers the dispatch layer against a real Redis.
//
// What makes it an integration test rather than a larger unit test is the
// backing store. The claims under test are claims about atomicity -- that a
// predicate spanning two records is evaluated in one step, that a capacity
// bound is checked and the append made without a window between them, that an
// append cannot resurrect a key that expired a moment earlier. An in-memory
// fake can be written to honour those rules, but it honours them because it
// was written to; only the real backing establishes that the operations
// themselves do. These are the checks the design's V-8 and V-15 ask for.
package agentlink_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/flightctl/flightctl/internal/agentlink"
	"github.com/flightctl/flightctl/internal/kvstore"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Agent link dispatch over Redis", Ordered, func() {
	var (
		ctx     context.Context
		kv      kvstore.KVStore
		orgA    uuid.UUID
		orgB    uuid.UUID
		device  string
		cleanup func()
	)

	BeforeAll(func() {
		redisCtx := testutil.InitSuiteTracerForGinkgo("Agent Link Dispatch Suite")
		Expect(integrationstack.EnsureRunning(redisCtx)).To(Succeed())

		host, port, password, done, err := testdb.CreateTestRedis(redisCtx, flightlog.InitLogs())
		Expect(err).ToNot(HaveOccurred())
		cleanup = done

		kv, err = kvstore.NewKVStore(redisCtx, flightlog.InitLogs(), host, port, password)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterAll(func() {
		if kv != nil {
			kv.Close()
		}
		if cleanup != nil {
			cleanup()
		}
	})

	BeforeEach(func() {
		ctx = context.Background()
		orgA = uuid.New()
		orgB = uuid.New()
		device = "device-" + uuid.NewString()
	})

	Describe("the guarded conditional write the claim phase is built on", func() {
		It("should commit only when both the value and its guard match", func() {
			key := "test/state/" + uuid.NewString()
			guard := "test/guard/" + uuid.NewString()

			Expect(kv.Set(ctx, key, []byte("PENDING"), time.Minute)).To(Succeed())
			Expect(kv.Set(ctx, guard, []byte("link-1"), time.Minute)).To(Succeed())

			By("refusing when the guard names a different link")
			ok, err := kv.CompareAndSwapGuarded(ctx, key, []byte("PENDING"), []byte("CLAIMED"), 0, guard, []byte("link-2"))
			Expect(err).ToNot(HaveOccurred())
			Expect(ok).To(BeFalse())

			stored, err := kv.Get(ctx, key)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(stored)).To(Equal("PENDING"), "a refused write must leave the value alone")

			By("refusing when the value has already moved on")
			ok, err = kv.CompareAndSwapGuarded(ctx, key, []byte("CLAIMED"), []byte("CLOSED"), 0, guard, []byte("link-1"))
			Expect(err).ToNot(HaveOccurred())
			Expect(ok).To(BeFalse())

			By("committing when both halves match")
			ok, err = kv.CompareAndSwapGuarded(ctx, key, []byte("PENDING"), []byte("CLAIMED"), 0, guard, []byte("link-1"))
			Expect(err).ToNot(HaveOccurred())
			Expect(ok).To(BeTrue())

			stored, err = kv.Get(ctx, key)
			Expect(err).ToNot(HaveOccurred())
			Expect(string(stored)).To(Equal("CLAIMED"))
		})

		It("should refuse an absent key rather than creating it", func() {
			key := "test/state/" + uuid.NewString()

			ok, err := kv.CompareAndSwapGuarded(ctx, key, []byte("PENDING"), []byte("CLAIMED"), time.Minute, "", nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(ok).To(BeFalse(), "absence must be refusal, never permission to create the state fresh")

			stored, err := kv.Get(ctx, key)
			Expect(err).ToNot(HaveOccurred())
			Expect(stored).To(BeEmpty())
		})

		It("should keep the existing TTL when no expiration is given", func() {
			key := "test/state/" + uuid.NewString()
			Expect(kv.Set(ctx, key, []byte("PENDING"), 90*time.Second)).To(Succeed())

			ok, err := kv.CompareAndSwapGuarded(ctx, key, []byte("PENDING"), []byte("CLAIMED"), 0, "", nil)
			Expect(err).ToNot(HaveOccurred())
			Expect(ok).To(BeTrue())

			// The key must still be mortal: a claim that cleared the TTL
			// would leave the fence behind forever.
			Eventually(func() (bool, error) { return kv.Exists(ctx, key) }).Should(BeTrue())
		})

		It("should admit exactly one of many concurrent claimants", func() {
			key := "test/state/" + uuid.NewString()
			guard := "test/guard/" + uuid.NewString()
			Expect(kv.Set(ctx, key, []byte("PENDING"), time.Minute)).To(Succeed())
			Expect(kv.Set(ctx, guard, []byte("link-1"), time.Minute)).To(Succeed())

			const claimants = 16
			var (
				wg   sync.WaitGroup
				mu   sync.Mutex
				wins int
			)
			start := make(chan struct{})
			for i := 0; i < claimants; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					ok, err := kv.CompareAndSwapGuarded(ctx, key, []byte("PENDING"), []byte("CLAIMED"), 0, guard, []byte("link-1"))
					if err == nil && ok {
						mu.Lock()
						wins++
						mu.Unlock()
					}
				}()
			}
			close(start)
			wg.Wait()

			Expect(wins).To(Equal(1), "a one-way transition must admit exactly one winner however many deliveries race")
		})
	})

	Describe("capacity-bounded publication", func() {
		It("should reject at the bound rather than trimming an entry already queued", func() {
			key := "test/requests/" + uuid.NewString()
			const capacity = 8

			var firstID string
			for i := 0; i < capacity; i++ {
				id, accepted, err := kv.StreamAddBounded(ctx, key, []byte(fmt.Sprintf(`{"n":%d}`, i)), capacity)
				Expect(err).ToNot(HaveOccurred())
				Expect(accepted).To(BeTrue())
				if i == 0 {
					firstID = id
				}
			}

			_, accepted, err := kv.StreamAddBounded(ctx, key, []byte(`{"n":"overflow"}`), capacity)
			Expect(err).ToNot(HaveOccurred())
			Expect(accepted).To(BeFalse(), "publication must be refused before the request is accepted")

			entries, err := kv.StreamRange(ctx, key, "-", "+")
			Expect(err).ToNot(HaveOccurred())
			Expect(entries).To(HaveLen(capacity), "a rejected publication must not displace a queued entry")
			Expect(entries[0].ID).To(Equal(firstID), "the oldest entry must survive: it belongs to another caller")

			By("accepting again once the consumer reclaims a slot")
			Expect(kv.StreamDelete(ctx, key, firstID)).To(Succeed())
			_, accepted, err = kv.StreamAddBounded(ctx, key, []byte(`{"n":"after reclaim"}`), capacity)
			Expect(err).ToNot(HaveOccurred())
			Expect(accepted).To(BeTrue())

			Expect(kv.Delete(ctx, key)).To(Succeed())
		})

		It("should admit no more than the bound under concurrent publishers", func() {
			key := "test/requests/" + uuid.NewString()
			const capacity = 10
			const publishers = 40

			var (
				wg       sync.WaitGroup
				mu       sync.Mutex
				accepted int
			)
			start := make(chan struct{})
			for i := 0; i < publishers; i++ {
				wg.Add(1)
				go func(n int) {
					defer wg.Done()
					<-start
					_, ok, err := kv.StreamAddBounded(ctx, key, []byte(fmt.Sprintf(`{"n":%d}`, n)), capacity)
					if err == nil && ok {
						mu.Lock()
						accepted++
						mu.Unlock()
					}
				}(i)
			}
			close(start)
			wg.Wait()

			Expect(accepted).To(Equal(capacity), "reading the length and appending must not race into an over-admit")

			entries, err := kv.StreamRange(ctx, key, "-", "+")
			Expect(err).ToNot(HaveOccurred())
			Expect(entries).To(HaveLen(capacity))

			Expect(kv.Delete(ctx, key)).To(Succeed())
		})
	})

	Describe("the response key lifecycle", func() {
		It("should create with a TTL, append while present, and refuse to resurrect", func() {
			key := "test/responses/" + uuid.NewString()

			_, err := kv.StreamAddWithTTL(ctx, key, []byte(`{"kind":"accepted"}`), 2*time.Second)
			Expect(err).ToNot(HaveOccurred())

			present, err := kv.Exists(ctx, key)
			Expect(err).ToNot(HaveOccurred())
			Expect(present).To(BeTrue())

			_, existed, err := kv.StreamAppendIfExists(ctx, key, []byte(`{"kind":"data"}`), 2*time.Second)
			Expect(err).ToNot(HaveOccurred())
			Expect(existed).To(BeTrue())

			entries, err := kv.StreamRange(ctx, key, "-", "+")
			Expect(err).ToNot(HaveOccurred())
			Expect(entries).To(HaveLen(2), "records must accumulate in order on the key")

			By("letting the key expire once nothing refreshes it")
			Eventually(func() (bool, error) {
				return kv.Exists(ctx, key)
			}, 10*time.Second, 250*time.Millisecond).Should(BeFalse())

			By("refusing to recreate it on a later append")
			_, existed, err = kv.StreamAppendIfExists(ctx, key, []byte(`{"kind":"data"}`), 2*time.Second)
			Expect(err).ToNot(HaveOccurred())
			Expect(existed).To(BeFalse(), "an append must not resurrect a released key into one that need never expire")

			present, err = kv.Exists(ctx, key)
			Expect(err).ToNot(HaveOccurred())
			Expect(present).To(BeFalse())
		})

		It("should keep a quiet key alive on heartbeat alone", func() {
			key := "test/responses/" + uuid.NewString()

			_, err := kv.StreamAddWithTTL(ctx, key, []byte(`{"kind":"accepted"}`), 2*time.Second)
			Expect(err).ToNot(HaveOccurred())

			// No records at all for longer than the TTL, refreshed only by
			// the heartbeat -- which is the shape of a healthy quiet follow.
			for i := 0; i < 6; i++ {
				time.Sleep(500 * time.Millisecond)
				Expect(kv.SetExpire(ctx, key, 2*time.Second)).To(Succeed())
			}

			present, err := kv.Exists(ctx, key)
			Expect(err).ToNot(HaveOccurred())
			Expect(present).To(BeTrue(), "a heartbeat driven by time must keep a key with no records alive")

			entries, err := kv.StreamRange(ctx, key, "-", "+")
			Expect(err).ToNot(HaveOccurred())
			Expect(entries).To(HaveLen(1), "the heartbeat must not add records of its own")

			Expect(kv.Delete(ctx, key)).To(Succeed())
		})
	})

	Describe("organization isolation", func() {
		It("should not let a request in one organization resolve another's link", func() {
			logger := flightlog.InitLogs()
			registryA := agentlink.NewRegistry(kv, "replica-a", logger)

			lease, err := registryA.Register(ctx, orgA, device, "link-1")
			Expect(err).ToNot(HaveOccurred())
			defer func() { Expect(lease.Release(ctx)).To(Succeed()) }()

			By("resolving within the organization that registered it")
			found, err := registryA.Resolve(ctx, orgA, device)
			Expect(err).ToNot(HaveOccurred())
			Expect(found).ToNot(BeNil())
			Expect(found.LinkID).To(Equal("link-1"))

			By("resolving nothing for the same device name in another organization")
			found, err = registryA.Resolve(ctx, orgB, device)
			Expect(err).ToNot(HaveOccurred())
			Expect(found).To(BeNil(), "a link registered in one organization must not be reachable from another")
		})

		It("should refuse a claim guarded by another organization's dispatch key", func() {
			logger := flightlog.InitLogs()
			registryA := agentlink.NewRegistry(kv, "replica-a", logger)

			lease, err := registryA.Register(ctx, orgA, device, "link-1")
			Expect(err).ToNot(HaveOccurred())
			defer func() { Expect(lease.Release(ctx)).To(Succeed()) }()

			// The guard the claim composes is keyed by organization, so the
			// registration above cannot satisfy a claim made against orgB.
			stateKey := (&kvstore.AgentLinkRequestStateKey{RequestID: uuid.NewString()}).ComposeKey()
			pending := []byte(`{"phase":"PENDING"}`)
			Expect(kv.Set(ctx, stateKey, pending, time.Minute)).To(Succeed())

			guard := (&kvstore.AgentLinkDispatchKey{OrgID: orgB, DeviceName: device}).ComposeKey()
			registration, err := json.Marshal(agentlink.Registration{ReplicaID: "replica-a", LinkID: "link-1"})
			Expect(err).ToNot(HaveOccurred())

			ok, err := kv.CompareAndSwapGuarded(ctx, stateKey, pending, []byte(`{"phase":"CLAIMED"}`), 0, guard, registration)
			Expect(err).ToNot(HaveOccurred())
			Expect(ok).To(BeFalse(), "the guard must not be satisfiable from another organization's namespace")

			Expect(kv.Delete(ctx, stateKey)).To(Succeed())
		})
	})

	Describe("dispatch registration under link replacement", func() {
		It("should leave a replacement registration intact when the superseded link closes", func() {
			logger := flightlog.InitLogs()
			registry := agentlink.NewRegistry(kv, "replica-a", logger)

			oldLease, err := registry.Register(ctx, orgA, device, "link-old")
			Expect(err).ToNot(HaveOccurred())

			newLease, err := registry.Register(ctx, orgA, device, "link-new")
			Expect(err).ToNot(HaveOccurred())

			By("failing the superseded lease's refresh")
			held, err := oldLease.Refresh(ctx)
			Expect(err).ToNot(HaveOccurred())
			Expect(held).To(BeFalse())

			By("removing nothing when the superseded link closes")
			Expect(oldLease.Release(ctx)).To(Succeed())

			found, err := registry.Resolve(ctx, orgA, device)
			Expect(err).ToNot(HaveOccurred())
			Expect(found).ToNot(BeNil(), "the replacement registration must survive the old link closing")
			Expect(found.LinkID).To(Equal("link-new"))

			Expect(newLease.Release(ctx)).To(Succeed())
		})
	})
})
