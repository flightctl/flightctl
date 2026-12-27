package migration

import (
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/device"
	"github.com/flightctl/flightctl/internal/store/schema"
	"gorm.io/gorm"
)

var devices = largeTable{
	name:       "devices",
	names:      &schema.Index{Name: "idx_devices_org_name_uq", Table: "devices", Columns: []string{"org_id", "name"}, Unique: true},
	references: append([]schema.Reference{deviceOwner}, deviceNameReferences...),
	keys:       []schema.ForeignKey{deviceOwnerKey},
	change:     identifyDevices,
}

var (
	deviceOwner    = ownerReference("devices", domain.FleetKind, "fleets")
	deviceOwnerKey = schema.ForeignKey{Name: "fk_devices_owner", Table: "devices", Column: "owner_uid", Parent: "fleets", OnDelete: schema.SetNull}
)

// deviceNameReferences are the references that the previous version writes by
// name. Triggers of devices write the rows of the other two tables.
var deviceNameReferences = []schema.Reference{
	deviceReference("device_repos", "device_org_id", "device_name"),
	deviceReference("device_endpoints", "org_id", "device_name"),
	deviceReference("device_endpoint_discoveries", "org_id", "device_name"),
	deviceReference("updater_policy_targets", "org_id", "device_name"),
}

func deviceReference(table, orgColumn, nameColumn string) schema.Reference {
	return schema.Reference{
		Table: table, Column: "device_uid", NameColumn: nameColumn, OrgColumn: orgColumn, Required: true,
		Targets: []schema.Target{{Table: "devices", Name: schema.NameIn(nameColumn)}},
	}
}

// identifyDevices makes the UID the primary key of devices, and links the rows
// of a device by it.
func identifyDevices(change *schema.Change) error {
	if err := change.FillIdentity("devices"); err != nil {
		return err
	}
	if err := change.RequireValue("devices", "uid"); err != nil {
		return err
	}
	if err := linkToOwner(change); err != nil {
		return err
	}
	identified, err := schema.HasPrimaryKey(change.DB(), "devices", "uid")
	if err != nil {
		return err
	}
	if !identified {
		if err := change.EnsureIndex(schema.Index{Name: "devices_uid_uq", Table: "devices", Columns: []string{"uid"}, Unique: true}); err != nil {
			return err
		}
	}

	references := append([]schema.Reference{
		deviceReference("device_labels", "org_id", "device_name"),
		deviceReference("device_timestamps", "org_id", "name"),
	}, deviceNameReferences...)
	for _, reference := range references {
		if err := linkToDevice(change, reference); err != nil {
			return err
		}
	}
	for _, reference := range deviceNameReferences {
		if err := change.EnsureIndex(schema.Index{Name: "idx_" + reference.Table + "_device_uid", Table: reference.Table, Columns: []string{"device_uid"}}); err != nil {
			return err
		}
	}
	if err := change.EnsureIndex(schema.Index{Name: "idx_device_labels_label_sync_mapping_id", Table: "device_labels", Columns: []string{"label_sync_mapping_id"}, Where: "label_sync_mapping_id IS NOT NULL"}); err != nil {
		return err
	}
	if err := change.EnsureForeignKey(schema.ForeignKey{Name: "fk_device_labels_label_sync_mapping", Table: "device_labels", Column: "label_sync_mapping_id", Parent: "label_sync_mappings", ParentColumn: "id", OnDelete: schema.Refuse}); err != nil {
		return err
	}
	if identified {
		return nil
	}

	if err := change.EnsureIndex(schema.Index{Name: "device_labels_device_uid_label_key_uq", Table: "device_labels", Columns: []string{"device_uid", "label_key"}, Unique: true}); err != nil {
		return err
	}
	if err := change.EnsureIndex(schema.Index{Name: "device_timestamps_device_uid_uq", Table: "device_timestamps", Columns: []string{"device_uid"}, Unique: true}); err != nil {
		return err
	}
	tables := []string{"devices"}
	for _, reference := range references {
		tables = append(tables, reference.Table)
	}
	return change.WithLockedTables(append(tables, "label_sync_mappings"), replaceDeviceKeys)
}

func linkToOwner(change *schema.Change) error {
	if err := change.EnsureIndex(schema.Index{Name: "idx_devices_owner_uid", Table: "devices", Columns: []string{"owner_uid"}}); err != nil {
		return err
	}
	if err := change.EnsureForeignKey(deviceOwnerKey); err != nil {
		return err
	}
	return change.FillReference(deviceOwner)
}

func linkToDevice(change *schema.Change, reference schema.Reference) error {
	if err := change.FillReference(reference); err != nil {
		return err
	}
	if err := change.RequireValue(reference.Table, reference.Column); err != nil {
		return err
	}
	return change.EnsureForeignKey(schema.ForeignKey{Name: "fk_" + reference.Table + "_device_uid", Table: reference.Table, Column: reference.Column, Parent: "devices", OnDelete: schema.Cascade})
}

func replaceDeviceKeys(tx *gorm.DB) error {
	if err := schema.IdentifyByUID(tx, "devices", "uid", "idx_devices_org_name"); err != nil {
		return err
	}
	if err := schema.ReplacePrimaryKey(tx, "device_labels", "device_labels_device_uid_label_key_uq", "device_uid", "label_key"); err != nil {
		return err
	}
	if err := schema.ReplacePrimaryKey(tx, "device_timestamps", "device_timestamps_device_uid_uq", "device_uid"); err != nil {
		return err
	}
	for _, statement := range []string{
		"ALTER TABLE device_labels DROP CONSTRAINT IF EXISTS device_labels_label_sync_mapping_fk",
		"DROP INDEX IF EXISTS device_labels_label_sync_mapping_idx",
		"DROP INDEX IF EXISTS label_sync_mappings_org_id_id_uq",
	} {
		if err := tx.Exec(statement).Error; err != nil {
			return err
		}
	}
	for _, reference := range deviceNameReferences {
		if err := schema.EnsureReferenceTrigger(tx, reference); err != nil {
			return err
		}
	}
	return device.EnsureLabelsTrigger(tx)
}
