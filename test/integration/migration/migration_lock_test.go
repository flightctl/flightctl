package migration_test

import (
	"context"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/migration"
	"github.com/flightctl/flightctl/internal/store"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var enrollmentSignerName = config.NewDefault().CA.DeviceEnrollmentSignerName

var _ = Describe("Concurrent migrations", func() {
	var (
		log    *logrus.Logger
		ctx    context.Context
		cfg    *config.Config
		db     *gorm.DB
		dbName string
	)

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
		log = flightlog.InitLogs()
		var err error
		cfg, dbName, db, err = testdb.CreateEmptyTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		db = db.WithContext(ctx)
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
	})

	AfterEach(func() {
		Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
	})

	number := func(sql string) int {
		GinkgoHelper()
		var value int
		Expect(db.Raw(sql).Scan(&value).Error).To(Succeed())
		return value
	}
	advisoryLocks := `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`
	start := func(ctx context.Context) chan error {
		done := make(chan error, 1)
		go func() { done <- migration.Run(ctx, db, log, false, enrollmentSignerName) }()
		return done
	}

	It("When a migration runs it should make a second one wait without an open transaction, and then run it", func() {
		blocker := db.Begin()
		defer blocker.Rollback()
		Expect(blocker.Exec(`LOCK TABLE organizations IN ACCESS EXCLUSIVE MODE`).Error).To(Succeed())
		waitingForTable := `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`

		first := start(ctx)
		Eventually(func() int { return number(waitingForTable) }, "20s", "50ms").Should(Equal(1))
		second := start(ctx)
		canceledCtx, cancel := context.WithCancel(ctx)
		canceled := start(canceledCtx)
		Consistently(func(g Gomega) {
			g.Expect(second).NotTo(Receive())
			g.Expect(number(advisoryLocks)).To(Equal(1))
			g.Expect(number(waitingForTable)).To(Equal(1), "only the first migration may start")
		}, "2s", "50ms").Should(Succeed())

		cancel()
		Eventually(canceled, "10s").Should(Receive(MatchError(context.Canceled)))
		Expect(blocker.Rollback().Error).To(Succeed())
		Eventually(first, "60s").Should(Receive(Succeed()))
		Eventually(second, "60s").Should(Receive(Succeed()))
		Expect(number(advisoryLocks)).To(BeZero())
	})

	It("When a migration fails it should release the lock for the next one", func() {
		Expect(migration.Run(ctx, db, log, true, enrollmentSignerName)).To(MatchError(migration.ErrDryRunComplete))
		Expect(number(advisoryLocks)).To(BeZero())
		Expect(migration.Run(ctx, db, log, false, enrollmentSignerName)).To(Succeed())
	})
})
