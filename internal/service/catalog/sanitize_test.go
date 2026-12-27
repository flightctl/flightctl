package catalog

import (
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestSanitizeCatalogItem(t *testing.T) {
	t.Run("When the item has UIDs it should clear them", func(t *testing.T) {
		item := &domain.CatalogItem{Metadata: domain.CatalogItemMeta{
			Name:       lo.ToPtr("app"),
			Catalog:    "default",
			Uid:        lo.ToPtr("uid"),
			OwnerUid:   lo.ToPtr("owner-uid"),
			CatalogUid: lo.ToPtr("catalog-uid"),
		}}
		SanitizeCatalogItem(item)
		require.Equal(t, domain.CatalogItemMeta{Name: lo.ToPtr("app"), Catalog: "default"}, item.Metadata)
	})
}
