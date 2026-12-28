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
// tables fail if they have no explicit condition, or if their model has an
// organization or a name but no UID. GORM ignores the fields of a model that are
// not part of its primary key, so a statement that relies on them could affect
// the rows of any organization. Lists and counts of a whole table are allowed.
func RegisterExplicitKeyGuard(db *gorm.DB) error {
	const name = "explicitKeyGuard"
	return errors.Join(
		db.Callback().Query().Before("*").Register(name, func(tx *gorm.DB) {
			requireExplicitKey(tx, tx.Statement.RaiseErrorOnNotFound)
		}),
		db.Callback().Row().Before("*").Register(name, func(tx *gorm.DB) { requireExplicitKey(tx, false) }),
		db.Callback().Update().Before("*").Register(name, func(tx *gorm.DB) { requireExplicitKey(tx, true) }),
		db.Callback().Delete().Before("*").Register(name, func(tx *gorm.DB) { requireExplicitKey(tx, true) }),
	)
}

func requireExplicitKey(tx *gorm.DB, needsCondition bool) {
	stmt := tx.Statement
	if stmt.SQL.Len() > 0 || stmt.Schema == nil || !isResourceModel(stmt.Schema.ModelType) {
		return
	}
	implicit := !hasExplicitCondition(stmt) && (needsCondition || !isZeroInModel(stmt, "org_id"))
	if implicit || carriesNameWithoutUID(stmt) {
		// GORM records the error on tx.Error, so it still reaches the caller.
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

// carriesNameWithoutUID reports whether GORM would ignore the organization or
// the name in the model of the statement, because only the UID is the key.
func carriesNameWithoutUID(stmt *gorm.Statement) bool {
	key := stmt.Schema.PrioritizedPrimaryField
	if key == nil || key.DBName != "uid" || !isZeroInModel(stmt, "uid") {
		return false
	}
	return !isZeroInModel(stmt, "org_id") || !isZeroInModel(stmt, "name")
}

// isZeroInModel also returns true if the model of the statement is not a single
// row or has no such column.
func isZeroInModel(stmt *gorm.Statement, column string) bool {
	field := stmt.Schema.LookUpField(column)
	if field == nil {
		return true
	}
	// An update takes its key from the model, a read from the destination.
	for _, row := range []reflect.Value{reflect.Indirect(reflect.ValueOf(stmt.Model)), stmt.ReflectValue} {
		if row.Kind() != reflect.Struct || row.Type() != stmt.Schema.ModelType {
			continue
		}
		if _, isZero := field.ValueOf(stmt.Context, row); !isZero {
			return false
		}
	}
	return true
}
