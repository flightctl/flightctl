package migration

import "github.com/flightctl/flightctl/internal/store/schema"

// The table is small, but certificate signing requests get their UIDs only in
// the second step.
var enrollmentApprovalPolicies = largeTable{
	name:       "enrollment_approval_policies",
	references: []schema.Reference{policyCertificate},
	change: func(change *schema.Change) error {
		if err := change.FillReference(policyCertificate); err != nil {
			return err
		}
		return change.EnsureIndex(indexOf(policyCertificate))
	},
}

// The foreign key from certificate_name also keeps the object of certificate_uid.
var policyCertificate = schema.Reference{
	Table: "enrollment_approval_policies", Column: "certificate_uid", NameColumn: "certificate_name",
	Targets: []schema.Target{{Table: "certificate_signing_requests", Name: schema.NameIn("certificate_name")}},
}
