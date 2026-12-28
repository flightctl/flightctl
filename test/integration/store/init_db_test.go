package store_test

import (
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/store"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// The other specs open their database without the metrics server, see store.InitDBForTest.
var _ = Describe("Database handles of the services", func() {
	DescribeTable("When a service opens its database it should connect as its user and export connection metrics",
		func(initDB func(*config.Config, *logrus.Logger) (*gorm.DB, error), user func(*config.Config) string) {
			ctx := testutil.StartSpecTracerForGinkgo(suiteCtx)
			log := flightlog.InitLogs()
			cfg, name, testDB, err := testdb.CreateTestDB(ctx, log, "", store.InitDBForTest)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(testdb.DeleteTestDB(ctx, log, cfg, testDB, name)).To(Succeed())
			})

			db, err := initDB(cfg, log)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(testdb.CloseDB, db)

			Expect(store.CheckHealth(ctx, db)).To(Succeed())
			var current string
			Expect(db.WithContext(ctx).Raw(`SELECT current_user`).Scan(&current).Error).To(Succeed())
			Expect(current).To(Equal(user(cfg)))
			Expect(db.Config.Plugins).To(HaveKey("gorm:prometheus"))
		},
		Entry("for its own queries", store.InitDB, func(cfg *config.Config) string { return cfg.Database.User }),
		Entry("for migrations", store.InitMigrationDB, func(cfg *config.Config) string { return cfg.Database.MigrationUser }),
	)
})
