package dependencyref

import (
	"fmt"
	"testing"

	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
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

func TestConfigReplacementPreservesOtherRefs(t *testing.T) {
	for _, scope := range []struct {
		name, fleet, device string
		replace             func(Store, *testing.T, uuid.UUID, []model.DependencyRef) error
	}{
		{"fleet", "fleet", "", func(s Store, t *testing.T, org uuid.UUID, refs []model.DependencyRef) error {
			return s.ReplaceByFleet(t.Context(), org, "fleet", refs)
		}},
		{"fleet devices", "fleet", "device", func(s Store, t *testing.T, org uuid.UUID, refs []model.DependencyRef) error {
			return s.ReplaceDeviceRefsByFleet(t.Context(), org, "fleet", refs)
		}},
		{"fleet device", "fleet", "device", func(s Store, t *testing.T, org uuid.UUID, refs []model.DependencyRef) error {
			return s.ReplaceByFleetDevice(t.Context(), org, "fleet", "device", refs)
		}},
		{"device across fleets", "fleet", "device", func(s Store, t *testing.T, org uuid.UUID, refs []model.DependencyRef) error {
			return s.ReplaceFleetScopedDeviceRefs(t.Context(), org, "device", refs)
		}},
		{"standalone device", "", "device", func(s Store, t *testing.T, org uuid.UUID, refs []model.DependencyRef) error {
			return s.ReplaceByStandaloneDevice(t.Context(), org, "device", refs)
		}},
	} {
		t.Run(fmt.Sprintf("When replacing %s config it should preserve other refs", scope.name), func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
			sqlDB.SetMaxOpenConns(1)
			require.NoError(t, db.AutoMigrate(&model.DependencyRef{}))
			s := NewDependencyRefStore(db, logrus.New())
			org := uuid.New()
			ref := func(typ, key string) model.DependencyRef {
				return model.DependencyRef{OrgID: org, RefType: typ, ResourceKey: key, FleetName: &scope.fleet, DeviceName: &scope.device}
			}
			oci := ref(model.DependencyRefTypeOCIRepository, "oci-repository:repo")
			git, http, secret := ref("git", "git:repo/main"), ref("http", "http:repo/path"), ref("secret", "secret:ns/name")
			other := ref("git", "git:other/main")
			other.OrgID = uuid.New()
			require.NoError(t, db.Create(&oci).Error)
			for _, row := range []*model.DependencyRef{&git, &http, &secret, &other} {
				require.NoError(t, s.Upsert(t.Context(), row.OrgID, row))
			}
			require.Error(t, scope.replace(s, t, org, []model.DependencyRef{oci}))
			require.Error(t, s.Upsert(t.Context(), org, &oci))
			require.Error(t, s.BulkUpsertDeviceRefs(t.Context(), org, []model.DependencyRef{oci}))
			assertKeys := func(want ...string) {
				var keys []string
				require.NoError(t, db.Model(&model.DependencyRef{}).Pluck("resource_key", &keys).Error)
				require.ElementsMatch(t, want, keys)
			}
			assertKeys(oci.ResourceKey, git.ResourceKey, http.ResourceKey, secret.ResourceKey, other.ResourceKey)
			replacement := ref("git", "git:new/main")
			require.NoError(t, scope.replace(s, t, org, []model.DependencyRef{replacement}))
			assertKeys(oci.ResourceKey, replacement.ResourceKey, other.ResourceKey)
			require.NoError(t, scope.replace(s, t, org, nil))
			assertKeys(oci.ResourceKey, other.ResourceKey)
		})
	}
}
