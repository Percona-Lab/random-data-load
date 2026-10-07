package db

import (
	"database/sql"
	"fmt"
	"math"
	"strings"

	"github.com/lib/pq"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
)

var postgresTypeMapping = map[string]string{
	"numeric":                     "decimal",
	"double precision":            "double",
	"real":                        "float",
	"character varying":           "varchar",
	"character":                   "char",
	"time with time zone":         "time",
	"time without time zone":      "time",
	"timestamp with time zone":    "timestamp",
	"timestamp without time zone": "timestamp",
}

type Postgres struct{}

func (_ Postgres) Connect(dbInfo Config) (*sql.DB, error) {
	if dbInfo.Port == 0 {
		dbInfo.Port = 5432
	}
	return sql.Open("postgres", fmt.Sprintf("user=%s dbname=%s password=%s sslmode=disable host=%s port=%d ", dbInfo.User, dbInfo.Database, dbInfo.Password, dbInfo.Host, dbInfo.Port))
}

func (postgres Postgres) GetFields(schema, tablename string) ([]Field, error) {
	query := `SELECT
		column_name, 
		is_nullable::boolean, 
		data_type, 
		coalesce(character_maximum_length, 2000),
		numeric_precision, 
		numeric_scale, 
		CASE WHEN is_identity='YES' THEN 'PRI' else '' END,
		CASE WHEN identity_generation='ALWAYS' THEN true else false END,
		column_default is not null,
		coalesce(column_default like 'nextval(%', false),
		CASE WHEN is_generated='ALWAYS' THEN true ELSE false END
	FROM information_schema.columns
	WHERE table_schema=$1 AND table_name=$2`

	rows, err := DB.Query(query, schema, tablename)
	if err != nil {
		return []Field{}, errors.Wrapf(err, "postgres.GetFields: query: %s, schema: %s, table: %s", query, schema, tablename)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return []Field{}, errors.Wrap(err, "Cannot get column names")
	}

	var found bool
	fields := []Field{}
	for rows.Next() {
		found = true
		var f Field

		var columnType string
		scanRecipients := postgres.makeScanRecipients(&f, &columnType, cols)
		err := rows.Scan(scanRecipients...)
		if err != nil {
			log.Error().Err(err).Msg("cannot get fields")
			continue
		}

		if replacment, ok := postgresTypeMapping[f.DataType]; ok {
			f.DataType = replacment
		}
		fields = append(fields, f)
	}
	if err = rows.Err(); err != nil {
		return []Field{}, err
	}
	if !found {
		return []Field{}, errors.Wrapf(ErrFieldsNotFound, "query: %s", query)
	}
	return fields, nil
}

func (_ Postgres) makeScanRecipients(f *Field, columnType *string, cols []string) []interface{} {
	fields := []interface{}{
		&f.ColumnName,
		&f.IsNullable,
		&f.DataType,
		&f.CharacterMaximumLength,
		//&f.CharacterOctetLength,
		&f.NumericPrecision,
		&f.NumericScale,
		//&columnType,
		&f.ColumnKey,
		&f.AutoIncrement,
		&f.HasDefaultValue,
		&f.DefaultIsSequence,
		&f.IsGenerated,
	}

	return fields
}

func (_ Postgres) GetConstraints(schema, tablename string) ([]*Constraint, error) {
	// information_schema cannot tell two foreign keys sharing a name apart:
	// their name only has to be unique within their own table, so every schema
	// holding a copy of that table, and even a sibling table in this one,
	// reports the same name. Joined on it, their columns pile up into a single
	// constraint listing each column once per namesake. pg_constraint holds
	// the columns of one key, paired up by position, and nothing else.
	query := `
SELECT con.conname,
	refnamespace.nspname as referenced_schema_name,
	refclass.relname as referenced_table_name,
	string_agg(refattribute.attname, ';' ORDER BY cols.ord) as referenced_column_names,
	string_agg(attribute.attname, ';' ORDER BY cols.ord) as column_names
FROM pg_catalog.pg_constraint con
JOIN pg_catalog.pg_class class
	ON class.oid = con.conrelid
JOIN pg_catalog.pg_namespace namespace
	ON namespace.oid = class.relnamespace
JOIN pg_catalog.pg_class refclass
	ON refclass.oid = con.confrelid
JOIN pg_catalog.pg_namespace refnamespace
	ON refnamespace.oid = refclass.relnamespace
CROSS JOIN LATERAL unnest(con.conkey, con.confkey) WITH ORDINALITY AS cols(attnum, refattnum, ord)
JOIN pg_catalog.pg_attribute attribute
	ON attribute.attrelid = con.conrelid
	AND attribute.attnum = cols.attnum
JOIN pg_catalog.pg_attribute refattribute
	ON refattribute.attrelid = con.confrelid
	AND refattribute.attnum = cols.refattnum
WHERE con.contype = 'f'
	AND namespace.nspname = $1
	AND class.relname = $2
GROUP BY con.oid, con.conname, refnamespace.nspname, refclass.relname
ORDER BY con.conname;
		`
	rows, err := DB.Query(query, schema, tablename)
	if err != nil {
		return nil, errors.Wrapf(err, "get constraints, query: %s, schema: %s, table: %s", query, schema, tablename)
	}
	defer rows.Close()

	constraints := []*Constraint{}

	for rows.Next() {
		var c Constraint
		var columnsNameAgg, refColumnsNameAgg string
		err := rows.Scan(&c.ConstraintName, &c.ReferencedTableSchema,
			&c.ReferencedTableName, &refColumnsNameAgg, &columnsNameAgg)
		if err != nil {
			return nil, fmt.Errorf("cannot read constraints: %s", err)
		}
		c.ColumnsName = strings.Split(columnsNameAgg, ";")
		c.ReferencedColumnsName = strings.Split(refColumnsNameAgg, ";")
		constraints = append(constraints, &c)

	}

	return constraints, nil
}

// TruncateTables empties every table in one statement, which is what lets
// postgres accept a set holding foreign keys pointing between its own members.
//
// CASCADE is deliberately not used: it would empty tables outside the set
// without saying so. A key pointing in from a table this run does not fill is
// a real obstacle, and the error naming it is more useful than silently
// deleting somebody's rows.
func (postgres Postgres) TruncateTables(tables []*Table) error {
	names := make([]string, 0, len(tables))
	for _, table := range tables {
		names = append(names, postgres.Escape(table.Schema)+"."+postgres.Escape(table.Name))
	}

	query := "TRUNCATE TABLE " + strings.Join(names, ", ") + " RESTART IDENTITY"
	log.Debug().Str("query", query).Msg("emptying the tables this run fills")
	_, err := DB.Exec(query)
	return errors.Wrapf(err, "truncating %s", strings.Join(names, ", "))
}

func (_ Postgres) InsertTemplate() string {
	return "INSERT INTO %s.%s (%s) VALUES \n"
}

func (_ Postgres) Escape(s string) string {
	return "\"" + s + "\""
}

// EscapeValue doubles single quotes. With standard_conforming_strings on, the
// default since 9.1, a backslash carries no special meaning and must be left
// alone.
func (_ Postgres) EscapeValue(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func (_ Postgres) SetTableMetadata(table *Table, database, tablename string) {
	// database is useless for catalogs, it's only used for connection on pg
	schema := "public"
	if elems := strings.Split(tablename, "."); len(elems) > 1 {
		schema = elems[0]
		tablename = elems[1]
	}
	table.Schema = schema
	table.Name = tablename
}

func (_ Postgres) BinomialWhereClause(freqPercent float64) string {
	return "TABLESAMPLE BERNOULLI (" + fmt.Sprintf("%.10f", freqPercent) + ") WHERE 1=1"
}

func (_ Postgres) ErrShouldRetryTx(err error) bool {
	return strings.Contains(err.Error(), "duplicate key value violates unique constraint")
}

func (_ Postgres) RowNumberedSubquery(fields []Field, schema, table string) string {
	return windowRowNumberedSubquery(fields, schema, table)
}

// ValueTimeLayout keeps the offset the value was read with, so that a
// timestamptz sampled from a parent row is stored as the same instant whatever
// the session's TimeZone is.
func (_ Postgres) ValueTimeLayout() string {
	return "2006-01-02 15:04:05.999999-07:00"
}

// Analyze collects the statistics a planner reads.
//
// A table filled a moment ago carries none: relpages stays 0 and reltuples -1
// until something looks at the table, so a page count read straight after a
// run says nothing about what was written.
//
// VACUUM ANALYZE rather than a bare ANALYZE: an index-only scan is costed from
// the visibility map, and a freshly loaded table has none until a VACUUM sets
// it. Without it relallvisible stays 0, the planner prices every index-only
// scan as if it read the heap, and a reported index-only scan never comes back.
func (postgres Postgres) Analyze(schema, table string) error {
	query := "VACUUM ANALYZE " + postgres.Escape(schema) + "." + postgres.Escape(table)
	log.Debug().Str("query", query).Msg("collecting statistics")
	_, err := DB.Exec(query)
	return errors.Wrapf(err, "analyzing %s.%s", schema, table)
}

// TableStorage reads what the catalog says the table takes.
//
// reltuples is a float and is -1 on a table nothing has analyzed yet, which is
// reported as zero rather than as a negative row count. The width is the sum
// of the per-column average widths postgres measured, which is the figure a
// plan's "width=" is built from.
func (postgres Postgres) TableStorage(schema, table string) (Storage, error) {
	query := `SELECT c.relpages,
		c.reltuples,
		coalesce((SELECT sum(s.avg_width) FROM pg_stats s
			WHERE s.schemaname = n.nspname AND s.tablename = c.relname), 0)
	FROM pg_catalog.pg_class c
	JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
	WHERE n.nspname = $1 AND c.relname = $2`

	var storage Storage
	var tuples, width float64
	err := DB.QueryRow(query, schema, table).Scan(&storage.Pages, &tuples, &width)
	if err != nil {
		return storage, errors.Wrapf(err, "reading the storage of %s.%s", schema, table)
	}
	if tuples > 0 {
		storage.Tuples = int64(math.Round(tuples))
	}
	storage.Width = int64(math.Round(width))
	if storage.Pages == 0 && storage.Width == 0 {
		storage.Note = "nothing has analyzed this table, so the catalog holds no figures for it"
	}
	return storage, nil
}

// GetUniqueKeys returns the column sets that have to stay unique.
//
// information_schema.columns cannot answer this: it reports is_identity, which
// is how a column gets its value, not whether it is a key, so a two-column
// primary key over ordinary integers shows up there as nothing at all. Only
// pg_index knows.
//
// Expression indexes and partial ones are left out. A partial index constrains
// the rows matching its predicate rather than the table, and an expression
// index has no column list to hand back -- pg_index stores 0 where the column
// number would be, which would silently shorten the key.
func (_ Postgres) GetUniqueKeys(schema, table string) ([][]string, error) {
	query := `SELECT string_agg(a.attname, ';' ORDER BY k.ord)
	FROM pg_catalog.pg_index i
	JOIN pg_catalog.pg_class c ON c.oid = i.indrelid
	JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
	CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
	JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
	WHERE i.indisunique AND i.indisvalid AND i.indpred IS NULL
		AND 0 <> ALL (i.indkey)
		AND k.ord <= i.indnkeyatts
		AND n.nspname = $1 AND c.relname = $2
	GROUP BY i.indexrelid`

	return scanKeyColumns(query, schema, table)
}

// SortStrings sorts in the column's own collation, which information_schema
// only names when it is not the database's default.
func (_ Postgres) SortStrings(schema, table, column string, values []string) ([]string, error) {
	var collation sql.NullString
	err := DB.QueryRow(`SELECT collation_name FROM information_schema.columns WHERE table_schema=$1 AND table_name=$2 AND column_name=$3`,
		schema, table, column).Scan(&collation)
	if err != nil {
		return nil, errors.Wrapf(err, "cannot read the collation of %s.%s.%s", schema, table, column)
	}
	collate := `"default"`
	if collation.Valid && collation.String != "" {
		collate = Postgres{}.Escape(collation.String)
	}

	query := fmt.Sprintf(`SELECT v FROM unnest($1::text[]) AS t(v) ORDER BY v COLLATE %s`, collate)
	rows, err := DB.Query(query, pq.Array(values))
	if err != nil {
		return nil, errors.Wrapf(err, "cannot sort the values of %s.%s.%s, query: %s", schema, table, column, query)
	}
	defer rows.Close()

	sorted := make([]string, 0, len(values))
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, errors.Wrapf(err, "cannot sort the values of %s.%s.%s", schema, table, column)
		}
		sorted = append(sorted, v)
	}
	return sorted, errors.Wrapf(rows.Err(), "cannot sort the values of %s.%s.%s", schema, table, column)
}

// Correlations reads pg_stats, which holds no correlation for a type postgres
// cannot sort, nor for a table never analyzed.
func (_ Postgres) Correlations(schema, table string) (map[string]float64, error) {
	rows, err := DB.Query(`SELECT attname, correlation FROM pg_stats WHERE schemaname = $1 AND tablename = $2 AND correlation IS NOT NULL`, schema, table)
	if err != nil {
		return nil, errors.Wrapf(err, "cannot read the correlations of %s.%s", schema, table)
	}
	defer rows.Close()

	correlations := map[string]float64{}
	for rows.Next() {
		var column string
		var correlation float64
		if err := rows.Scan(&column, &correlation); err != nil {
			return nil, errors.Wrapf(err, "cannot read the correlations of %s.%s", schema, table)
		}
		correlations[strings.ToLower(column)] = correlation
	}
	return correlations, errors.Wrapf(rows.Err(), "cannot read the correlations of %s.%s", schema, table)
}
