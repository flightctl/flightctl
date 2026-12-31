// Package migrations contains additive schema migrations that are not owned
// by a single existing resource store.
package migrations

import (
	"context"

	"github.com/flightctl/flightctl/internal/store"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// FederatedDevice creates the all_devices, device_report_state, and
// federated_device_dirty tables and installs the triggers that feed local
// projection and child reporting. The migration is additive and leaves all
// existing tables and primary keys untouched.
func FederatedDevice(ctx context.Context, db *gorm.DB, log logrus.FieldLogger) error {
	return store.NewFederatedDeviceStore(db, log).InitialMigration(ctx)
}
