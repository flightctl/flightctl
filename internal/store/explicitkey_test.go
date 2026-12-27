package store_test

import (
	"testing"

	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func newGuardedDryRunDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open("host=localhost"), &gorm.Config{DryRun: true, DisableAutomaticPing: true, SkipDefaultTransaction: true})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, store.RegisterExplicitKeyGuard(db))
	return db
}

func TestExplicitKeyGuard(t *testing.T) {
	orgID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	keyed := func() model.Fleet {
		return model.Fleet{Resource: model.Resource{OrgID: orgID, Name: "production"}}
	}

	tests := []struct {
		name    string
		run     func(db *gorm.DB) *gorm.DB
		refused bool
	}{
		{
			name:    "When a read takes its key from the model it should be refused",
			run:     func(db *gorm.DB) *gorm.DB { fleet := keyed(); return db.Take(&fleet) },
			refused: true,
		},
		{
			name:    "When a read of one row has neither a key nor a condition it should be refused",
			run:     func(db *gorm.DB) *gorm.DB { return db.First(&model.Device{}) },
			refused: true,
		},
		{
			name:    "When a list takes its organization from the model it should be refused",
			run:     func(db *gorm.DB) *gorm.DB { fleet := keyed(); return db.Find(&fleet) },
			refused: true,
		},
		{
			name: "When an update takes its key from the model it should be refused",
			run: func(db *gorm.DB) *gorm.DB {
				fleet := keyed()
				return db.Model(&fleet).Updates(map[string]any{"owner": nil})
			},
			refused: true,
		},
		{
			name:    "When a deletion takes its key from the model it should be refused",
			run:     func(db *gorm.DB) *gorm.DB { fleet := keyed(); return db.Unscoped().Delete(&fleet) },
			refused: true,
		},
		{
			name: "When a catalog item is deleted by its model it should be refused",
			run: func(db *gorm.DB) *gorm.DB {
				return db.Delete(&model.CatalogItem{OrgID: orgID, CatalogName: "default", AppName: "app"})
			},
			refused: true,
		},
		{
			name: "When an update has a condition but its model has only a name it should be refused",
			run: func(db *gorm.DB) *gorm.DB {
				return db.Model(&model.Fleet{Resource: model.Resource{Name: "production"}}).Where("resource_version = ?", 3).Updates(map[string]any{"owner": nil})
			},
			refused: true,
		},
		{
			name: "When a deletion has a condition but its model has only an organization it should be refused",
			run: func(db *gorm.DB) *gorm.DB {
				return db.Where("resource_version = ?", 3).Delete(&model.Fleet{Resource: model.Resource{OrgID: orgID}})
			},
			refused: true,
		},
		{
			name: "When an update has a condition and its model has a UID it should be accepted",
			run: func(db *gorm.DB) *gorm.DB {
				fleet := keyed()
				fleet.UID = uuid.MustParse("22222222-2222-2222-2222-222222222222")
				return db.Model(&fleet).Where("org_id = ? AND uid = ?", orgID, fleet.UID).Updates(map[string]any{"owner": nil})
			},
		},
		{
			name: "When an update has a condition and the table is identified by name it should be accepted",
			run: func(db *gorm.DB) *gorm.DB {
				event := model.Event{NamedResource: model.NamedResource{OrgID: orgID, Name: "created"}}
				return db.Model(&event).Where("org_id = ? AND name = ?", orgID, "created").Updates(map[string]any{"reason": ""})
			},
		},
		{
			name: "When a read has an explicit condition it should be accepted",
			run: func(db *gorm.DB) *gorm.DB {
				return db.Where("org_id = ? AND name = ?", orgID, "production").Take(&model.Fleet{})
			},
		},
		{
			name: "When a read has an inline condition it should be accepted",
			run: func(db *gorm.DB) *gorm.DB {
				return db.Take(&model.Fleet{}, "org_id = ? AND name = ?", orgID, "production")
			},
		},
		{
			name: "When an update has an explicit condition it should be accepted",
			run: func(db *gorm.DB) *gorm.DB {
				return db.Model(&model.Fleet{}).Where("org_id = ? AND name = ?", orgID, "production").Updates(map[string]any{"owner": nil})
			},
		},
		{
			name: "When a deletion has an explicit condition it should be accepted",
			run: func(db *gorm.DB) *gorm.DB {
				return db.Unscoped().Where("org_id = ? AND name = ?", orgID, "production").Delete(&model.Fleet{})
			},
		},
		{
			name: "When all rows are listed it should be accepted",
			run:  func(db *gorm.DB) *gorm.DB { return db.Find(&[]model.Fleet{}) },
		},
		{
			name: "When all rows are counted it should be accepted",
			run:  func(db *gorm.DB) *gorm.DB { var count int64; return db.Model(&model.Fleet{}).Count(&count) },
		},
		{
			name: "When a statement is raw SQL it should be accepted",
			run: func(db *gorm.DB) *gorm.DB {
				return db.Raw("SELECT * FROM fleets").Find(&model.Fleet{})
			},
		},
		{
			name: "When the table holds no resources it should be accepted",
			run:  func(db *gorm.DB) *gorm.DB { return db.First(&model.Organization{}) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run(newGuardedDryRunDB(t)).Error
			if tt.refused {
				require.ErrorIs(t, err, store.ErrImplicitKey)
				return
			}
			require.NoError(t, err)
		})
	}
}
