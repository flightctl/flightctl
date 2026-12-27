package store_test

import (
	"sync"

	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	flightlog "github.com/flightctl/flightctl/pkg/log"
	testutil "github.com/flightctl/flightctl/test/util"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gorm.io/gorm"
)

var _ = Describe("GORM schema cache", func() {
	It("When related models are first used concurrently it should not race", func() {
		ctx := testutil.StartSpecTracerForGinkgo(suiteCtx)
		log := flightlog.InitLogs()
		cfg, dbName, db, err := testdb.CreateTestDB(ctx, log, "schema_race_", store.InitDB)
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			Expect(testdb.DeleteTestDB(ctx, log, cfg, db, dbName)).To(Succeed())
		}()

		const workers = 16
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				session := db.Session(&gorm.Session{DryRun: true})
				switch i % 4 {
				case 0:
					var rows []model.Repository
					_ = session.Find(&rows).Error
				case 1:
					_ = session.Create(&model.Device{}).Error
				case 2:
					var rows []model.Fleet
					_ = session.Find(&rows).Error
				case 3:
					var rows []model.TemplateVersion
					_ = session.Find(&rows).Error
				}
			}()
		}
		close(start)
		wg.Wait()
	})
})
