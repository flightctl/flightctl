package dependencyref

import (
	"testing"

	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// TestNewDependencyRefStore_ReturnsNonNilStore proves the constructor builds
// a working Store without dialing the database, and (via the package
// compiling at all) that the compile-time conformance check in store.go
// holds.
func TestNewDependencyRefStore_ReturnsNonNilStore(t *testing.T) {
	req := require.New(t)

	s := NewDependencyRefStore(nil, logrus.New())

	req.NotNil(s)
}

func TestConfigCleanupPreservesEndpoints(t *testing.T) {
	for _, tt := range []struct {
		name  string
		apply func(Store, *testing.T, uuid.UUID, string) error
	}{
		{"When replacing standalone config refs it should preserve OCI refs", func(s Store, t *testing.T, orgID uuid.UUID, name string) error {
			return s.ReplaceByStandaloneDevice(t.Context(), orgID, name, nil)
		}},
		{"When processing delayed device cleanup it should preserve OCI refs", func(s Store, t *testing.T, orgID uuid.UUID, name string) error {
			return s.DeleteByDevice(t.Context(), orgID, name)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			sqlDB.SetMaxOpenConns(1)
			require.NoError(t, db.AutoMigrate(&model.DependencyRef{}))
			s := NewDependencyRefStore(db, logrus.New())
			orgID := uuid.New()
			const name, endpointKey = "device", "oci-endpoint:registry.example"
			for _, ref := range []model.DependencyRef{
				{OrgID: orgID, RefType: model.DependencyRefTypeOCIEndpoint, ResourceKey: endpointKey, DeviceName: lo.ToPtr(name)},
				{OrgID: orgID, RefType: "git", ResourceKey: "git:repo/main", DeviceName: lo.ToPtr(name)},
				{OrgID: uuid.New(), RefType: "git", ResourceKey: "git:other/main", DeviceName: lo.ToPtr(name)},
			} {
				require.NoError(t, db.Create(&ref).Error)
			}
			require.NoError(t, tt.apply(s, t, orgID, name))
			var keys []string
			require.NoError(t, db.Model(&model.DependencyRef{}).Pluck("resource_key", &keys).Error)
			require.ElementsMatch(t, []string{endpointKey, "git:other/main"}, keys)
		})
	}
}
