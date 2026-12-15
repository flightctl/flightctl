package dependencyref

import (
	"fmt"

	"github.com/flightctl/flightctl/internal/store/model"
	"gorm.io/gorm"
)

func migrateOCIEndpointRefs(tx *gorm.DB) error {
	if err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_dependency_refs_endpoint
		ON dependency_refs (org_id, ref_type, resource_key)`).Error; err != nil {
		return fmt.Errorf("create OCI endpoint reference index: %w", err)
	}
	if err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_dependency_refs_device_type
		ON dependency_refs (org_id, device_name, ref_type)`).Error; err != nil {
		return fmt.Errorf("create dependency reference device index: %w", err)
	}
	return tx.Exec(fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION delete_oci_endpoint_refs() RETURNS trigger AS $$
		BEGIN
			CASE TG_TABLE_NAME
			WHEN 'devices' THEN
				DELETE FROM dependency_refs WHERE org_id = OLD.org_id AND ref_type = '%[1]s' AND device_name = OLD.name;
			WHEN 'organizations' THEN
				DELETE FROM dependency_refs WHERE org_id = OLD.id AND ref_type = '%[1]s';
			END CASE;
			RETURN NULL;
		END;
		$$ LANGUAGE plpgsql;

		CREATE OR REPLACE TRIGGER delete_oci_endpoint_refs AFTER DELETE ON devices
			FOR EACH ROW EXECUTE FUNCTION delete_oci_endpoint_refs();
		CREATE OR REPLACE TRIGGER delete_oci_endpoint_refs AFTER DELETE ON organizations
			FOR EACH ROW EXECUTE FUNCTION delete_oci_endpoint_refs();
	`, model.DependencyRefTypeOCIEndpoint)).Error
}
