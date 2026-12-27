// Package schema changes keys, foreign keys, and reference triggers of
// PostgreSQL tables. Every function can run again after it has succeeded or was
// interrupted. Table, column, and constraint names go into the statements
// unquoted, so they must be constants.
package schema

import (
	"database/sql"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// TableIsEmpty reports whether table has no rows.
func TableIsEmpty(db *gorm.DB, table string) (bool, error) {
	var empty bool
	err := db.Raw("SELECT NOT EXISTS (SELECT 1 FROM " + table + ")").Scan(&empty).Error
	return empty, err
}

// AddIdentityColumn adds the column uid, which gets a random value in new rows.
// It stays empty in existing rows, so the table is not rewritten.
func AddIdentityColumn(db *gorm.DB, table string) error {
	if err := AddReferenceColumn(db, table, "uid"); err != nil {
		return err
	}
	return db.Exec("ALTER TABLE " + table + " ALTER COLUMN uid SET DEFAULT gen_random_uuid()").Error
}

// AddReferenceColumn adds an empty column for a UID.
func AddReferenceColumn(db *gorm.DB, table, column string) error {
	return db.Exec("ALTER TABLE " + table + " ADD COLUMN IF NOT EXISTS " + column + " uuid").Error
}

// Index describes a B-tree index.
type Index struct {
	Name    string
	Table   string
	Columns []string
	Unique  bool
	Where   string // condition of the rows in the index; all rows if empty
}

// EnsureIndex creates an index, and replaces an invalid one that an interrupted
// concurrent creation left behind. Concurrent creation does not work in a
// transaction.
func EnsureIndex(db *gorm.DB, index Index, concurrently bool) error {
	var invalid bool
	if err := db.Raw("SELECT EXISTS (SELECT 1 FROM pg_index WHERE indexrelid = to_regclass(?) AND NOT indisvalid)", index.Name).Scan(&invalid).Error; err != nil {
		return err
	}
	mode := ""
	if concurrently {
		mode = "CONCURRENTLY "
	}
	if invalid {
		if err := db.Exec("DROP INDEX " + mode + index.Name).Error; err != nil {
			return err
		}
	}
	unique := ""
	if index.Unique {
		unique = "UNIQUE "
	}
	where := ""
	if index.Where != "" {
		where = " WHERE " + index.Where
	}
	return db.Exec("CREATE " + unique + "INDEX " + mode + "IF NOT EXISTS " + index.Name +
		" ON " + index.Table + " (" + strings.Join(index.Columns, ", ") + ")" + where).Error
}

// ReplacePrimaryKey makes a finished unique index on columns the primary key of
// table. The key keeps its name. Foreign keys to the old key must be removed first.
func ReplacePrimaryKey(db *gorm.DB, table, index string, columns ...string) error {
	current, err := currentPrimaryKey(db, table)
	if err != nil || current.isOn(columns) {
		return err
	}
	name, drop := table+"_pkey", ""
	if current.Name.Valid {
		name = current.Name.String
		drop = "DROP CONSTRAINT " + name + ", "
	}
	return db.Exec("ALTER TABLE " + table + " " + drop + "ADD CONSTRAINT " + name + " PRIMARY KEY USING INDEX " + index).Error
}

// IdentifyByUID makes the UID in column the primary key of a table that other
// columns identified. It also removes the foreign keys to the old key, which the
// caller creates again, and the index oldIndex on the old columns, if not empty.
func IdentifyByUID(db *gorm.DB, table, column, oldIndex string) error {
	current, err := currentPrimaryKey(db, table)
	if err != nil || current.isOn([]string{column}) {
		return err
	}
	var dependents []struct{ Table, Name string }
	if err := db.Raw(`
		SELECT f.conrelid::regclass::text AS "table", f.conname AS name
		FROM pg_constraint f
		JOIN pg_constraint p ON p.conindid = f.conindid AND p.contype = 'p' AND p.conrelid = f.confrelid
		WHERE f.contype = 'f' AND f.confrelid = to_regclass(?)`, table).Scan(&dependents).Error; err != nil {
		return err
	}
	for _, key := range dependents {
		if err := db.Exec("ALTER TABLE " + key.Table + " DROP CONSTRAINT " + key.Name).Error; err != nil {
			return err
		}
	}
	index := Index{Name: table + "_" + column + "_uq", Table: table, Columns: []string{column}, Unique: true}
	if err := EnsureIndex(db, index, false); err != nil {
		return err
	}
	if err := ReplacePrimaryKey(db, table, index.Name, column); err != nil {
		return err
	}
	if oldIndex == "" {
		return nil
	}
	return db.Exec("DROP INDEX IF EXISTS " + oldIndex).Error
}

// HasPrimaryKey reports whether the primary key of table is on columns.
func HasPrimaryKey(db *gorm.DB, table string, columns ...string) (bool, error) {
	current, err := currentPrimaryKey(db, table)
	return current.isOn(columns), err
}

type primaryKey struct {
	Name    sql.NullString
	Columns string
}

func (k primaryKey) isOn(columns []string) bool {
	return k.Columns == strings.Join(columns, ",")
}

func currentPrimaryKey(db *gorm.DB, table string) (primaryKey, error) {
	var current primaryKey
	err := db.Raw(`
		SELECT c.conname AS name, string_agg(a.attname, ',' ORDER BY k.position) AS columns
		FROM pg_constraint c
		CROSS JOIN LATERAL unnest(c.conkey) WITH ORDINALITY AS k(attnum, position)
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
		WHERE c.conrelid = to_regclass(?) AND c.contype = 'p'
		GROUP BY c.conname`, table).Scan(&current).Error
	return current, err
}

// DeleteRule says what happens to a row when the row it refers to is deleted.
type DeleteRule string

const (
	SetNull DeleteRule = "SET NULL"
	Cascade DeleteRule = "CASCADE"
	Refuse  DeleteRule = "NO ACTION"
)

// ForeignKey refers from a column to the UID of a row in the parent table.
type ForeignKey struct {
	Name         string
	Table        string
	Column       string
	Parent       string
	ParentColumn string // uid if empty
	OnDelete     DeleteRule
	NotValid     bool // does not check existing rows
}

// EnsureForeignKey adds a foreign key. If it exists without validation, it
// checks the existing rows, unless NotValid is set.
func EnsureForeignKey(db *gorm.DB, key ForeignKey) error {
	var validated *bool
	if err := db.Raw("SELECT convalidated FROM pg_constraint WHERE conrelid = to_regclass(?) AND conname = ? AND contype = 'f'", key.Table, key.Name).Scan(&validated).Error; err != nil {
		return err
	}
	if validated == nil {
		notValid := ""
		if key.NotValid {
			notValid = " NOT VALID"
		}
		parentColumn := key.ParentColumn
		if parentColumn == "" {
			parentColumn = "uid"
		}
		return db.Exec("ALTER TABLE " + key.Table + " ADD CONSTRAINT " + key.Name + " FOREIGN KEY (" + key.Column + ") REFERENCES " + key.Parent +
			" (" + parentColumn + ") ON UPDATE CASCADE ON DELETE " + string(key.OnDelete) + notValid).Error
	}
	if !*validated && !key.NotValid {
		return db.Exec("ALTER TABLE " + key.Table + " VALIDATE CONSTRAINT " + key.Name).Error
	}
	return nil
}

// NameExpression returns an SQL expression for the name of an object that a row
// refers to. It is NULL if the row refers to no object. The argument is the
// name of the row in the statement.
type NameExpression func(row string) string

// NameIn is a name in a column.
func NameIn(column string) NameExpression {
	return func(row string) string { return row + "." + column }
}

// OwnerOfKind is the name in a column with the format "kind/name", if it has this kind.
func OwnerOfKind(column, kind string) NameExpression {
	return func(row string) string {
		return fmt.Sprintf("(CASE WHEN %[1]s.%[2]s LIKE '%[3]s/%%' THEN substr(%[1]s.%[2]s, %[4]d) END)", row, column, kind, len(kind)+2)
	}
}

// NameOfKind is the name in a column of rows whose other column contains this kind.
func NameOfKind(kindColumn, kind, column string) NameExpression {
	return func(row string) string {
		return fmt.Sprintf("(CASE WHEN %[1]s.%[2]s = '%[3]s' THEN %[1]s.%[4]s END)", row, kindColumn, kind, column)
	}
}

// JSONField is a name in a field of a JSON column.
func JSONField(column, field string) NameExpression {
	return func(row string) string { return "(" + row + "." + column + "->>'" + field + "')" }
}

// Target is a table with objects that a reference can mean.
type Target struct {
	Table string
	Name  NameExpression
}

// Reference is a UID column next to the name of the same object.
type Reference struct {
	Table      string
	Column     string // the UID
	NameColumn string // the column that contains the name
	OrgColumn  string // org_id if empty
	Targets    []Target
	Required   bool // a name without an object is refused
}

func (r Reference) orgColumn() string {
	if r.OrgColumn == "" {
		return "org_id"
	}
	return r.OrgColumn
}

// EnsureReferenceTrigger fills the UID of a reference when a statement sets only
// the name. It finds the object in the organization of the row.
func EnsureReferenceTrigger(db *gorm.DB, reference Reference) error {
	var changed []string
	var lookups strings.Builder
	for _, target := range reference.Targets {
		changed = append(changed, target.Name("NEW")+" IS DISTINCT FROM "+target.Name("OLD"))
		fmt.Fprintf(&lookups, `
			IF %[1]s IS NOT NULL THEN
				SELECT o.uid INTO NEW.%[2]s FROM %[3]s o WHERE o.org_id = NEW.%[4]s AND o.name = %[1]s FOR KEY SHARE;`,
			target.Name("NEW"), reference.Column, target.Table, reference.orgColumn())
		if reference.Required {
			fmt.Fprintf(&lookups, `
				IF NEW.%[1]s IS NULL THEN
					RAISE foreign_key_violation USING MESSAGE = '%[2]s.%[1]s refers to an object that does not exist in %[3]s';
				END IF;`, reference.Column, reference.Table, target.Table)
		}
		lookups.WriteString(`
			END IF;`)
	}
	name := "set_" + reference.Table + "_" + reference.Column
	return db.Exec(fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION %[1]s() RETURNS trigger AS $$
		BEGIN
			IF TG_OP = 'INSERT' THEN
				IF NEW.%[2]s IS NOT NULL THEN
					RETURN NEW;
				END IF;
			ELSIF NEW.%[2]s IS DISTINCT FROM OLD.%[2]s OR NOT (%[3]s) THEN
				RETURN NEW;
			END IF;
			NEW.%[2]s := NULL;%[4]s
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;

		CREATE OR REPLACE TRIGGER %[1]s
		BEFORE INSERT OR UPDATE OF %[5]s ON %[6]s
		FOR EACH ROW EXECUTE FUNCTION %[1]s();`,
		name, reference.Column, strings.Join(changed, " OR "), lookups.String(), reference.NameColumn, reference.Table)).Error
}

// FillReference sets the UID in all rows that have a name but no UID, with one statement.
func FillReference(db *gorm.DB, reference Reference) error {
	for _, target := range reference.Targets {
		if err := db.Exec(fmt.Sprintf(`
			UPDATE %[1]s r SET %[2]s = o.uid FROM %[3]s o
			WHERE r.%[2]s IS NULL AND o.org_id = r.%[4]s AND o.name = %[5]s`,
			reference.Table, reference.Column, target.Table, reference.orgColumn(), target.Name("r"))).Error; err != nil {
			return err
		}
	}
	return nil
}

// EnsureReference fills the UID in the existing rows and adds the index, the
// foreign key, and the trigger for it. The reference must have one target, and
// its column must exist.
func EnsureReference(db *gorm.DB, reference Reference, onDelete DeleteRule) error {
	if err := FillReference(db, reference); err != nil {
		return err
	}
	if reference.Required {
		if err := db.Exec("ALTER TABLE " + reference.Table + " ALTER COLUMN " + reference.Column + " SET NOT NULL").Error; err != nil {
			return err
		}
	}
	suffix := reference.Table + "_" + reference.Column
	if err := EnsureIndex(db, Index{Name: "idx_" + suffix, Table: reference.Table, Columns: []string{reference.Column}}, false); err != nil {
		return err
	}
	key := ForeignKey{
		Name:     "fk_" + strings.TrimSuffix(suffix, "_uid"),
		Table:    reference.Table,
		Column:   reference.Column,
		Parent:   reference.Targets[0].Table,
		OnDelete: onDelete,
	}
	if err := EnsureForeignKey(db, key); err != nil {
		return err
	}
	return EnsureReferenceTrigger(db, reference)
}
