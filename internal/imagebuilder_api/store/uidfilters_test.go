package store

import (
	"context"
	"reflect"
	"testing"

	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/store/selector/selectortest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestFieldSelectorsHaveUIDFilter(t *testing.T) {
	var checked []string
	for _, model := range []any{&ImageBuild{}, &ImageExport{}, &ImagePromotion{}} {
		name := reflect.TypeOf(model).Elem().Name()
		checked = append(checked, name)
		t.Run("When an "+name+" is selected by the name of an object it should also be selectable by its UID", func(t *testing.T) {
			resolver, err := selector.NewCompositeSelectorResolver(model)
			require.NoError(t, err)
			selectortest.RequireUIDFilters(t, resolver, false)
		})
	}
	require.ElementsMatch(t, checked, selectortest.ModelsWithSelectors(t, "."), "each model with field selectors must be checked")
}

func TestImageBuildUIDFilter(t *testing.T) {
	uid := uuid.New()
	for table, model := range map[string]any{"image_exports": &ImageExport{}, "image_promotions": &ImagePromotion{}} {
		t.Run("When "+table+" are selected by the UID of a build it should look it up in their organization", func(t *testing.T) {
			resolver, err := selector.SelectorFieldResolver(model)
			require.NoError(t, err)
			fieldSelector, err := selector.NewFieldSelector("imageBuildUid=" + uid.String())
			require.NoError(t, err)
			query, args, err := fieldSelector.Parse(context.Background(), resolver)
			require.NoError(t, err)
			require.Contains(t, query, "b.org_id = "+table+".org_id AND b.name = "+table+".spec->'source'->>'imageBuildRef'")
			require.Equal(t, []any{uid}, args)
		})
	}
}
