package migration

import (
	"fmt"

	"github.com/flightctl/flightctl/internal/domain"
	imagebuilderdomain "github.com/flightctl/flightctl/internal/imagebuilder_api/domain"
	"github.com/flightctl/flightctl/internal/store/schema"
	"gorm.io/gorm"
)

// smallTableReferences are the references between tables that do not grow with
// the number of devices.
var smallTableReferences = []struct {
	schema.Reference
	onDelete schema.DeleteRule
}{
	{ownerReference("fleets", domain.ResourceSyncKind, "resource_syncs"), schema.SetNull},
	{ownerReference("catalogs", domain.ResourceSyncKind, "resource_syncs"), schema.SetNull},
	{ownerReference("catalog_items", domain.ResourceSyncKind, "resource_syncs"), schema.SetNull},
	{ownerReference("image_exports", string(imagebuilderdomain.ResourceKindImageBuild), "image_builds"), schema.SetNull},
	{parentReference("catalog_items", "catalog", "catalogs"), schema.Refuse},
	{parentReference("template_versions", "fleet", "fleets"), schema.Cascade},
	{fleetRepositoryReference(), schema.Cascade},
}

// ownerReference describes owner_uid next to an owner with the format "kind/name".
func ownerReference(table, kind, ownerTable string) schema.Reference {
	return schema.Reference{
		Table: table, Column: "owner_uid", NameColumn: "owner",
		Targets: []schema.Target{{Table: ownerTable, Name: schema.OwnerOfKind("owner", kind)}},
	}
}

// parentReference describes <parent>_uid next to <parent>_name, which must exist.
func parentReference(table, parent, parentTable string) schema.Reference {
	name := parent + "_name"
	return schema.Reference{
		Table: table, Column: parent + "_uid", NameColumn: name, Required: true,
		Targets: []schema.Target{{Table: parentTable, Name: schema.NameIn(name)}},
	}
}

func fleetRepositoryReference() schema.Reference {
	reference := parentReference("fleet_repos", "fleet", "fleets")
	reference.OrgColumn = "fleet_org_id"
	return reference
}

func linkSmallTables(db *gorm.DB) error {
	if err := createMissingCatalogs(db); err != nil {
		return err
	}
	for _, reference := range smallTableReferences {
		if err := schema.EnsureReference(db, reference.Reference, reference.onDelete); err != nil {
			return fmt.Errorf("link %s.%s: %w", reference.Table, reference.Column, err)
		}
	}
	return nil
}

// createMissingCatalogs keeps catalog items whose catalog does not exist.
func createMissingCatalogs(db *gorm.DB) error {
	return db.Exec(`
		INSERT INTO catalogs (org_id, name, spec, labels, annotations, generation, resource_version, created_at, updated_at)
		SELECT DISTINCT i.org_id, i.catalog_name, '{}'::jsonb, '{}'::jsonb, '{}'::jsonb, 1, 1, NOW(), NOW()
		FROM catalog_items i
		WHERE NOT EXISTS (SELECT 1 FROM catalogs c WHERE c.org_id = i.org_id AND c.name = i.catalog_name)`).Error
}
