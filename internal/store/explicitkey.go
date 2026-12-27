package store

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/flightctl/flightctl/internal/store/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrImplicitKey reports a statement on a resource table without an explicit condition.
var ErrImplicitKey = errors.New("resource statement has no explicit condition")

// RegisterExplicitKeyGuard makes reads, updates, and deletions on resource
// tables fail if they have no explicit condition. GORM ignores the fields of a
// model that are not part of its primary key, so a statement that relies on
// them could affect the rows of any organization. Lists and counts of a whole
// table are allowed.
func RegisterExplicitKeyGuard(db *gorm.DB) error {
	const name = "explicitKeyGuard"
	return errors.Join(
		db.Callback().Query().Before("*").Register(name, func(tx *gorm.DB) {
			requireExplicitKey(tx, tx.Statement.RaiseErrorOnNotFound)
		}),
		db.Callback().Row().Before("*").Register(name, func(tx *gorm.DB) { requireExplicitKey(tx, false) }),
		db.Callback().Update().Before("*").Register(name, func(tx *gorm.DB) {
			if !updatesOnlyRelation(tx.Statement) {
				requireExplicitKey(tx, true)
			}
		}),
		db.Callback().Delete().Before("*").Register(name, func(tx *gorm.DB) { requireExplicitKey(tx, true) }),
	)
}

func requireExplicitKey(tx *gorm.DB, needsCondition bool) {
	stmt := tx.Statement
	if stmt.SQL.Len() > 0 || stmt.Schema == nil || !isResourceModel(stmt.Schema.ModelType) || hasExplicitCondition(stmt) {
		return
	}
	if needsCondition || carriesOrganization(stmt) {
		_ = tx.AddError(fmt.Errorf("%w: table %s", ErrImplicitKey, stmt.Table))
	}
}

func isResourceModel(modelType reflect.Type) bool {
	switch reflect.New(modelType).Interface().(type) {
	case model.ResourceInterface, *model.CatalogItem:
		return true
	default:
		return false
	}
}

func hasExplicitCondition(stmt *gorm.Statement) bool {
	where, ok := stmt.Clauses["WHERE"].Expression.(clause.Where)
	return ok && len(where.Exprs) > 0
}

// updatesOnlyRelation reports whether an update saves an association, which
// changes no column of the resource itself.
func updatesOnlyRelation(stmt *gorm.Statement) bool {
	if stmt.Schema == nil || len(stmt.Selects) == 0 || stmt.Schema.Relationships.Relations[stmt.Selects[0]] == nil {
		return false
	}
	for _, name := range stmt.Selects[1:] {
		if field := stmt.Schema.LookUpField(name); name == "*" || field != nil && field.DBName != "" {
			return false
		}
	}
	return true
}

func carriesOrganization(stmt *gorm.Statement) bool {
	field := stmt.Schema.LookUpField("org_id")
	if field == nil || stmt.ReflectValue.Kind() != reflect.Struct || stmt.ReflectValue.Type() != stmt.Schema.ModelType {
		return false
	}
	_, isZero := field.ValueOf(stmt.Context, stmt.ReflectValue)
	return !isZero
}
