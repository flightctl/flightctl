package store_test

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/test/util/testdb"
	. "github.com/onsi/ginkgo/v2"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var storeWorkerDB testdb.WorkerDatabase

func createWorkerTestDB(ctx context.Context, log *logrus.Logger, prefix string, initDB testdb.InitDBFunc) (*config.Config, string, *gorm.DB, error) {
	workerPrefix := fmt.Sprintf("store_worker_%d", GinkgoParallelProcess())
	if prefix != "" {
		workerPrefix += "_" + prefix
	}
	return storeWorkerDB.Create(ctx, log, workerPrefix, initDB)
}

func deleteWorkerTestDB(ctx context.Context, log *logrus.Logger, cfg *config.Config, db *gorm.DB, dbName string) error {
	return storeWorkerDB.Delete(ctx, log, cfg, db, dbName)
}

func cleanupWorkerTestDB(ctx context.Context, log *logrus.Logger) error {
	return storeWorkerDB.Cleanup(ctx, log)
}
