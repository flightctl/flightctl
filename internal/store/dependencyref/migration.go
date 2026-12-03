package dependencyref

import (
	"fmt"

	"github.com/flightctl/flightctl/internal/store/model"
	"gorm.io/gorm"
)

func migrateOCIAssociationCleanup(tx *gorm.DB) error {
	return tx.Exec(fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION delete_oci_repository_associations() RETURNS trigger AS $$
		BEGIN
			CASE TG_TABLE_NAME
			WHEN 'devices' THEN
				DELETE FROM dependency_refs WHERE org_id = OLD.org_id AND ref_type = '%[1]s' AND device_name = OLD.name;
			WHEN 'fleets' THEN
				DELETE FROM dependency_refs WHERE org_id = OLD.org_id AND ref_type = '%[1]s' AND fleet_name = OLD.name;
			WHEN 'organizations' THEN
				DELETE FROM dependency_refs WHERE org_id = OLD.id AND ref_type = '%[1]s';
			END CASE;
			RETURN NULL;
		END;
		$$ LANGUAGE plpgsql;

		DROP TRIGGER IF EXISTS delete_oci_repository_associations ON devices;
		CREATE TRIGGER delete_oci_repository_associations AFTER DELETE ON devices
			FOR EACH ROW EXECUTE FUNCTION delete_oci_repository_associations();
		DROP TRIGGER IF EXISTS delete_oci_repository_associations ON fleets;
		CREATE TRIGGER delete_oci_repository_associations AFTER DELETE ON fleets
			FOR EACH ROW EXECUTE FUNCTION delete_oci_repository_associations();
		DROP TRIGGER IF EXISTS delete_oci_repository_associations ON organizations;
		CREATE TRIGGER delete_oci_repository_associations AFTER DELETE ON organizations
			FOR EACH ROW EXECUTE FUNCTION delete_oci_repository_associations();
	`, model.DependencyRefTypeOCIRepository)).Error
}
