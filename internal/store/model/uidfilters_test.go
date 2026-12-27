package model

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
	models := []struct {
		model     any
		ownerless bool
	}{
		{model: &AuthProvider{}},
		{model: &Catalog{}},
		{model: &CatalogItem{}},
		{model: &CertificateSigningRequest{}},
		{model: &Checkpoint{}},
		{model: &Device{}},
		{model: &EnrollmentApprovalPolicy{}},
		{model: &EnrollmentHookPolicy{}},
		{model: &EnrollmentRequest{}},
		{model: &Event{}, ownerless: true},
		{model: &Fleet{}},
		{model: &LabelSyncMapping{}, ownerless: true},
		{model: &Repository{}},
		{model: &ResourceSync{}},
		{model: &TemplateVersion{}},
	}
	// No list has the field selectors of these types alone.
	checked := []string{"Resource", "NamedResource", "DeviceTimestamp", "DeviceLabel"}
	for _, tt := range models {
		name := reflect.TypeOf(tt.model).Elem().Name()
		checked = append(checked, name)
		t.Run("When a "+name+" is selected by the name of an object it should also be selectable by its UID", func(t *testing.T) {
			resolver, err := selector.NewCompositeSelectorResolver(tt.model)
			require.NoError(t, err)
			selectortest.RequireUIDFilters(t, resolver, tt.ownerless)
		})
	}
	t.Run("When device labels are listed they should have the filters of devices", func(t *testing.T) {
		resolver, err := selector.NewCompositeSelectorResolver(&DeviceLabel{}, &Device{})
		require.NoError(t, err)
		selectortest.RequireUIDFilters(t, resolver, false)
	})
	require.ElementsMatch(t, checked, selectortest.ModelsWithSelectors(t, "."), "each model with field selectors must be checked")
}

func TestUIDFilterQueries(t *testing.T) {
	uid := uuid.New()
	org := uuid.New()
	tests := []struct {
		name    string
		model   any
		filter  string
		want    string
		args    []any
		wantErr bool
	}{
		{name: "When a fleet is selected by UID it should compare the column", model: &Fleet{}, filter: "metadata.uid=" + uid.String(), want: "fleets.uid = ?", args: []any{uid}},
		{name: "When a UID is invalid it should fail", model: &Fleet{}, filter: "metadata.uid=edge", wantErr: true},
		{name: "When a label sync mapping is selected by UID it should compare its identifier", model: &LabelSyncMapping{}, filter: "metadata.uid=" + uid.String(), want: "label_sync_mappings.id = ?", args: []any{uid}},
		{name: "When an event is selected by UID it should compare its name", model: &Event{}, filter: "metadata.uid=" + uid.String(), want: "events.name = ?", args: []any{uid.String()}},
		{name: "When events are selected by the UID of their object it should compare the column", model: &Event{}, filter: "involvedObject.uid=" + uid.String(), want: "events.involved_object_uid = ?", args: []any{uid}},
		{name: "When template versions are selected by owner UID it should compare the UID of the fleet", model: &TemplateVersion{}, filter: "metadata.ownerUid=" + uid.String(), want: "template_versions.fleet_uid = ?", args: []any{uid}},
		{name: "When catalog items are selected by catalog UID it should compare the column", model: &CatalogItem{}, filter: "metadata.catalogUid=" + uid.String(), want: "catalog_items.catalog_uid = ?", args: []any{uid}},
		{name: "When catalog items are selected by fleet UID it should bind the UIDs", model: &CatalogItem{OrgID: org}, filter: "fleetUid in (" + uid.String() + ")", want: "AND f.uid IN (?)", args: []any{org, uid}},
		{name: "When catalog items are selected by an invalid fleet UID it should fail", model: &CatalogItem{OrgID: org}, filter: "fleetUid in (edge)", wantErr: true},
		{name: "When resource syncs are selected by repository UID it should look it up in their organization", model: &ResourceSync{}, filter: "repositoryUid=" + uid.String(), want: "r.org_id = resource_syncs.org_id AND r.name = resource_syncs.spec->>'repository'", args: []any{uid}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver, err := selector.NewCompositeSelectorResolver(tt.model)
			require.NoError(t, err)
			fieldSelector, err := selector.NewFieldSelector(tt.filter)
			require.NoError(t, err)
			query, args, err := fieldSelector.Parse(context.Background(), resolver)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Contains(t, query, tt.want)
			require.Equal(t, tt.args, args)
		})
	}
}
