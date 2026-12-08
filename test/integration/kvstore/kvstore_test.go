package kvstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/kvstore"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
)

var (
	suiteCtx      context.Context
	redisHost     string
	redisPort     uint
	redisPassword domain.SecureString
	redisCleanup  func()
)

func TestStore(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "KVstore Suite")
}

var _ = BeforeSuite(func() {
	suiteCtx = testutil.InitSuiteTracerForGinkgo("KVstore Suite")
	Expect(integrationstack.EnsureRunning(suiteCtx)).To(Succeed())

	var err error
	redisHost, redisPort, redisPassword, redisCleanup, err = testdb.CreateTestRedis(
		suiteCtx, flightlog.InitLogs())
	Expect(err).NotTo(HaveOccurred())
})

var _ = AfterSuite(func() {
	if redisCleanup != nil {
		redisCleanup()
	}
})

var _ = Describe("FleetSelector", func() {
	var (
		ctx     context.Context
		orgId   uuid.UUID
		kvStore kvstore.KVStore
		log     *logrus.Logger
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		orgId, _ = uuid.NewUUID()
		log = flightlog.InitLogs()
		var err error
		kvStore, err = kvstore.NewKVStore(ctx, log, redisHost, redisPort, redisPassword)
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		kvStore.Close()
	})

	When("fetching a git revision", func() {
		It("returns what is stored if the key exists", func() {
			key := kvstore.GitRevisionKey{
				OrgID:           orgId,
				Fleet:           "myfleet",
				TemplateVersion: "mytv",
				Repository:      "myrepo",
				TargetRevision:  "main",
			}

			updated, err := kvStore.SetNX(ctx, key.ComposeKey(), []byte("abc123"))
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeTrue())

			updated, err = kvStore.SetNX(ctx, key.ComposeKey(), []byte("def456"))
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeFalse())

			hash, err := kvStore.Get(ctx, key.ComposeKey())
			Expect(err).ToNot(HaveOccurred())
			Expect(hash).To(Equal([]byte("abc123")))
		})

		It("returns an empty string if the key doesn't exist", func() {
			key := kvstore.GitRevisionKey{
				OrgID:           orgId,
				Fleet:           "myfleet",
				TemplateVersion: "mytv",
				Repository:      "myrepo",
				TargetRevision:  "main",
			}

			hash, err := kvStore.Get(ctx, key.ComposeKey())
			Expect(err).ToNot(HaveOccurred())
			Expect(hash).To(HaveLen(0))
		})
	})

	When("setting a repo URL", func() {
		It("stores what is passed if the key doesn't exist", func() {
			key := kvstore.RepositoryUrlKey{
				OrgID:           orgId,
				Fleet:           "myfleet",
				TemplateVersion: "mytv",
				Repository:      "myrepo",
			}

			url, err := kvStore.GetOrSetNX(ctx, key.ComposeKey(), []byte("https://myurl"))
			Expect(err).ToNot(HaveOccurred())
			Expect(url).To(Equal([]byte("https://myurl")))
		})

		It("returns what is stored if the key exists", func() {
			key := kvstore.RepositoryUrlKey{
				OrgID:           orgId,
				Fleet:           "myfleet",
				TemplateVersion: "mytv",
				Repository:      "myrepo",
			}

			url, err := kvStore.GetOrSetNX(ctx, key.ComposeKey(), []byte("https://myurl"))
			Expect(err).ToNot(HaveOccurred())
			Expect(url).To(Equal([]byte("https://myurl")))

			url, err = kvStore.GetOrSetNX(ctx, key.ComposeKey(), []byte("https://otherurl"))
			Expect(err).ToNot(HaveOccurred())
			Expect(url).To(Equal([]byte("https://myurl")))
		})
	})

	When("deleting a TemplateVersion", func() {
		It("deletes all its related keys", func() {
			key := kvstore.RepositoryUrlKey{
				OrgID:           orgId,
				Fleet:           "myfleet",
				TemplateVersion: "mytv",
				Repository:      "myrepo",
			}

			updated, err := kvStore.SetNX(ctx, key.ComposeKey(), []byte("https://myurl"))
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeTrue())
			key.TemplateVersion = "othertv"
			updated, err = kvStore.SetNX(ctx, key.ComposeKey(), []byte("https://otherurl"))
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeTrue())

			key2 := kvstore.GitRevisionKey{
				OrgID:           orgId,
				Fleet:           "myfleet",
				TemplateVersion: "mytv",
				Repository:      "myrepo",
				TargetRevision:  "main",
			}

			updated, err = kvStore.SetNX(ctx, key2.ComposeKey(), []byte("abc123"))
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeTrue())
			key2.TemplateVersion = "othertv"
			updated, err = kvStore.SetNX(ctx, key2.ComposeKey(), []byte("def456"))
			Expect(err).ToNot(HaveOccurred())
			Expect(updated).To(BeTrue())

			tvkey := kvstore.TemplateVersionKey{OrgID: orgId, Fleet: "myfleet", TemplateVersion: "mytv"}
			err = kvStore.DeleteKeysForTemplateVersion(ctx, tvkey.ComposeKey())
			Expect(err).ToNot(HaveOccurred())

			ret, err := kvStore.Get(ctx, key.ComposeKey())
			Expect(err).ToNot(HaveOccurred())
			Expect(ret).To(Equal([]byte("https://otherurl")))
			ret, err = kvStore.Get(ctx, key2.ComposeKey())
			Expect(err).ToNot(HaveOccurred())
			Expect(ret).To(Equal([]byte("def456")))

			key.TemplateVersion = "mytv"
			key2.TemplateVersion = "mytv"
			ret, err = kvStore.Get(ctx, key.ComposeKey())
			Expect(err).ToNot(HaveOccurred())
			Expect(ret).To(BeEmpty())
			ret, err = kvStore.Get(ctx, key2.ComposeKey())
			Expect(err).ToNot(HaveOccurred())
			Expect(ret).To(BeEmpty())
		})
	})
})

// ListByPrefix is exercised against a real server because its behaviour comes
// from SCAN and from how the prefix is turned into a match pattern, neither of
// which an in-memory stand-in reproduces.
var _ = Describe("ListByPrefix", func() {
	var (
		ctx     context.Context
		kvStore kvstore.KVStore
		log     *logrus.Logger
		prefix  string
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		kvStore, err = kvstore.NewKVStore(ctx, log, redisHost, redisPort, redisPassword)
		Expect(err).ToNot(HaveOccurred())
		Expect(kvStore.DeleteAllKeys(ctx)).To(Succeed())
		prefix = "listbyprefix-test/" + uuid.NewString() + "/"
	})

	AfterEach(func() {
		if kvStore != nil {
			kvStore.Close()
		}
	})

	It("returns only the keys under the prefix, with their values", func() {
		Expect(kvStore.Set(ctx, prefix+"a", []byte("first"), 0)).To(Succeed())
		Expect(kvStore.Set(ctx, prefix+"b", []byte("second"), 0)).To(Succeed())
		Expect(kvStore.Set(ctx, "other/c", []byte("third"), 0)).To(Succeed())

		entries, err := kvStore.ListByPrefix(ctx, prefix)
		Expect(err).ToNot(HaveOccurred())
		Expect(entries).To(HaveLen(2))
		Expect(entries).To(HaveKeyWithValue(prefix+"a", []byte("first")))
		Expect(entries).To(HaveKeyWithValue(prefix+"b", []byte("second")))
	})

	It("omits a key whose expiry has passed", func() {
		Expect(kvStore.Set(ctx, prefix+"short", []byte("gone soon"), time.Second)).To(Succeed())
		Expect(kvStore.Set(ctx, prefix+"long", []byte("still here"), time.Minute)).To(Succeed())

		Eventually(func() map[string][]byte {
			entries, err := kvStore.ListByPrefix(ctx, prefix)
			Expect(err).ToNot(HaveOccurred())
			return entries
		}, 10*time.Second, 250*time.Millisecond).Should(And(
			HaveLen(1), HaveKey(prefix+"long"),
		))
	})

	It("treats pattern characters in the prefix literally", func() {
		// A prefix holding glob syntax must match itself, not act as a
		// wildcard that reaches keys belonging to something else.
		literal := prefix + "a[0]*?/"
		Expect(kvStore.Set(ctx, literal+"x", []byte("mine"), 0)).To(Succeed())
		Expect(kvStore.Set(ctx, prefix+"a0/x", []byte("not mine"), 0)).To(Succeed())

		entries, err := kvStore.ListByPrefix(ctx, literal)
		Expect(err).ToNot(HaveOccurred())
		Expect(entries).To(HaveLen(1))
		Expect(entries).To(HaveKeyWithValue(literal+"x", []byte("mine")))
	})

	It("returns nothing for a prefix with no keys", func() {
		entries, err := kvStore.ListByPrefix(ctx, prefix+"absent/")
		Expect(err).ToNot(HaveOccurred())
		Expect(entries).To(BeEmpty())
	})

	It("refuses to scan without a prefix", func() {
		_, err := kvStore.ListByPrefix(ctx, "")
		Expect(err).To(HaveOccurred())
	})
})
