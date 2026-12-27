package migration

import (
	"github.com/flightctl/flightctl/internal/domain"
	imagebuilderdomain "github.com/flightctl/flightctl/internal/imagebuilder_api/domain"
	"github.com/flightctl/flightctl/internal/store/enrollmentapprovalpolicy"
	"github.com/flightctl/flightctl/internal/store/schema"
	"gorm.io/gorm"
)

var certificateSigningRequests = largeTable{
	name:       "certificate_signing_requests",
	names:      &schema.Index{Name: "idx_certificate_signing_requests_org_name_uq", Table: "certificate_signing_requests", Columns: []string{"org_id", "name"}, Unique: true},
	references: []schema.Reference{certificateSigningRequestOwner},
	change:     identifyCertificateSigningRequests,
}

// certificateSigningRequestOwner has no foreign key, because the owner can be in one of two tables.
var certificateSigningRequestOwner = schema.Reference{
	Table: "certificate_signing_requests", Column: "owner_uid", NameColumn: "owner",
	Targets: []schema.Target{
		{Table: "devices", Name: schema.OwnerOfKind("owner", domain.DeviceKind)},
		{Table: "image_builds", Name: schema.OwnerOfKind("owner", string(imagebuilderdomain.ResourceKindImageBuild))},
	},
}

func identifyCertificateSigningRequests(change *schema.Change) error {
	tables := []string{"certificate_signing_requests", "enrollment_approval_policies"}
	if err := identifyByUID(change, tables, func(tx *gorm.DB) error {
		if err := schema.IdentifyByUID(tx, "certificate_signing_requests", "uid", "idx_certificate_signing_requests_org_name"); err != nil {
			return err
		}
		return enrollmentapprovalpolicy.EnsureCredentialForeignKey(tx)
	}); err != nil {
		return err
	}
	if err := change.FillReference(certificateSigningRequestOwner); err != nil {
		return err
	}
	return change.EnsureIndex(indexOf(certificateSigningRequestOwner))
}
