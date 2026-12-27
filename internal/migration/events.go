package migration

import "github.com/flightctl/flightctl/internal/store/schema"

// Existing events get no UID: their object may have been replaced since.
var events = largeTable{
	name: "events",
	change: func(change *schema.Change) error {
		return change.EnsureIndex(schema.Index{
			Name: "idx_events_involved_object_uid", Table: "events", Columns: []string{"involved_object_uid"},
		})
	},
}
