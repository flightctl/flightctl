package store_test

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/store"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
)

const metricsPlugin = "plugin gorm:prometheus"

// behaviorOf lists by name what code under test can notice about the database handle it is given.
func behaviorOf(ctx context.Context, db *gorm.DB) map[string]string {
	GinkgoHelper()
	sqlDB, err := db.DB()
	Expect(err).NotTo(HaveOccurred())
	behavior := map[string]string{
		"MaxOpenConnections":     fmt.Sprint(sqlDB.Stats().MaxOpenConnections),
		"TranslateError":         fmt.Sprint(db.TranslateError),
		"SkipDefaultTransaction": fmt.Sprint(db.SkipDefaultTransaction),
		"PrepareStmt":            fmt.Sprint(db.PrepareStmt),
		"FullSaveAssociations":   fmt.Sprint(db.FullSaveAssociations),
		"AllowGlobalUpdate":      fmt.Sprint(db.AllowGlobalUpdate),
		"QueryFields":            fmt.Sprint(db.QueryFields),
		"CreateBatchSize":        fmt.Sprint(db.CreateBatchSize),
		"NamingStrategy":         fmt.Sprintf("%+v", db.NamingStrategy),
	}
	for name := range db.Plugins {
		behavior["plugin "+name] = "registered"
	}
	var settings []struct{ Name, Setting string }
	// The defaults say nothing about how the connection was opened, and those of an extension are
	// listed only once the connection has used it.
	Expect(db.WithContext(ctx).Raw(`SELECT name, setting FROM pg_settings WHERE source <> 'default'`).Scan(&settings).Error).To(Succeed())
	Expect(settings).NotTo(BeEmpty())
	for _, s := range settings {
		behavior["Postgres setting "+s.Name] = s.Setting
	}
	return behavior
}

var _ = Describe("Database handles", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = testutil.StartSpecTracerForGinkgo(suiteCtx)
	})

	// create returns a database as other specs get it.
	create := func() (*config.Config, *gorm.DB, func()) {
		GinkgoHelper()
		log := flightlog.InitLogs()
		cfg, name, db, err := testdb.CreateTestDB(ctx, log, "", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		return cfg, db, func() { Expect(testdb.DeleteTestDB(ctx, log, cfg, db, name)).To(Succeed()) }
	}

	DescribeTable("When a service opens its database it should connect as its user and export connection metrics",
		func(initDB testdb.InitDBFunc, user func(*config.Config) string) {
			cfg, _, cleanup := create()
			DeferCleanup(cleanup)
			db, err := initDB(cfg, flightlog.InitLogs())
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(testdb.CloseDB, db)

			Expect(store.CheckHealth(ctx, db)).To(Succeed())
			var current string
			Expect(db.WithContext(ctx).Raw(`SELECT current_user`).Scan(&current).Error).To(Succeed())
			Expect(current).To(Equal(user(cfg)))
			Expect(behaviorOf(ctx, db)).To(HaveKey(metricsPlugin))
		},
		Entry("for its own queries", store.InitDB, func(cfg *config.Config) string { return cfg.Database.User }),
		Entry("for migrations", store.InitMigrationDB, func(cfg *config.Config) string { return cfg.Database.MigrationUser }),
	)

	It("When a spec gets a reused database its handle should differ from a service's only in the metrics", func() {
		// The second handle has kept connections and shared schemas.
		_, _, cleanup := create()
		cleanup()
		cfg, specDB, cleanup := create()
		DeferCleanup(cleanup)
		serviceDB, err := store.InitDB(cfg, flightlog.InitLogs())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(testdb.CloseDB, serviceDB)

		service, spec := behaviorOf(ctx, serviceDB), behaviorOf(ctx, specDB)
		var differences []string
		for name := range service {
			if spec[name] != service[name] {
				differences = append(differences, fmt.Sprintf("%s: service %q, spec %q", name, service[name], spec[name]))
			}
		}
		for name := range spec {
			if _, ok := service[name]; !ok {
				differences = append(differences, fmt.Sprintf("%s: only the spec has it", name))
			}
		}
		Expect(differences).To(ConsistOf(HavePrefix(metricsPlugin + ":")))
	})
})
