package cmd

import (
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Percona-Lab/random-data-load/db"
	"github.com/Percona-Lab/random-data-load/frequency"
	"github.com/Percona-Lab/random-data-load/generate"
	"github.com/Percona-Lab/random-data-load/query"
	"github.com/apoorvam/goterminal"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
)

type RunCmd struct {
	DB db.Config `embed:""`

	TuningHelp       tuningHelpFlag       `name:"help-tuning" help:"Explain what each tuning flag moves, and exit."`
	Table            string               `help:"Table to insert to. With --query, restricts the run to this table."`
	Rows             generate.PerTableInt `name:"rows" required:"true" placeholder:"N|table=N" help:"Rows to insert, for every table or per table: --rows=\"1000;orders=500000\""`
	BulkSize         int64                `name:"bulk-size" help:"Number of rows per insert statement" default:"1000"`
	DryRun           bool                 `name:"dry-run" help:"Print queries to the standard output instead of inserting them into the db"`
	Truncate         bool                 `name:"truncate" help:"Empty the tables this run fills before inserting. Refuses rather than cascading."`
	Quiet            bool                 `name:"quiet" help:"Do not print progress bar"`
	WorkersCount     int                  `name:"workers" help:"How many workers to spawn. Only generation and sampling are parallelized" default:"3"`
	MaxTextSize      int64                `help:"Limit the maximum size of long text, varchar and blob fields." default:"65535"`
	UUIDVersion      int                  `name:"uuid-version" help:"UUID v4 or v7 for uuid datatypes" default:"4" enum:"4,7"`
	MinGeneratedTime time.Time            `help:"Generated timestamps will be after this date. RFC3339. Defaults to --max-generated-time - 1 year"`
	MaxGeneratedTime time.Time            `help:"Generated timestamps will be before this date. RFC3339. Defaults to now()"`
	Query            string               `help:"The query to reproduce. Discovers the tables, the columns and the joins' implied foreign keys."`

	generate.ForeignKeyLinks
	AddForeignKeys    query.VirtualJoins                      `name:"add-fk" help:"Foreign keys the schema does not declare and the query does not imply: --add-fk=\"customers.id=orders.customer_id\""`
	FillFKParents     bool                                    `name:"fill-fk-parents" help:"Also fill the empty tables a foreign key points at, instead of refusing the run."`
	NoFKGuess         bool                                    `name:"no-fk-guess" help:"Stick to the foreign keys the database declares, ignoring what the --query implies."`
	NoSkipFields      bool                                    `name:"no-skip-fields" help:"Generate every column, not only the ones the --query names. Usually needed: it sets the row width."`
	NullFreq          generate.PerTableFloat                  `name:"null-freq" help:"How often a nullable column is NULL, for every column or per column: --null-freq=\"0.1;items.tags=0.73\"" default:"0.1"`
	ValuesFreqMap     frequency.FrequencyIndexValuesParameter `name:"values-freq-map" help:"Inject values at fixed frequencies: --values-freq-map=\"t1.c1=val1:0.75,val2:0.23\"" default:""` // TODO we're not checking if the total freq is above 1
	QueryParamsFreq   float64                                 `name:"query-param-freq" help:"Insert the --query's literals on this fraction of the rows, so it returns something. Off by default." default:"0"`
	TargetBytesPerRow generate.PerTableFloat                  `name:"target-bytes-per-row" help:"Aim a table at an average row width in bytes, the plan's \"width=\": --target-bytes-per-row=\"97;order_items=24\"" default:""`
	TargetRelpages    generate.PerTableFloat                  `name:"target-relpages" help:"Aim a table at a page count, what a sequential scan is costed from: --target-relpages=\"orders=8045\". Postgres only." default:""`
	Correlation       generate.PerTableFloat                  `name:"correlation" placeholder:"table.column=R" help:"How closely a column follows the table's physical order, pg_stats.correlation, -1 to 1. It sets an index scan's cost: --correlation=\"orders.created_at=0.98\". Integers, decimals, timestamps and text." default:""`

	SelfFKRoots generate.PerTableFloat `name:"self-fk-roots" placeholder:"F|table=F" help:"Share of a self-referencing table's rows that are roots, with a NULL parent. Defaults to --stat-file's null_frac, else 0.5: --self-fk-roots=\"categories=0.02\""`
	SelfFKDepth generate.PerTableInt   `name:"self-fk-depth" placeholder:"N|table=N" help:"Levels of a self-referencing table's tree, roots included, each pointing at the one before. Defaults to 2: --self-fk-depth=\"employees=6\""`

	StatFile string `name:"stat-file" help:"Replay a column statistics export: null_frac, most_common_vals, most_common_freqs, avg_width as a row width, and correlation. See the \"export-stat\" subcommand." type:"path"`

	// statBytesPerRow is the row width each table's dumped avg_width adds up
	// to, filled in when --stat-file is read. Unexported so that kong leaves
	// it alone: it is not a flag, it is what a flag would have had to be given
	// by hand.
	statBytesPerRow map[string]int64

	// statCorrelations is the correlation the dump measured for the columns
	// this run can write in order, keyed "table.column" lowered. --correlation
	// wins over it.
	statCorrelations map[string]float64

	// stats is the --stat-file as it was read, for what it says about a
	// table as a whole rather than about one column's values.
	stats []frequency.ColumnStats

	// selfFKPlans holds, for both tables a self-referencing table is split
	// into, how its rows are spread over the levels of its tree.
	selfFKPlans map[*db.Table]*selfReferencingPlan
}

// Run starts inserting data.
func (cmd *RunCmd) Run() error {

	// Quick check to confirm database connection
	_, err := db.Connect(cmd.DB)
	if err != nil {
		return err
	}

	if cmd.MaxGeneratedTime.IsZero() {
		cmd.MaxGeneratedTime = time.Now()
	}
	if cmd.MinGeneratedTime.IsZero() {
		cmd.MinGeneratedTime = cmd.MaxGeneratedTime.Add(-1 * time.Duration(24*365) * time.Hour)
	}

	// --coin-flip-percent, --normal-stddev and --normal-mean all describe the
	// parent table a relationship samples, not the table being filled, so they
	// are guarded and defaulted per relationship, in the samplers, which know
	// the parent's real row count. Guarded here against --rows, a small parent
	// with a large child never tripped the guard, which is the one case that
	// needed it.
	if cmd.DefaultRelationship == generate.ParetoFlag || len(cmd.Pareto) > 0 {
		// every value has to be in range, not just the one given for every
		// relationship: a per-parent override is used exactly the same way
		for _, s := range cmd.ParetoS.Values() {
			if s <= 1.0 {
				return errors.Errorf("--pareto-s needs to be >1, got %g", s)
			}
		}
		for _, v := range cmd.ParetoV.Values() {
			if v < 1 {
				return errors.Errorf("--pareto-v needs to be >=1, got %g", v)
			}
		}
	}

	if err := cmd.checkWidthTargets(); err != nil {
		return err
	}

	tablesNames := map[string]struct{}{}
	identifiers := map[string]struct{}{}
	joins := []query.VirtualJoin{}
	queryParams := map[string][]string{}

	if cmd.Query == "" && cmd.Table == "" {
		return errors.New("Need either a --query or a --table")
	}

	if cmd.Query != "" {
		tablesNames, identifiers, joins, queryParams, err = query.ParseQuery(cmd.Query, cmd.DB.Engine, cmd.NoFKGuess)
		if err != nil {
			return err
		}
		log.Debug().Interface("identifiers", identifiers).Interface("joins", joins).Interface("queryParams", queryParams).Msg("query parsed")
	}
	// if --table is given, we will restrict inserts to this table only
	// we will still skip some columns and potentially have virtual FKs
	if cmd.Table != "" {
		tablesNames = map[string]struct{}{cmd.Table: struct{}{}}
	}

	if err := cmd.applyNullFreq(); err != nil {
		return err
	}
	log.Debug().Interface("freq-map", frequency.SharedTableFrequency).Msg("frequency maps parsed")
	frequency.MergeQueryParameters(queryParams, cmd.QueryParamsFreq)
	log.Debug().Interface("freq-map", frequency.SharedTableFrequency).Msg("merged query params into frequency map")

	// loading base tables
	tables := []*db.Table{}
	for tableKey := range tablesNames {
		table, err := db.LoadTable(cmd.DB.Database, tableKey)
		if err != nil {
			return err
		}

		if cmd.Query != "" && !cmd.NoSkipFields {
			table.SkipBasedOnIdentifiers(identifiers)
		}

		tables = append(tables, table)
	}
	// we can autocomplete foreign keys
	joins = append(joins, cmd.AddForeignKeys...)
	if len(joins) > 0 {
		db.AddVirtualFKs(tables, joins)
	}

	// Every key of every table in the run has to have something to point at
	// before anything is written, or the run dies part way through with some
	// tables already loaded.
	tables, err = cmd.resolveForeignKeyParents(tables)
	if err != nil {
		return err
	}

	if cmd.StatFile != "" {
		// After the tables are loaded, so that an exported column can be
		// matched against the real one: the catalog reports folded names, and
		// both the frequency map and the generator are keyed on the names it
		// gave back. And after the foreign keys are settled, guessed ones
		// included, because what of the dump can be reused for a column
		// depends on whether that column is a key.
		if err := cmd.mergeStats(tables); err != nil {
			return err
		}
		log.Debug().Interface("freq-map", frequency.SharedTableFrequency).Msg("merged exported statistics into frequency map")
	}

	// now we have the full table list and every key it will have to satisfy,
	// we check for any loops. A guessed key can close one just as well as a
	// key of the schema, so this comes after they are added.
	cmd.selfFKPlans = map[*db.Table]*selfReferencingPlan{}
	for _, table := range tables {
		copiedTable, err := table.IdentifyAndResolveSelfReferencingConstraintLoop()
		if err != nil {
			return err
		}
		if copiedTable != nil {
			plan, err := cmd.planSelfReferencingLevels(table, copiedTable)
			if err != nil {
				return err
			}
			cmd.selfFKPlans[table] = plan
			cmd.selfFKPlans[copiedTable] = plan
			tables = append([]*db.Table{copiedTable}, tables...)

		} else if table.HasAnyConstraintLoop() {
			return errors.Errorf("table %s has a foreign key loop", table.Name)
		}
	}

	reportPredicatesNothingWillMatch(tables, queryParams)

	// and identify which constraints should be "garanteed" for this run
	for _, table := range tables {
		table.FlagConstraintThatArePartsOfThisRun(tables)
	}
	// so that we can sort based on the dependencies we need to satisfy
	tablesSorted, err := db.SortTables(tables)
	if err != nil {
		return err
	}

	for _, table := range tablesSorted {
		log.Debug().Str("table", table.Name).Int("number of constraint", len(table.Constraints)).Msg("tables sorted")
	}

	if err := reportUnsupportedFields(tablesSorted); err != nil {
		return err
	}
	if err := cmd.checkCorrelations(tablesSorted); err != nil {
		return err
	}

	// Emptying comes after every check that can refuse the run, so a refusal
	// leaves the tables as they were.
	if cmd.Truncate && !cmd.DryRun {
		log.Info().Strs("tables", tableNames(tablesSorted)).Msg("emptying the tables this run fills, as --truncate asks")
		if err := db.TruncateTables(tablesSorted); err != nil {
			return errors.Wrap(err, "--truncate")
		}
	}

	// one at a time.
	// Parallelizing here will complexify the foreign links, for probably not so much gain
	for _, table := range tablesSorted {
		err = cmd.run(table)
		if err != nil {
			// if FK fails on mysql, it could be due to an extra foreign keys even though the referenced table do not exist
			if cmd.DB.Engine == "mysql" && strings.Contains(err.Error(), "Error 1452") {
				helperForMySQLFKChecks(tablesSorted, err)
			}
			return errors.Wrapf(err, "failed to insert on %s.%s", table.Schema, table.Name)
		}
	}

	return err
}

// checkWidthTargets refuses a row width target that cannot mean anything,
// before a single row is written.
func (cmd *RunCmd) checkWidthTargets() error {
	if len(cmd.TargetRelpages) > 0 && cmd.DB.Engine != "pg" {
		return errors.New("--target-relpages is postgres geometry: a page holds its header, a line pointer per row and a tuple header per row, and what is left is the room the columns have. InnoDB organises a table by its primary key and reports a size it sampled rather than counted, so the same arithmetic would not mean anything. Use --target-bytes-per-row")
	}

	for table := range cmd.TargetRelpages {
		if _, both := cmd.TargetBytesPerRow[table]; !both {
			continue
		}
		named := "every table"
		if table != "" {
			named = table
		}
		return errors.Errorf("--target-bytes-per-row and --target-relpages both given for %s, and they are two ways of asking for the same thing. Keep one", named)
	}
	return nil
}

// rowWidthTarget is the width this table's rows are aimed at, in bytes, from
// whichever of the three ways of asking for one was used.
//
// --target-relpages is the figure a plan actually turns on, and it is the same
// target seen from the other side: the row count this run was given says how
// many rows have to fit in those pages, and postgres' page layout says how
// wide a row that makes. A --stat-file covering the table whole is the third,
// and the only one nobody had to work out: see widthsFromStats.
func (cmd *RunCmd) rowWidthTarget(table *db.Table, rows int64) int64 {
	if cmd.TargetBytesPerRow.IsSetFor(table.Name) {
		return int64(math.Round(cmd.TargetBytesPerRow.For(table.Name)))
	}
	if !cmd.TargetRelpages.IsSetFor(table.Name) {
		// The dump comes last because a flag is something the caller asked for
		// by hand, and first would mean a measurement quietly outranking it.
		// Zero when --stat-file was not given, or when it did not cover this
		// table whole, which is what "no target" has always been.
		return cmd.statBytesPerRow[strings.ToLower(table.Name)]
	}

	pages := int64(math.Round(cmd.TargetRelpages.For(table.Name)))
	bytes, reached := generate.BytesPerRowForPages(rows, pages)
	if bytes <= 0 {
		log.Warn().Str("table", table.Name).Int64("pages", pages).Int64("rows", rows).
			Msgf("%d rows cannot be spread over %d pages of %s. Leaving its width alone", rows, pages, table.Name)
		return 0
	}

	// A page holds a whole number of rows, so not every page count can be
	// asked for. Saying which one this width actually reaches is the
	// difference between a target that was met and one that looks like it was.
	if reached != pages {
		log.Warn().Str("table", table.Name).Int64("askedPages", pages).Int64("reachedPages", reached).Int64("bytesPerRow", bytes).
			Msgf("%s cannot be spread over exactly %d pages: a page holds a whole number of rows, and the nearest reachable count for %d rows is %d, at %d bytes per row", table.Name, pages, rows, reached, bytes)
		return bytes
	}
	log.Info().Str("table", table.Name).Int64("pages", pages).Int64("rows", rows).Int64("bytesPerRow", bytes).
		Msgf("aiming %s at %d pages: %d rows over %d pages is %d bytes per row", table.Name, pages, rows, pages, bytes)
	return bytes
}

func tableNames(tables []*db.Table) []string {
	names := make([]string, 0, len(tables))
	for _, table := range tables {
		names = append(names, table.FullName())
	}
	return names
}

// resolveForeignKeyParents makes sure every table this run points a foreign
// key at holds something to point at.
//
// A --query names the tables it reads, and those tables have NOT NULL foreign
// keys to tables it does not name. The run used to discover that at the moment
// it tried to sample one -- "table public.categories is empty, so there is
// nothing to point a foreign key at" -- by which point the tables ahead of it
// in the insert order were already loaded, and repeating the run meant
// emptying them again first.
//
// The full closure is known here: loading a table loads the tables its keys
// point at, and theirs in turn. So either those tables are pulled into the run
// or the run is refused naming all of them at once, before a row is written.
//
// A parent that already holds rows is left alone, which is the other half of
// it: filling a child against a dimension table loaded by an earlier run is an
// ordinary thing to do and has never needed the parent to be reloaded.
func (cmd *RunCmd) resolveForeignKeyParents(tables []*db.Table) ([]*db.Table, error) {
	inRun := func(name string) bool {
		return slices.ContainsFunc(tables, func(t *db.Table) bool { return strings.EqualFold(t.Name, name) })
	}

	type need struct{ parent, child string }
	missing := []need{}
	seen := map[string]bool{}

	// An empty parent has to be walked into whether or not it joins the run:
	// filling it needs its own parents filled, and a refusal that names one
	// level at a time is the diagnose-and-retry cycle this exists to remove.
	// So the walk has its own queue, and only the run's table list is guarded
	// by --fill-fk-parents.
	queue := append([]*db.Table{}, tables...)
	for i := 0; i < len(queue); i++ {
		for _, constraint := range queue[i].Constraints {
			// a table pointing at itself is in the run by definition, and the
			// run already knows how to break that loop
			if constraint.IsSelfReferencing() || constraint.ReferencedTable == nil {
				continue
			}
			if inRun(constraint.ReferencedTableName) {
				continue
			}

			parent := constraint.ReferencedTable
			if seen[parent.FullName()] {
				continue
			}
			seen[parent.FullName()] = true

			filled, err := db.HasAnyRow(parent.Schema, parent.Name)
			if err != nil {
				return nil, err
			}
			if filled {
				log.Debug().Str("table", queue[i].Name).Str("parent", parent.FullName()).
					Msg("a foreign key points outside this run, at a table that already holds rows")
				continue
			}
			queue = append(queue, parent)

			if !cmd.FillFKParents {
				missing = append(missing, need{parent: parent.FullName(), child: queue[i].FullName()})
				continue
			}

			rows := cmd.Rows.For(parent.Name)
			log.Info().Str("table", parent.FullName()).Int64("rows", rows).Str("neededBy", queue[i].FullName()).
				Msgf("adding %s to this run, as --fill-fk-parents asks: %s points at it and it holds no row. It will be filled with %d rows",
					parent.FullName(), queue[i].FullName(), rows)
			tables = append(tables, parent)
		}
	}

	if len(missing) == 0 {
		return tables, nil
	}

	named := make([]string, 0, len(missing))
	for _, m := range missing {
		named = append(named, fmt.Sprintf("%s (pointed at by %s)", m.parent, m.child))
	}
	return nil, errors.Errorf("this run points foreign keys at tables it does not fill, and they hold no row: %s. A foreign key has nothing to point at, so the run would fail part way through with the tables ahead of them already loaded. Fill them first, or add them to this run with --fill-fk-parents", strings.Join(named, ", "))
}

// reportPredicatesNothingWillMatch names the literals the query filters on that
// no row is going to hold.
//
// --query-param-freq is off by default, so a predicate on a column nothing else
// speaks for matches nothing and the query comes back empty. That is the honest
// outcome -- inserting a value on 10% of the rows because a query mentions it
// is a selectivity nobody measured, and a plan built on one is wrong in a way
// no row count shows -- but it is only useful if the run says which predicate
// it was, rather than leaving an empty result to be worked back from.
func reportPredicatesNothingWillMatch(tables []*db.Table, queryParams map[string][]string) {
	for tableColumn, values := range queryParams {
		table, column, ok := resolveQueryParameter(tables, tableColumn)
		if !ok {
			continue
		}

		// A key holds whatever its parent holds. No option puts a chosen value
		// in it, so pointing at --query-param-freq would be wrong advice.
		if table.IsFieldInAnyConstraints(*column) {
			log.Warn().Str("table", table.Name).Str("column", column.ColumnName).Strs("values", values).
				Msgf("%s.%s is a foreign key, so it holds what its parent holds and the query's %v cannot be put in it. The query only matches if the parent was filled with those values",
					table.Name, column.ColumnName, values)
			continue
		}

		unmatched := []string{}
		for _, value := range values {
			if !frequency.WillInsert(table.Name, column.ColumnName, value) {
				unmatched = append(unmatched, value)
			}
		}
		if len(unmatched) == 0 {
			continue
		}
		log.Warn().Str("table", table.Name).Str("column", column.ColumnName).Strs("values", unmatched).
			Msgf("nothing will put %v in %s.%s, so the query filtering on it returns no row. --query-param-freq=0.1 inserts each of them on 10%% of the rows, --values-freq-map sets a rate per value, and --stat-file uses the rates an export measured",
				unmatched, table.Name, column.ColumnName)
	}
}

// resolveQueryParameter finds the column a "table.column" key of the parsed
// query stands for, among the tables this run fills.
func resolveQueryParameter(tables []*db.Table, tableColumn string) (*db.Table, *db.Field, bool) {
	name, columnName, found := strings.Cut(tableColumn, ".")
	if !found {
		return nil, nil, false
	}
	for _, table := range tables {
		if !strings.EqualFold(table.Name, name) {
			continue
		}
		field := table.FieldByName(columnName)
		if field == nil {
			return nil, nil, false
		}
		return table, field, true
	}
	return nil, nil, false
}

// reportUnsupportedFields says out loud which columns this run cannot fill,
// and refuses the run when leaving one out cannot work.
//
// A column of a type no generator knows is left out of the INSERT. Nothing
// used to be said about it beyond one line at Error level, and --dry-run
// printed an INSERT without the column, which looks correct:
//
//   - nullable, or holding a default: the run succeeds and the column is
//     entirely NULL or entirely its default. The rows are narrower than the
//     ones being reproduced, which is what a plan-fidelity reproduction
//     measures, so it is worth a warning.
//   - NOT NULL with no default: the engine rejects every insert, naming a
//     column the user never mentioned. It is refused here instead, before a
//     single row is written and in --dry-run too.
func reportUnsupportedFields(tables []*db.Table) error {
	reported := map[string]struct{}{}
	refused := []string{}

	for _, table := range tables {
		for _, field := range table.FieldsUnsupported() {
			name := table.Schema + "." + table.Name + "." + field.ColumnName
			if _, alreadyReported := reported[name]; alreadyReported {
				continue
			}
			reported[name] = struct{}{}

			if !field.IsNullable && !field.HasDefaultValue {
				refused = append(refused, fmt.Sprintf("%s (%s)", name, field.DataType))
				continue
			}
			log.Warn().Str("table", table.Name).Str("column", field.ColumnName).Str("type", field.DataType).
				Msgf("no value can be generated for %s of type %s, it is left out of the INSERT and every row will get its default (NULL unless it has one). The rows will be narrower than the ones being reproduced", name, field.DataType)
		}
	}

	if len(refused) > 0 {
		return errors.Errorf("no value can be generated for %s, and the column is NOT NULL with no default, so every insert would be rejected. Give the column a default, drop it, or leave it out of this run by naming the columns to fill in a --query", strings.Join(refused, ", "))
	}
	return nil
}

// mergeStats reuses the statistics the database already collected on a
// populated table to set the null and value frequencies for this run.
func (cmd *RunCmd) mergeStats(tables []*db.Table) error {
	stats, err := frequency.LoadStats(cmd.StatFile)
	if err != nil {
		return err
	}
	cmd.stats = stats

	frequency.MergeStats(stats, func(cs frequency.ColumnStats) (frequency.Target, bool) {
		for _, table := range tables {
			if !strings.EqualFold(table.Name, cs.Tablename) {
				continue
			}
			if cs.Schemaname != "" && table.Schema != "" && !strings.EqualFold(table.Schema, cs.Schemaname) {
				continue
			}
			field := table.FieldByName(cs.Attname)
			if field == nil {
				return frequency.Target{}, false
			}
			// Whether the column is a key decides what of the dump can be
			// reused for it, which is why this is settled here: the foreign
			// keys are only all known once the guessed ones have been added.
			return frequency.Target{
				Table:      table.Name,
				Column:     field.ColumnName,
				ForeignKey: table.IsFieldInAnyConstraints(*field),
			}, true
		}
		return frequency.Target{}, false
	})

	cmd.widthsFromStats(stats, tables)
	cmd.correlationsFromStats(stats, tables)
	return nil
}

// minStatCorrelation is the smallest correlation from a dump that is worth
// writing a column in order for. An index scan is costed on its square, so
// below 0.1 it moves the scan by less than 1% of the way between its two
// bounds, and the random path already writes a column at about 0. Writing a
// name-shaped column in order also draws it from a capped pool, which is not
// worth paying for nothing.
const minStatCorrelation = 0.1

// correlationsFromStats takes the correlation the dump measured on each column
// the run generates, as if it had been asked for with --correlation.
//
// A dump covers every column whatever its type, so a column that cannot be
// written in order is passed over rather than refused: a foreign key, a type
// with no ordered generator, a column the database fills itself or one the
// --query leaves out.
func (cmd *RunCmd) correlationsFromStats(stats []frequency.ColumnStats, tables []*db.Table) {
	cmd.statCorrelations = map[string]float64{}

	for _, cs := range stats {
		if cs.Correlation == nil {
			continue
		}
		correlation := *cs.Correlation
		for _, table := range tables {
			if !strings.EqualFold(table.Name, cs.Tablename) {
				continue
			}
			if cs.Schemaname != "" && table.Schema != "" && !strings.EqualFold(table.Schema, cs.Schemaname) {
				continue
			}
			field := table.FieldByName(cs.Attname)
			if field == nil {
				continue
			}
			key := strings.ToLower(table.Name + "." + field.ColumnName)
			logger := log.Debug().Str("table", table.Name).Str("column", field.ColumnName).Float64("correlation", correlation)

			switch {
			case cmd.Correlation.IsSetForColumn(table.Name, field.ColumnName):
				logger.Msg("--correlation names this column, not taking the dump's correlation")
			case math.Abs(correlation) < minStatCorrelation:
				logger.Msg("the dump's correlation is close enough to 0 that writing the column at random reproduces it")
			case table.IsFieldInAnyConstraints(*field):
				log.Info().Str("table", table.Name).Str("column", field.ColumnName).Float64("correlation", correlation).
					Msgf("the dump measures %s.%s at a correlation of %.3f, and a foreign key's correlation is not reproduced yet", table.Name, field.ColumnName, correlation)
			case !generate.CorrelatedTypeSupported(field.DataType):
				logger.Str("type", field.DataType).Msg("no ordered generator for this type, leaving the dump's correlation alone")
			case !slices.ContainsFunc(table.FieldsToGenerate(), func(f db.Field) bool { return f.ColumnName == field.ColumnName }):
				logger.Msg("this run does not generate this column, leaving the dump's correlation alone")
			default:
				cmd.statCorrelations[key] = correlation
			}
		}
	}
}

// widthsFromStats works out, per table, the row width the dump describes.
//
// avg_width is the one figure in pg_stats that is not about a single column's
// values: added up over a table's columns it is the width of a row, which is
// what a plan's "width=" is built from and what decides how many rows fit in a
// page. That was the last figure of a reproduction still being set by hand,
// with a --target-bytes-per-row read off the source database, so a dump that
// covers a table whole sets it here instead.
//
// Covers it whole is the condition, and it is not a formality. The sum of a
// subset of the columns is a narrower row than the source's, and a width
// target that is too low is worse than none at all: it shrinks the fillable
// columns, the table takes fewer pages than it should, a sequential scan looks
// cheaper than it is, and the plan flips -- the failure that looks like
// success. A dump narrowed by a --query is exactly that subset, so it is
// reported and the width is left alone.
func (cmd *RunCmd) widthsFromStats(stats []frequency.ColumnStats, tables []*db.Table) {
	cmd.statBytesPerRow = map[string]int64{}

	for _, table := range tables {
		if cmd.TargetBytesPerRow.IsSetFor(table.Name) || cmd.TargetRelpages.IsSetFor(table.Name) {
			log.Debug().Str("table", table.Name).Msg("row width asked for on the command line, not reading one out of the dump")
			continue
		}

		covered := map[string]struct{}{}
		var width float64
		var measured int
		for _, cs := range stats {
			if !strings.EqualFold(table.Name, cs.Tablename) {
				continue
			}
			if cs.Schemaname != "" && table.Schema != "" && !strings.EqualFold(table.Schema, cs.Schemaname) {
				continue
			}
			covered[strings.ToLower(cs.Attname)] = struct{}{}
			if cs.AvgWidth > 0 {
				measured++
			}
			// A column of the source the local table does not have still
			// counts: the row it was part of was that wide, and reaching that
			// width here is the whole point.
			width += cs.StoredWidth()
		}
		if len(covered) == 0 {
			continue
		}
		if measured == 0 {
			log.Debug().Str("table", table.Name).Msg("the dump carries no avg_width for this table, it was taken before this tool asked for one. Leaving its row width alone")
			continue
		}

		missing := []string{}
		for _, field := range table.Fields {
			if _, ok := covered[strings.ToLower(field.ColumnName)]; !ok {
				missing = append(missing, field.ColumnName)
			}
		}
		if len(missing) > 0 {
			log.Warn().Str("table", table.Name).Strs("missing", missing).
				Msgf("the dump does not cover %s of %s, so the avg_width it holds adds up to less than a row. Leaving its width alone rather than aiming it at a row that is too narrow: re-export the table whole with \"export-stat --table=%s\", or set the width with --target-bytes-per-row",
					strings.Join(missing, ", "), table.Name, table.Name)
			continue
		}

		bytes := int64(math.Round(width))
		if bytes <= 0 {
			continue
		}
		cmd.statBytesPerRow[strings.ToLower(table.Name)] = bytes
		log.Info().Str("table", table.Name).Int64("bytesPerRow", bytes).Int("columns", len(covered)).
			Msgf("the dump measures %s at %d bytes per row over its %d columns, so that is what its rows are aimed at. --target-bytes-per-row overrides it", table.Name, bytes, len(covered))
	}
}

func (cmd *RunCmd) run(table *db.Table) error {
	if plan, ok := cmd.selfFKPlans[table]; ok {
		return cmd.runSelfReferencing(table, plan)
	}
	rows := cmd.Rows.For(table.Name)
	return cmd.insert(table, rows, rows, nil, table.Name)
}

// insert fills a table with rows. tableRows is how many the table is getting
// in all, which is more than rows for a table filled in several passes, and
// is what a page count target is spread over. level is set when the pass is
// one level of a table pointing at itself.
func (cmd *RunCmd) insert(table *db.Table, rows, tableRows int64, level *generate.SelfReferencingLevel, label string) error {
	colNullFreqs := frequency.SharedTableFrequency[table.Name]
	ins := generate.New(table, cmd.ForeignKeyLinks, cmd.WorkersCount, cmd.MaxTextSize, cmd.UUIDVersion, colNullFreqs, &cmd.MinGeneratedTime, &cmd.MaxGeneratedTime)
	ins.SetTargetBytesPerRow(cmd.rowWidthTarget(table, tableRows))
	ins.SetSelfReferencingLevel(level)
	if err := ins.SetCorrelations(cmd.correlationsFor(table), tableRows); err != nil {
		return errors.Wrapf(err, "--correlation on %s", table.Name)
	}

	if !cmd.Quiet && !cmd.DryRun {
		go startProgressBar(label, rows, ins.NotifyChan)
	}

	if cmd.DryRun {
		return ins.DryRun(rows, cmd.BulkSize)
	}

	err := ins.Run(rows, cmd.BulkSize)
	if err != nil {
		// A worker may still be finishing the bulk it was given, and reporting
		// its progress on that channel: closing it under a worker still
		// writing to it is a panic. The run is over, so the progress bar is
		// left where it stands.
		return err
	}
	close(ins.NotifyChan)
	return nil
}

func startProgressBar(tablename string, total int64, c chan int64) {
	writer := goterminal.New(os.Stdout)
	var count int64
	for n := range c {
		count += n
		writer.Clear()
		fmt.Fprintf(writer, "Writing %s (%d/%d) rows...\n", tablename, count, total)
		writer.Print() //nolint
	}
	writer.Reset()
}

// checkCorrelations refuses a --correlation that cannot be reproduced, before
// anything is written.
//
// A correlation belongs to a column, the way pg_stats keeps it, so a bare
// number naming no column is refused rather than applied to every column of
// every table: that is never what a reproduction wants.
func (cmd *RunCmd) checkCorrelations(tables []*db.Table) error {
	if len(cmd.Correlation) == 0 {
		return nil
	}
	if _, bare := cmd.Correlation[""]; bare {
		return errors.New(`--correlation names no column: a correlation belongs to one, written "table.column=0.98"`)
	}

	for _, key := range cmd.Correlation.Columns() {
		tableName, columnName, ok := strings.Cut(key, ".")
		if !ok || tableName == "" || columnName == "" {
			return errors.Errorf(`--correlation=%q names no column: a correlation is set per column, written "table.column=0.98"`, key)
		}
		target := cmd.Correlation[key]
		if target < -1 || target > 1 {
			return errors.Errorf("--correlation for %s is %g, outside of -1 to 1", key, target)
		}

		var table *db.Table
		for _, t := range tables {
			if strings.EqualFold(t.Name, tableName) {
				table = t
				break
			}
		}
		if table == nil {
			return errors.Errorf("--correlation names %s, and %s is not a table this run fills", key, tableName)
		}
		i := slices.IndexFunc(table.Fields, func(f db.Field) bool { return strings.EqualFold(f.ColumnName, columnName) })
		if i < 0 {
			return errors.Errorf("--correlation names %s, and %s has no column %s", key, table.Name, columnName)
		}
		field := table.Fields[i]

		switch {
		case table.IsFieldInAnyConstraints(field):
			return errors.Errorf("--correlation names %s.%s, which is a foreign key: its values are sampled from the parent rather than generated, and a foreign key's correlation is not reproduced yet", table.Name, field.ColumnName)
		case !generate.CorrelatedTypeSupported(field.DataType):
			return errors.Errorf("--correlation names %s.%s, a %s: a correlation is only reproduced on integers, decimals, timestamps and text", table.Name, field.ColumnName, field.DataType)
		case !slices.ContainsFunc(table.FieldsToGenerate(), func(f db.Field) bool { return f.ColumnName == field.ColumnName }):
			if field.Skip {
				return errors.Errorf("--correlation names %s.%s, which this run leaves out because the --query does not read it. Add --no-skip-fields to generate it", table.Name, field.ColumnName)
			}
			return errors.Errorf("--correlation names %s.%s, which is filled by the database rather than generated: an identity or a generated column. A sequence already hands its values out in insert order", table.Name, field.ColumnName)
		}
	}

	if cmd.DB.Engine == "mysql" {
		log.Warn().Msg("--correlation sets the order rows are written in, and InnoDB stores a table in primary key order, so it only shows on disk when the primary key is an auto_increment one. The MySQL optimizer reads no correlation either way")
	}
	return nil
}

// correlationsFor returns the correlation targets of one table's columns,
// keyed by lowered column name: the dump's, overridden by --correlation.
func (cmd *RunCmd) correlationsFor(table *db.Table) map[string]float64 {
	targets := map[string]float64{}
	for key, correlation := range cmd.statCorrelations {
		tableName, columnName, _ := strings.Cut(key, ".")
		if strings.EqualFold(tableName, table.Name) {
			targets[columnName] = correlation
		}
	}
	for _, key := range cmd.Correlation.Columns() {
		tableName, columnName, ok := strings.Cut(key, ".")
		if ok && strings.EqualFold(tableName, table.Name) {
			targets[strings.ToLower(columnName)] = cmd.Correlation[key]
		}
	}
	return targets
}

// applyNullFreq spreads --null-freq out: the bare number becomes the fraction
// every nullable column falls back to, and each "table.column=" entry is
// recorded against that column, marked as coming from the command line so a
// --stat-file read afterwards does not overwrite what was asked for.
//
// A null fraction belongs to a column rather than to a table -- a table is not
// the thing that can be NULL -- so an entry naming only a table is refused
// here rather than silently matching nothing.
func (cmd *RunCmd) applyNullFreq() error {
	frequency.DefaultNullFrequency = cmd.NullFreq.For("")

	for _, key := range cmd.NullFreq.Columns() {
		table, column, ok := strings.Cut(key, ".")
		if !ok || table == "" || column == "" {
			return errors.Errorf("--null-freq=%q names no column: a null fraction is set per column, written \"table.column=0.63\", or as a bare number for every column", key)
		}
		freq := cmd.NullFreq[key]
		if freq < 0 || freq > 1 {
			return errors.Errorf("--null-freq for %s.%s is %g, which is not a fraction between 0 and 1", table, column, freq)
		}
		frequency.SetNullFromFlag(table, column, freq)
	}
	if freq := frequency.DefaultNullFrequency; freq < 0 || freq > 1 {
		return errors.Errorf("--null-freq is %g, which is not a fraction between 0 and 1", freq)
	}
	return nil
}

func helperForMySQLFKChecks(tablesSorted []*db.Table, err error) {

	// getting the table provoking the issue from the deepest error
	tableRegex := regexp.MustCompile("REFERENCES `(\\w+)`")
	submatches := tableRegex.FindStringSubmatch(errors.Cause(err).Error())

	// checking if this table is supposed to be in our list
	if len(submatches) == 2 && !slices.ContainsFunc(tablesSorted, func(t *db.Table) bool {
		return strings.ToLower(t.Name) == submatches[1]
	}) {
		log.Warn().Msg("A foreign key pointing to a missing tables forced an error. Hint: SET GLOBAL foreign_key_checks=0;")
	}
}
