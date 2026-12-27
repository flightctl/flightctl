package migration

import (
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/schema"
)

// These references have no foreign key: the rows stay when their object is deleted.
var (
	dependencyRefs = linkedTable(schema.Reference{
		Table: "dependency_refs", Column: "fleet_uid", NameColumn: "fleet_name",
		Targets: []schema.Target{{Table: "fleets", Name: schema.NameIn("fleet_name")}},
	})
	deltaPrepares = linkedTable(schema.Reference{
		Table: "delta_prepares", Column: "object_uid", NameColumn: "name",
		Targets: []schema.Target{
			{Table: "fleets", Name: schema.NameOfKind("kind", domain.FleetKind, "name")},
			{Table: "devices", Name: schema.NameOfKind("kind", domain.DeviceKind, "name")},
		},
	})
)

// linkedTable is a table that only gets the UID of a reference.
func linkedTable(reference schema.Reference) largeTable {
	return largeTable{
		name:       reference.Table,
		references: []schema.Reference{reference},
		change: func(change *schema.Change) error {
			if err := change.FillReference(reference); err != nil {
				return err
			}
			return change.EnsureIndex(indexOf(reference))
		},
	}
}

func indexOf(reference schema.Reference) schema.Index {
	return schema.Index{Name: "idx_" + reference.Table + "_" + reference.Column, Table: reference.Table, Columns: []string{reference.Column}}
}
