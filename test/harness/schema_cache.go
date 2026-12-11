package harness

import (
	"fmt"

	"github.com/flightctl/flightctl/internal/store/model"
	"gorm.io/gorm"
)

// Parsing a model into GORM's schema cache is only safe against a concurrent
// parse of the *same* model: the cached schema carries a channel that every
// cache hit waits on before returning it. Resolving an association does not
// go through that path. It reads the related model straight out of the cache
// and uses it whether or not the goroutine that put it there has finished
// filling it in, so one goroutine can read a related schema's fields while
// another is still writing them.
//
// The integration harness is exactly the shape that provokes it. The test
// database is cloned from an already-migrated template and the handle opened
// over it is new, so its cache starts empty; migrations ran in another
// process and cannot have warmed it. That one handle is then shared by the
// stores, the API servers and the worker, any of which may be the first to
// parse a model. Two of them first parsing two models that point at each
// other race on the schema they share.
//
// Parsing every model that takes part in an association once, on this
// goroutine, before the handle goes anywhere, removes the race rather than
// narrowing the window: afterwards every schema an association can resolve to
// is already complete, a parse that finds one in the cache returns it without
// re-running any of the work, and the servers run at full concurrency against
// metadata nobody writes to again.
//
// This is a property of the test harness, not of the product. The deployed
// API server and worker are separate processes with separate caches, and
// nothing here changes how either of them starts.

// associatedModels is every model that owns an association or is the target
// of one. Those are the only schemas a concurrent parse can observe while
// they are still being written: a model with no associations neither resolves
// another schema nor is resolved by one, and its own parse is already
// serialized by the cache.
//
// Order does not matter. Parsing a model parses whatever it points at, so the
// list only has to be complete, and the related models below are reached
// either directly or as part of one of these.
var associatedModels = []any{
	// The mutual many-to-many relationships the observed failure ran into,
	// and the join tables they build between them.
	&model.Device{},
	&model.Repository{},
	&model.Fleet{},

	// Reached from the models above, and listed in their own right so the
	// list stays complete if a relationship is ever dropped.
	&model.DeviceTimestamp{},
	&model.DeviceLabel{},
	&model.Organization{},

	// Every remaining model that embeds Resource, which carries the
	// organization association, plus the one that declares its own.
	&model.AuthProvider{},
	&model.Catalog{},
	&model.CertificateSigningRequest{},
	&model.EnrollmentApprovalPolicy{},
	&model.EnrollmentHookPolicy{},
	&model.EnrollmentRequest{},
	&model.Event{},
	&model.LabelSyncMapping{},
	&model.ResourceSync{},
	&model.TemplateVersion{},
}

// warmSchemaCache parses every associated model into db's schema cache.
//
// It reads metadata only: Statement.Parse resolves struct tags against the
// handle's own cache and naming strategy and issues no statement, so this
// touches neither the connection nor the data.
func warmSchemaCache(db *gorm.DB) error {
	for _, m := range associatedModels {
		stmt := &gorm.Statement{DB: db}
		if err := stmt.Parse(m); err != nil {
			return fmt.Errorf("parsing %T: %w", m, err)
		}
	}
	return nil
}
