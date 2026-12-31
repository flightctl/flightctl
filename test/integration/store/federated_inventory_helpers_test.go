package store_test

import (
	"context"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// ensureFederatedInventorySchema creates the additive federated inventory
// tables when the shared test template predates them. The application user
// cannot create tables, so the migration runs as the migration user.
func ensureFederatedInventorySchema(ctx context.Context, db *gorm.DB, cfg *config.Config, log *logrus.Logger) {
	if db.Migrator().HasTable(&model.FederatedDevice{}) {
		return
	}
	migrationDB, err := store.InitMigrationDB(cfg, log, store.WithoutMetricsServer())
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(testdb.CloseDB, migrationDB)
	Expect(store.NewFederatedDeviceStore(migrationDB, log.WithField("pkg", "federated-device-migration")).InitialMigration(ctx)).To(Succeed())
}
