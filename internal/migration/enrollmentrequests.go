package migration

import (
	"github.com/flightctl/flightctl/internal/store/schema"
	"gorm.io/gorm"
)

var enrollmentRequests = largeTable{
	name:       "enrollment_requests",
	names:      &schema.Index{Name: "idx_enrollment_requests_org_name_uq", Table: "enrollment_requests", Columns: []string{"org_id", "name"}, Unique: true},
	references: []schema.Reference{enrollmentRequestCertificate, enrollmentRequestPolicy},
	change:     identifyEnrollmentRequests,
}

// These references have no foreign key: a request keeps the UID of a deleted object.
var (
	enrollmentRequestCertificate = schema.Reference{
		Table: "enrollment_requests", Column: "enrollment_certificate_uid", NameColumn: "status",
		Targets: []schema.Target{{Table: "certificate_signing_requests", Name: schema.JSONField("status", "enrollmentCertificateName")}},
	}
	enrollmentRequestPolicy = schema.Reference{
		Table: "enrollment_requests", Column: "enrollment_policy_uid", NameColumn: "status",
		Targets: []schema.Target{{Table: "enrollment_approval_policies", Name: schema.JSONField("status", "enrollmentPolicyName")}},
	}
)

func identifyEnrollmentRequests(change *schema.Change) error {
	if err := identifyByUID(change, []string{"enrollment_requests"}, func(tx *gorm.DB) error {
		return schema.IdentifyByUID(tx, "enrollment_requests", "uid", "idx_enrollment_requests_org_name")
	}); err != nil {
		return err
	}
	if err := change.FillReference(enrollmentRequestCertificate); err != nil {
		return err
	}
	if err := change.EnsureIndex(indexOf(enrollmentRequestCertificate)); err != nil {
		return err
	}
	if err := change.FillReference(enrollmentRequestPolicy); err != nil {
		return err
	}
	return change.EnsureIndex(indexOf(enrollmentRequestPolicy))
}
