package db

import (
	"database/sql"
	"strings"

	"slices"

	"github.com/rs/zerolog/log"

	"github.com/pkg/errors"
)

// Table holds the table definition with all fields, indexes and triggers
type Table struct {
	Schema string
	Name   string
	Fields []Field
	//Indexes     map[string]Index
	Constraints []*Constraint

	// UniqueKeys holds every set of columns that has to stay unique, primary
	// key included. Filling two of those columns from two different parents
	// has to respect the whole key, not each column on its own.
	UniqueKeys [][]string

	// holdsRootsOf is set on the copy a self-referencing table is split into,
	// the one inserting the rows pointing at nothing.
	holdsRootsOf bool
}

type Field struct {
	ColumnName             string
	IsNullable             bool
	DataType               string
	CharacterMaximumLength sql.NullInt64
	NumericPrecision       sql.NullInt64
	NumericScale           sql.NullInt64
	AutoIncrement          bool
	ColumnKey              string
	SetEnumVals            []string
	HasDefaultValue        bool
	// DefaultIsSequence is set when the default draws from a sequence, a
	// serial column on postgres: every row it fills gets a value of its own.
	DefaultIsSequence bool
	Skip              bool
	IsGenerated       bool
}

func isSupportedType(fieldType string) bool {
	supportedTypes := map[string]bool{
		"tinyint":    true,
		"smallint":   true,
		"mediumint":  true,
		"int":        true,
		"integer":    true,
		"bigint":     true,
		"float":      true,
		"decimal":    true,
		"double":     true,
		"char":       true,
		"varchar":    true,
		"date":       true,
		"datetime":   true,
		"timestamp":  true,
		"time":       true,
		"year":       true,
		"tinyblob":   true,
		"tinytext":   true,
		"blob":       true,
		"text":       true,
		"mediumblob": true,
		"mediumtext": true,
		"longblob":   true,
		"longtext":   true,
		"binary":     true,
		"varbinary":  true,
		"enum":       true,
		"set":        true,
		"uuid":       true,
		"bool":       true,
		"boolean":    true,
		"json":       true,
		"jsonb":      true,
	}
	_, ok := supportedTypes[fieldType]
	return ok
}

var loadedTableCache = map[string]*Table{}

func LoadTable(database, tablename string) (*Table, error) {
	if table, ok := loadedTableCache[database+"."+tablename]; ok {
		return table, nil
	}

	var err error
	table := &Table{}
	engine.SetTableMetadata(table, database, tablename)

	table.Fields, err = GetFields(table.Schema, table.Name)
	if err != nil {
		return nil, errors.Wrapf(err, "LoadTable %s.%s", database, tablename)
	}

	table.Constraints, err = GetConstraints(table.Schema, table.Name)
	if err != nil {
		return nil, errors.Wrapf(err, "LoadTable %s.%s", database, tablename)
	}

	table.UniqueKeys, err = GetUniqueKeys(table.Schema, table.Name)
	if err != nil {
		return nil, errors.Wrapf(err, "LoadTable %s.%s", database, tablename)
	}

	loadedTableCache[table.FullName()] = table

	for constraintIdx := range table.Constraints {
		table.Constraints[constraintIdx].TableName = table.Name
		table.Constraints[constraintIdx].populateFields(table)
		err = table.Constraints[constraintIdx].loadReferencedTable()
		if err != nil {
			return nil, errors.Wrapf(err, "LoadTable %s.%s", database, tablename)
		}
	}

	log.Debug().Strs("fields", table.FieldNames()).Int("lenConstraints", len(table.Constraints)).Str("tablename", table.Name).Str("table schema", table.Schema).Msg("loaded table")
	return table, nil
}

// LoadTableColumns reads a table's columns and nothing else.
//
// LoadTable also walks the foreign keys, which loads every parent in the
// closure and fails when one of them cannot be read. A caller that only wants
// to know what columns a table holds -- reading back what a run generated,
// say -- has no use for that, and no reason to be stopped by it.
func LoadTableColumns(database, tablename string) (*Table, error) {
	table := &Table{}
	engine.SetTableMetadata(table, database, tablename)

	var err error
	table.Fields, err = GetFields(table.Schema, table.Name)
	if err != nil {
		return nil, errors.Wrapf(err, "LoadTableColumns %s.%s", database, tablename)
	}
	return table, nil
}

// FieldNames returns an string array with the table's field names
func (t *Table) FieldNames() []string {
	fields := []string{}
	for _, field := range t.Fields {
		fields = append(fields, field.ColumnName)
	}
	return fields
}

func (t *Table) FieldByName(name string) *Field {
	for _, field := range t.Fields {
		if strings.ToLower(field.ColumnName) == strings.ToLower(name) {
			return &field
		}
	}
	return nil
}

func (t *Table) FullName() string {
	return t.Schema + "." + t.Name
}

// only needed for pg, but mysql does not mind
// you can't "insert into sometable () values ()" in pg, it will require at least
// insert into sometable (id) values (default)
func (t *Table) FieldsToInsertAsDefault() []Field {
	fields := []Field{}

	// let's skip this when possible
	if len(t.FieldsToGenerate())+len(t.ConstraintsToSample()) != 0 {
		return fields
	}

	for _, field := range t.Fields {
		if (!field.IsNullable && field.ColumnKey == "PRI" && field.AutoIncrement) || field.IsGenerated {
			fields = append(fields, field)
		}
	}
	return fields
}

func (t *Table) FieldsToGenerate() []Field {
	fields := []Field{}

	for _, field := range t.Fields {
		if field.Skip {
			continue
		}
		if !isSupportedType(field.DataType) {
			continue
		}
		if !field.IsNullable && field.ColumnKey == "PRI" && field.AutoIncrement {
			continue
		}
		if field.IsGenerated {
			continue
		}
		if t.IsFieldInAnyConstraints(field) {
			continue
		}

		fields = append(fields, field)
	}
	return fields
}

// FieldsUnsupported returns the fields this run cannot fill because no
// generator knows their type. They are left out of the INSERT entirely, so the
// engine gives them their default, which is NULL when they have none.
//
// It is the complement of FieldsToGenerate: a column left out for any other
// reason is left out on purpose, and a foreign key column is sampled from its
// parent rather than generated, so its type does not have to be one this list
// knows.
func (t *Table) FieldsUnsupported() []Field {
	fields := []Field{}

	for _, field := range t.Fields {
		if field.Skip || field.IsGenerated || isSupportedType(field.DataType) {
			continue
		}
		if !field.IsNullable && field.ColumnKey == "PRI" && field.AutoIncrement {
			continue
		}
		if t.IsFieldInAnyConstraints(field) {
			continue
		}

		fields = append(fields, field)
	}
	return fields
}

// ConstraintsSharingAUniqueKey returns the foreign keys that between them
// cover one of the table's unique keys, when it takes more than one of them to.
//
// This is the shape that collides. A two-column primary key whose columns come
// from two different parents is filled by two samplers that know nothing of
// each other: each one walks its own parent, each one is perfectly well
// behaved on its own column, and the pair they produce repeats as soon as the
// shorter walk comes round again. Uniqueness has to hold over the whole key,
// so the columns of that key have to be filled together.
//
// A key covered by a single foreign key is left alone: one sampler already
// sees the whole key, so nothing has to be coordinated.
func (t *Table) ConstraintsSharingAUniqueKey(candidates Constraints) (Constraints, []string) {
	for _, key := range t.UniqueKeys {
		covering := Constraints{}
		for _, column := range key {
			constraint := candidates.holding(column)
			if constraint == nil {
				covering = nil
				break
			}
			if !slices.Contains(covering, constraint) {
				covering = append(covering, constraint)
			}
		}
		if len(covering) > 1 {
			return covering, key
		}
	}
	return nil, nil
}

// holding returns the constraint filling this column, if one of them does.
func (cs Constraints) holding(column string) *Constraint {
	for _, constraint := range cs {
		if slices.ContainsFunc(constraint.ColumnsName, func(c string) bool { return strings.EqualFold(c, column) }) {
			return constraint
		}
	}
	return nil
}

func (t *Table) IsFieldInAnyConstraints(field Field) bool {
	for _, constraint := range t.Constraints {
		if slices.ContainsFunc(constraint.ColumnsName, func(s string) bool { return strings.ToLower(s) == strings.ToLower(field.ColumnName) }) {
			return true
		}
	}
	return false
}

// currently not checking for any field required for 2 constraints at the same time
// should not happen since it does not make sense for FKs
func (t *Table) ConstraintsToSample() Constraints {
	cs := []*Constraint{}
CONSTRAINTS:
	for _, constraint := range t.Constraints {
		for _, field := range constraint.Fields {
			// if only 1 field is needed, all fields from this constraint will be needed too
			if !field.Skip {
				cs = append(cs, constraint)
				continue CONSTRAINTS
			}
		}
	}
	return cs
}

func (t *Table) FlagConstraintThatArePartsOfThisRun(tables []*Table) {
	for _, constraint := range t.Constraints {
		if slices.ContainsFunc(tables, func(t2 *Table) bool {
			return strings.ToLower(t2.Name) == strings.ToLower(constraint.ReferencedTableName)
		}) {
			constraint.willBeInsertedDuringThisRun = true
		}
		log.Debug().Bool("willBeInsertedDuringThisRun", constraint.willBeInsertedDuringThisRun).Str("constraint", constraint.ConstraintName).Str("tablename", t.Name).Str("table schema", t.Schema).Str("func", "FlagConstraintThatArePartsOfThisRun").Msg("will constraint be resolved during this run")
	}
}

func (t *Table) SkipBasedOnIdentifiers(identifiers map[string]struct{}) {
	log.Debug().Interface("identifiers", identifiers).Str("tablename", t.Name).Str("table schema", t.Schema).Str("func", "skipBasedOnIdentifiers").Msg("init")
	if len(identifiers) == 0 {
		return
	}
	for i, field := range t.Fields {
		_, ok := identifiers[field.ColumnName]
		skippeable := t.skippeable(field)
		log.Debug().Str("field", field.ColumnName).Str("tablename", t.Name).Str("table schema", t.Schema).Str("func", "skipBasedOnIdentifiers").Bool("fieldSkippeable", skippeable).Bool("foundInIdentifiers", ok).Bool("will be skipped", !ok && skippeable).Msg("will field be skipped")
		if !ok && skippeable {
			field.Skip = true
			t.Fields[i] = field
			continue
		}
	}
}

// are all dependencies/referenced tables present in this list of tables
func (t *Table) AreAllDependenciesContained(tables []*Table) bool {
	for _, constraint := range t.Constraints {
		// if some tables won't be part of this run, we should not wait for this dependencies to be "loaded" already in the table running order
		if !constraint.willBeInsertedDuringThisRun {
			continue
		}
		if !slices.ContainsFunc(tables, func(t2 *Table) bool {
			if !strings.EqualFold(t2.Name, constraint.ReferencedTableName) {
				return false
			}
			// The copy holding a self-referencing table's roots bears its
			// name, but it only stands for it to the table itself. Anything
			// else pointing at the table waits for every level of it, or it
			// only ever gets to see the roots.
			return !t2.holdsRootsOf || constraint.IsSelfReferencing()
		}) {
			return false
		}
	}
	return true
}

func (t *Table) HasAnyConstraintLoop() bool {
	for _, c := range t.Constraints {
		if c.IsLooping() {
			return true
		}
	}
	return false
}

// IdentifyAndResolveSelfReferencingConstraintLoop breaks the loop a table
// pointing at itself makes, by handing its self-referencing keys a copy of the
// table to point at instead. The copy leaves the columns of those keys out, so
// it can be inserted first, and the table then samples them from it.
//
// Every self-referencing key of the table shares that one copy: resolving only
// one of them would leave the others pointing back at the table, which is the
// loop again.
func (t *Table) IdentifyAndResolveSelfReferencingConstraintLoop() (*Table, error) {
	selfReferencing := Constraints{}
	for _, c := range t.Constraints {
		if !c.IsSelfReferencing() {
			continue
		}
		for _, field := range c.Fields {
			if !field.IsNullable {
				return nil, errors.Errorf("table %s is self referencing and one of fields (%s) is non-nullable. Consider dropping the foreign key named %s", t.Name, field.ColumnName, c.ConstraintName)
			}
		}
		selfReferencing = append(selfReferencing, c)
	}
	if len(selfReferencing) == 0 {
		return nil, nil
	}

	copiedTable := *t
	copiedTable.holdsRootsOf = true

	columns := selfReferencing.ColumnsName()
	copiedTable.Fields = slices.Clone(t.Fields)
	for fidx, field := range copiedTable.Fields {
		if !slices.ContainsFunc(columns, func(s string) bool { return strings.EqualFold(s, field.ColumnName) }) {
			continue
		}
		field.Skip = true
		copiedTable.Fields[fidx] = field
	}

	copiedTable.Constraints = slices.DeleteFunc(slices.Clone(t.Constraints), func(c *Constraint) bool {
		return c.IsSelfReferencing()
	})
	for _, c := range selfReferencing {
		c.ReferencedTable = &copiedTable
	}
	log.Debug().Str("table", t.Name).Interface("base table constraints", t.Constraints).Interface("copied table constraints", copiedTable.Constraints).Int("constraintLen", len(t.Constraints)).Int("copiedConstraintLen", len(copiedTable.Constraints)).Interface("base table fields", t.Fields).Interface("copied table fields", copiedTable.Fields).Msg("table has a self-referencing foreign key. Cloning table")
	return &copiedTable, nil
}

// skippeable tells whether a column can be left out of the INSERT, for the
// engine to fill with its default.
//
// A column of a unique key cannot when it has a default: every row would get
// that same default, and the second insert would be rejected as a duplicate.
// A sequence is the exception, it hands each row a value of its own. Without
// a default the column gets NULL, which a unique key lets repeat.
func (t *Table) skippeable(f Field) bool {
	if !f.IsNullable && !f.HasDefaultValue {
		return false
	}
	if f.HasDefaultValue && !f.DefaultIsSequence && t.IsInAUniqueKey(f) {
		return false
	}
	return true
}

// IsInAUniqueKey tells whether the column is part of a unique key, primary key
// included.
func (t *Table) IsInAUniqueKey(f Field) bool {
	for _, key := range t.UniqueKeys {
		if slices.ContainsFunc(key, func(s string) bool { return strings.EqualFold(s, f.ColumnName) }) {
			return true
		}
	}
	return false
}
