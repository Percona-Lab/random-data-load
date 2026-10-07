package generate

import (
	"cmp"
	"database/sql"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"

	"github.com/Percona-Lab/random-data-load/db"
	"github.com/Percona-Lab/random-data-load/frequency"
)

// Correlation is how closely a column's values follow the order its rows sit
// in on disk, the figure postgres keeps in pg_stats.correlation. An index scan
// is costed by interpolating between one page read per row and one page read
// per page on the square of it, so the same scan over the same rows can cost
// anything between those two bounds. Generated at random, every column comes
// out at about 0, where a created_at or an order number of a real table sits
// close to 1.
//
// A row's value is made a function of the position it is written at. Each row
// is given a quantile of the column's distribution: its own position over the
// table's row count for a share q of the rows, a random one for the others,
// which reaches a correlation of q without moving the distribution at all,
// since both halves are spread evenly over it. The quantile is then turned
// into a value by the column's inverse distribution, so a column holding a
// handful of common values keeps them at the frequencies it was given.
//
// Positions are handed out when a bulk is written rather than when it is
// generated: workers finish their bulks in no particular order, and the
// position a bulk was meant for has to be the one it lands at.

const (
	// correlationSampleRows is what ANALYZE reads at the default statistics
	// target, and what the share of ordered rows is calibrated over.
	correlationSampleRows = 30000

	// correlationPoolSize is how many values a column of a recognisable shape,
	// a name or an email, is drawn from. They cannot be made to sort where
	// they are wanted, so a pool of them is drawn up front and sorted once.
	correlationPoolSize = 20000

	// correlationIDMarkers is how finely the space of identifiers is cut to
	// find where a common value of the column sorts among them.
	correlationIDMarkers = 1024

	// correlationIDAlphabet is gofakeit's ID alphabet with its repeated "g"
	// taken out: an identifier written in order has to be the same shape as
	// the ones it stands in for, and digits then lowercase letters sort the
	// same way in C and in the usual glibc and ICU locales.
	correlationIDAlphabet = "23456789abcdefghjkmnpqrstuvwxyz"
	correlationIDLength   = 20

	// correlationFineAlphabet writes where a row falls among the rows sharing
	// its value, at the start of the padding a width target adds to it.
	correlationFineAlphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
	correlationFineWidth    = 4
)

type correlatedKind int

const (
	correlatedInt correlatedKind = iota
	correlatedTime
	correlatedID      // a free identifier, the order written into its first characters
	correlatedPool    // a value of a recognisable shape, drawn from a sorted pool
	correlatedDecimal // an exact numeric, or a float drawn as the random path draws one
)

// correlationPiece is one stretch of a column's distribution, in the order the
// column sorts in: either a single value holding a share of the rows, or a
// range spread evenly over its share.
type correlationPiece struct {
	weight float64
	atom   bool
	common bool    // an atom given its frequency, never padded to a width
	value  string  // an atom's value, as it is written into the INSERT
	lo, hi float64 // integers, timestamps and decimals: the values; identifiers: [0, 1)

	// plo and phi are the share of the base distribution sorting below lo and
	// below hi, which a range is read back through.
	plo, phi float64
}

// correlationBase is the distribution a column's values are drawn from outside
// of its common values, the one its random path draws from: a range for most
// types, something lopsided for a float.
type correlationBase interface {
	bounds() (lo, hi float64)
	cdf(x float64) float64      // the share of the base below x
	quantile(p float64) float64 // the value below which a share p of the base lies
}

// uniformBase spreads values evenly over [lo, hi).
type uniformBase struct{ lo, hi float64 }

func (b uniformBase) bounds() (float64, float64) { return b.lo, b.hi }

func (b uniformBase) cdf(x float64) float64 {
	return min(max((x-b.lo)/(b.hi-b.lo), 0), 1)
}

func (b uniformBase) quantile(p float64) float64 {
	return b.lo + p*(b.hi-b.lo)
}

type correlatedColumn struct {
	schema, table string
	field         db.Field
	kind          correlatedKind
	total         int64
	target        float64
	unique        bool
	maxLength     int64

	// nullShare is the chance a row was drawn NULL. A common value wins over
	// that draw, as it does for a column written at random: --null-freq and
	// an export's null_frac are both a share of the rows the common values
	// leave, so the NULLs only take rows that fall outside of them.
	nullShare float64
	hasCommon bool

	pieces []correlationPiece
	starts []float64 // starts[i] is the share of the column sorting before pieces[i]

	// The share of rows written in order. A column holding few distinct values
	// reads as correlated even in random order -- postgres breaks the ties
	// between equal values by position -- so it needs fewer of them than one
	// whose every value is distinct, and padding a value to a row width makes
	// every value distinct.
	//
	// Each is searched for the first time it is needed, and most columns only
	// ever need the first: only a text column aimed at a row width is padded.
	orderedTied     orderedShare
	orderedDistinct orderedShare

	base correlationBase

	idWidth int
	perm    *feistel

	// decimalScale is how many digits an exact numeric keeps after the point,
	// and -1 for a float, written with six as the random path writes it.
	// decimalRange is where an exact numeric's integer part stops.
	decimalScale int64
	decimalRange float64

	// Where the next bulk starts, advanced only once a bulk is written, so a
	// retried bulk is given the same positions again.
	mutex      sync.Mutex
	next       int64
	randomUsed int64
}

var (
	correlatedColumns      = map[string]*correlatedColumn{}
	correlatedColumnsMutex sync.Mutex
)

// correlatedColumnFor returns the column's state, building it on first use. It
// is shared by every pass filling the table: a table pointing at itself is
// filled level by level, and its rows still sit in one physical order.
func correlatedColumnFor(table *db.Table, field db.Field, target float64, total int64, freq frequency.Frequency, nullShare float64, minTime, maxTime *time.Time, maxTextSize int64) (*correlatedColumn, error) {
	correlatedColumnsMutex.Lock()
	defer correlatedColumnsMutex.Unlock()

	key := table.Schema + "." + table.Name + "." + field.ColumnName
	if c, ok := correlatedColumns[key]; ok {
		return c, nil
	}
	c, err := newCorrelatedColumn(table, field, target, total, freq, nullShare, minTime, maxTime, maxTextSize)
	if err != nil {
		return nil, err
	}
	correlatedColumns[key] = c
	return c, nil
}

// CorrelatedTypeSupported reports whether a column of this type can be given a
// correlation.
func CorrelatedTypeSupported(dataType string) bool {
	switch dataType {
	case "smallint", "mediumint", "int", "integer", "bigint",
		"float", "double", "decimal", "numeric",
		"date", "datetime", "timestamp",
		"char", "varchar", "text", "tinytext", "mediumtext", "longtext":
		return true
	}
	return false
}

func newCorrelatedColumn(table *db.Table, field db.Field, target float64, total int64, freq frequency.Frequency, nullShare float64, minTime, maxTime *time.Time, maxTextSize int64) (*correlatedColumn, error) {
	if total < 1 {
		total = 1
	}
	c := &correlatedColumn{
		schema: table.Schema,
		table:  table.Name,
		field:  field,
		total:  total,
		target: target,
		unique: table.IsInAUniqueKey(field),

		nullShare: nullShare,
		base:      uniformBase{0, 1},
	}

	c.maxLength = maxTextSize
	if field.CharacterMaximumLength.Valid && field.CharacterMaximumLength.Int64 > 0 && c.maxLength > field.CharacterMaximumLength.Int64 {
		c.maxLength = field.CharacterMaximumLength.Int64
	}

	atoms := []correlationPiece{}
	if !c.unique {
		for i, value := range freq.IndexValues {
			if i < len(freq.IndexFrequencies) && freq.IndexFrequencies[i] > 0 {
				atoms = append(atoms, correlationPiece{atom: true, common: true, value: value, weight: freq.IndexFrequencies[i]})
			}
		}
	} else if len(freq.IndexValues) > 0 {
		log.Info().Str("table", table.Name).Str("column", field.ColumnName).
			Msg("this column is part of a unique key, so the values given a frequency for it are left out of its correlated order: a value repeated on a share of the rows would break the key")
	}

	var err error
	switch field.DataType {
	case "smallint", "mediumint", "int", "integer", "bigint":
		c.kind = correlatedInt
		hi := float64(maxValues["bigint"])
		if m, ok := maxValues[field.DataType]; ok {
			hi = float64(m)
		}
		c.base = uniformBase{0, hi}
		c.pieces = c.numericPieces(atoms, func(v string) (float64, error) {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return float64(n), err
		})
		if c.unique && hi < 2*float64(total) {
			log.Warn().Str("table", table.Name).Str("column", field.ColumnName).Int64("rows", total).
				Msgf("%s only holds %.0f values, fewer than the %d a unique column needs to be written in order without repeating", field.DataType, hi, 2*total)
		}
	case "date", "datetime", "timestamp":
		c.kind = correlatedTime
		lo, hi := float64(minTime.Unix()), float64(maxTime.Unix()+1)
		c.base = uniformBase{lo, hi}
		c.pieces = c.numericPieces(atoms, func(v string) (float64, error) {
			t, err := parseCorrelatedTime(v)
			return float64(t.Unix()), err
		})
		if c.unique && hi-lo < 2*float64(total) {
			log.Warn().Str("table", table.Name).Str("column", field.ColumnName).Int64("rows", total).
				Msgf("--min-generated-time and --max-generated-time are %.0f seconds apart, fewer than the %d a unique column needs to be written in order without repeating", hi-lo, 2*total)
		}
	case "float", "double", "decimal", "numeric":
		c.kind = correlatedDecimal
		atoms = c.setDecimalBase(field.NumericPrecision, field.NumericScale, atoms)
		c.pieces = c.numericPieces(atoms, func(v string) (float64, error) {
			return strconv.ParseFloat(strings.TrimSpace(v), 64)
		})
	case "char", "varchar", "text", "tinytext", "mediumtext", "longtext":
		fn, isID := stringFaker(field.ColumnName, c.unique, c.maxLength)
		if isID {
			c.kind = correlatedID
			c.idWidth = c.identifierWidth()
			c.pieces, err = c.identifierPieces(atoms)
		} else {
			c.kind = correlatedPool
			c.pieces, err = c.poolPieces(fn, atoms)
		}
	default:
		return nil, errors.Errorf("%s.%s is a %s, and a correlation is only reproduced on integers, decimals, timestamps and text", table.Name, field.ColumnName, field.DataType)
	}
	if err != nil {
		return nil, err
	}

	c.normalize()
	c.hasCommon = slices.ContainsFunc(c.pieces, func(p correlationPiece) bool { return p.common })
	if c.unique {
		c.perm = newFeistel(total, rand.Uint64())
	}

	return c, nil
}

// orderedShare is a share of rows to write in order, searched for once.
type orderedShare struct {
	once  sync.Once
	value float64
}

// orderedShareFor is the share of rows to write in order, for values padded to
// a row width or not. A column whose values hardly ever repeat needs no
// search: the share is the correlation asked for.
func (c *correlatedColumn) orderedShareFor(padded bool) float64 {
	share := &c.orderedTied
	if padded {
		share = &c.orderedDistinct
	}
	share.once.Do(func() {
		share.value = math.Abs(c.target)
		if !c.unique && c.tieShare(!padded) > 1e-4 {
			share.value = c.calibrateOrderedShare(!padded)
		}
		log.Info().Str("table", c.table).Str("column", c.field.ColumnName).Float64("correlation", c.target).
			Float64("orderedShare", share.value).Int("distinctPieces", len(c.pieces)).Bool("padded", padded).
			Msgf("writing %s.%s at a correlation of %g with its physical order: %.3f of its rows in order, the others at random", c.table, c.field.ColumnName, c.target, share.value)
	})
	return share.value
}

// numericPieces lays the common values of a numeric or a timestamp column out
// along its range, each holding its share of the rows, with the rest of the
// range splitting what is left between the gaps they leave.
func (c *correlatedColumn) numericPieces(atoms []correlationPiece, parse func(string) (float64, error)) []correlationPiece {
	placed := []correlationPiece{}
	for _, atom := range atoms {
		v, err := parse(atom.value)
		if err != nil {
			log.Warn().Str("table", c.table).Str("column", c.field.ColumnName).Str("value", atom.value).
				Msg("cannot read this common value as a number or a time, so it cannot be put in order and is left out")
			continue
		}
		atom.lo, atom.hi = v, v
		placed = append(placed, atom)
	}
	return spreadAround(c.base, placed)
}

// spreadAround sorts the atoms by position and fills the gaps between them
// with ranges of the base, each weighted by how much of the base it covers.
func spreadAround(base correlationBase, atoms []correlationPiece) []correlationPiece {
	lo, hi := base.bounds()
	slices.SortFunc(atoms, func(a, b correlationPiece) int {
		switch {
		case a.lo < b.lo:
			return -1
		case a.lo > b.lo:
			return 1
		}
		return 0
	})

	common := 0.0
	for _, a := range atoms {
		common += a.weight
	}
	rest := max(0, 1-common)

	pieces := []correlationPiece{}
	span := func(from, to float64) {
		if to > from && rest > 0 {
			plo, phi := base.cdf(from), base.cdf(to)
			pieces = append(pieces, correlationPiece{lo: from, hi: to, plo: plo, phi: phi, weight: rest * (phi - plo)})
		}
	}
	cursor := lo
	for _, a := range atoms {
		at := min(max(a.lo, lo), hi)
		span(cursor, at)
		pieces = append(pieces, a)
		cursor = max(cursor, at)
	}
	span(cursor, hi)
	return pieces
}

// identifierWidth is how many leading characters of an identifier carry its
// position: enough to tell every slot of a unique column apart, and capped by
// the column's length and by what a float64 holds exactly.
func (c *correlatedColumn) identifierWidth() int {
	width := 8
	if c.unique {
		slots := 2 * float64(c.total)
		width = int(math.Ceil(math.Log(slots)/math.Log(float64(len(correlationIDAlphabet))))) + 1
	}
	width = min(width, 10, correlationIDLength)
	if c.maxLength > 0 && int64(width) > c.maxLength {
		if c.unique {
			log.Warn().Str("table", c.table).Str("column", c.field.ColumnName).Int64("length", c.maxLength).
				Msgf("the column holds %d characters, fewer than the %d it takes to write %d rows in order without repeating", c.maxLength, width, c.total)
		}
		width = int(c.maxLength)
	}
	return width
}

// identifierPieces places the column's common values among the identifiers.
// Where a value sorts among them depends on the collation, so a fine comb of
// identifiers is sorted together with the common values by the database, and
// each value takes the place between the two teeth it landed between.
func (c *correlatedColumn) identifierPieces(atoms []correlationPiece) ([]correlationPiece, error) {
	if len(atoms) == 0 {
		return spreadAround(c.base, nil), nil
	}

	markers := map[string]float64{}
	values := make([]string, 0, correlationIDMarkers+len(atoms))
	for i := 0; i < correlationIDMarkers; i++ {
		at := float64(i) / correlationIDMarkers
		m := encodeIdentifier(at, c.idWidth)
		markers[m] = at
		values = append(values, m)
	}
	byValue := map[string]correlationPiece{}
	for _, a := range atoms {
		byValue[a.value] = a
		values = append(values, a.value)
	}
	sorted, err := db.SortStrings(c.schema, c.table, c.field.ColumnName, values)
	if err != nil {
		return nil, err
	}

	placed := []correlationPiece{}
	previous := 0.0
	for i, v := range sorted {
		if at, isMarker := markers[v]; isMarker {
			previous = at
			continue
		}
		a, ok := byValue[v]
		if !ok {
			continue
		}
		next := 1.0
		for _, after := range sorted[i+1:] {
			if at, isMarker := markers[after]; isMarker {
				next = at
				break
			}
		}
		a.lo = (previous + next) / 2
		a.hi = a.lo
		a.value = db.EscapeValue(a.value)
		placed = append(placed, a)
	}
	return spreadAround(c.base, placed), nil
}

// poolPieces draws the values a column of a recognisable shape is filled with,
// sorts them with the column's common values, and gives each its share: a
// common value the share it was given, a drawn one the rest in proportion to
// how often the faker came up with it.
func (c *correlatedColumn) poolPieces(fn func() string, atoms []correlationPiece) ([]correlationPiece, error) {
	common := map[string]float64{}
	for _, a := range atoms {
		common[a.value] = a.weight
	}

	draws := min(c.total, correlationPoolSize)
	counts := map[string]int{}
	kept := 0
	for i := int64(0); i < draws; i++ {
		v := strings.ReplaceAll(truncateRunes(fn(), c.maxLength), "'", "")
		if _, isCommon := common[v]; isCommon {
			continue
		}
		counts[v]++
		kept++
	}

	values := make([]string, 0, len(counts)+len(common))
	for v := range counts {
		values = append(values, v)
	}
	for v := range common {
		values = append(values, v)
	}
	sorted, err := db.SortStrings(c.schema, c.table, c.field.ColumnName, values)
	if err != nil {
		return nil, err
	}

	rest := 1.0
	for _, w := range common {
		rest -= w
	}
	rest = max(0, rest)

	pieces := make([]correlationPiece, 0, len(sorted))
	for _, v := range sorted {
		if w, isCommon := common[v]; isCommon {
			pieces = append(pieces, correlationPiece{atom: true, common: true, value: db.EscapeValue(v), weight: w})
			continue
		}
		if kept > 0 {
			pieces = append(pieces, correlationPiece{atom: true, value: v, weight: rest * float64(counts[v]) / float64(kept)})
		}
	}
	if len(counts) < int(draws) {
		log.Info().Str("table", c.table).Str("column", c.field.ColumnName).Int("distinct", len(counts)).
			Msgf("%s.%s is drawn from a sorted pool of %d distinct values, so that it can be written in order", c.table, c.field.ColumnName, len(counts))
	}
	return pieces, nil
}

// normalize drops the empty pieces and scales the rest to add up to one, the
// common values of a column being free to add up to more or less than that.
func (c *correlatedColumn) normalize() {
	pieces := c.pieces[:0]
	total := 0.0
	for _, p := range c.pieces {
		if p.weight > 0 {
			pieces = append(pieces, p)
			total += p.weight
		}
	}
	if len(pieces) == 0 {
		pieces = spreadAround(c.base, nil)
		total = 1
	}
	c.pieces = pieces
	c.starts = make([]float64, len(pieces))
	at := 0.0
	for i := range pieces {
		pieces[i].weight /= total
		c.starts[i] = at
		at += pieces[i].weight
	}
}

// tieShare is the correlation a column shows in random order: the chance that
// two rows hold the same value, which postgres then counts as being in order.
// Padded to a width, only the common values still repeat.
func (c *correlatedColumn) tieShare(padless bool) float64 {
	h := 0.0
	for _, p := range c.pieces {
		if c.ties(p, padless) {
			h += p.weight * p.weight
		}
	}
	return h
}

func (c *correlatedColumn) pieceAt(u float64) int {
	return max(0, sort.Search(len(c.starts), func(i int) bool { return c.starts[i] > u })-1)
}

// ties reports whether every row landing on this piece holds the same value.
func (c *correlatedColumn) ties(p correlationPiece, padless bool) bool {
	return p.atom && (p.common || padless)
}

// sortKey is where a quantile sorts: the value it lands on, and for a range
// the quantile itself, ranges holding no two equal values.
func (c *correlatedColumn) sortKey(u float64, padless bool) float64 {
	i := c.pieceAt(u)
	if c.ties(c.pieces[i], padless) {
		return c.starts[i]
	}
	return u
}

// calibrateOrderedShare finds the share of rows to write in order for the
// correlation postgres measures to be the one asked for, on a sample of the
// size ANALYZE reads. The draws are fixed before searching, so the measured
// correlation only moves with the share being tried.
func (c *correlatedColumn) calibrateOrderedShare(padless bool) float64 {
	n := int(min(c.total, correlationSampleRows))
	rng := rand.New(rand.NewSource(1))
	coins := make([]float64, n)
	randoms := make([]float64, n)
	nulls := make([]float64, n)
	for i := range coins {
		coins[i] = rng.Float64()
		randoms[i] = rng.Float64()
		nulls[i] = rng.Float64()
	}
	keys := make([]float64, 0, n)
	measure := func(q float64) float64 {
		keys = keys[:0]
		for i := range coins {
			u := randoms[i]
			if coins[i] < q {
				position := int64(float64(i) * float64(c.total) / float64(n))
				u = c.orderedQuantile(position)
			}
			if nulls[i] < c.nullShare && !c.pieces[c.pieceAt(u)].common {
				continue
			}
			keys = append(keys, c.sortKey(u, padless))
		}
		return PostgresCorrelation(keys)
	}

	lo, hi := 0.0, 1.0
	atLo, atHi := measure(lo), measure(hi)
	if (c.target-atLo)*(c.target-atHi) > 0 {
		reached := atLo
		share := lo
		if math.Abs(c.target-atHi) < math.Abs(c.target-atLo) {
			reached, share = atHi, hi
		}
		log.Warn().Str("table", c.table).Str("column", c.field.ColumnName).Float64("asked", c.target).Float64("reachable", reached).
			Msgf("%s.%s cannot reach a correlation of %g: with the values it holds, its rows come out between %.3f in random order and %.3f in full order. Getting as close as it can",
				c.table, c.field.ColumnName, c.target, atLo, atHi)
		return share
	}
	// 14 halvings settle the share to within 0.0001, well inside the noise of
	// a correlation ANALYZE measures on 30,000 rows
	for range 14 {
		mid := (lo + hi) / 2
		if (measure(mid)-c.target)*(atHi-atLo) < 0 {
			lo = mid
		} else {
			hi = mid
		}
	}
	return (lo + hi) / 2
}

// orderedPosition is the rank a row written in order takes: its own position,
// or the one mirroring it for a column asked to come out descending.
func (c *correlatedColumn) orderedPosition(position int64) int64 {
	position = min(max(position, 0), c.total-1)
	if c.target < 0 {
		position = c.total - 1 - position
	}
	return position
}

// orderedQuantile is where a row written in order falls in the distribution.
func (c *correlatedColumn) orderedQuantile(position int64) float64 {
	return (float64(c.orderedPosition(position)) + 0.5) / float64(c.total)
}

// fill writes this column into a bulk about to be written at the next free
// position. The returned function moves the position on, and is called once
// the bulk is in: a bulk that failed and is retried is given the same
// positions again. A preview spreads the bulk over the whole table instead and
// moves nothing, which is what a calibration pass needs.
func (c *correlatedColumn) fill(rows []*GetterWrapper, padTo int64, preview bool) func() {
	c.mutex.Lock()
	start, randomUsed := c.next, c.randomUsed
	c.mutex.Unlock()

	ordered := c.orderedShareFor(padTo > 0)

	for i, row := range rows {
		position := start + int64(i)
		if preview {
			position = int64(i) * c.total / int64(max(len(rows), 1))
		}
		// A row drawn NULL keeps its NULL unless it lands on a common value.
		// The correlation does not count it either way.
		null := row.Elem != nil
		if null && !c.hasCommon {
			continue
		}

		inOrder := rand.Float64() < ordered
		var u float64
		switch {
		case c.unique:
			// Rows written in order take the even slots and the others the
			// odd ones, in an order shuffled by a bijection, so that no two
			// rows can land on the same value.
			slots := 2 * float64(c.total)
			var slot float64
			if inOrder {
				slot = 2 * float64(c.orderedPosition(position))
			} else {
				slot = 2*float64(c.perm.at(randomUsed%c.total)) + 1
				randomUsed++
			}
			u = (slot + 0.5) / slots
		case inOrder:
			u = c.orderedQuantile(position)
		default:
			u = rand.Float64()
		}
		if null && !c.pieces[c.pieceAt(u)].common {
			continue
		}
		row.Elem = c.render(u, padTo)
	}

	if preview {
		return func() {}
	}
	end := start + int64(len(rows))
	return func() {
		c.mutex.Lock()
		defer c.mutex.Unlock()
		c.next, c.randomUsed = end, randomUsed
	}
}

// render turns a quantile into the value it stands for.
func (c *correlatedColumn) render(u float64, padTo int64) Getter {
	i := c.pieceAt(u)
	p := c.pieces[i]
	frac := 0.0
	if p.weight > 0 {
		frac = min(max((u-c.starts[i])/p.weight, 0), math.Nextafter(1, 0))
	}
	x := c.base.quantile(p.plo + frac*(p.phi-p.plo))

	switch c.kind {
	case correlatedInt:
		if p.atom {
			return &RandomInt{int64(p.lo)}
		}
		v := math.Floor(x)
		if v >= p.hi {
			v = math.Nextafter(p.hi, math.Inf(-1))
		}
		if v >= math.MaxInt64 {
			return &RandomInt{math.MaxInt64 - 1}
		}
		return &RandomInt{int64(v)}

	case correlatedDecimal:
		if p.atom && p.common {
			// written as it was given, the way the random path injects it
			return &RandomString{db.EscapeValue(p.value)}
		}
		if p.atom {
			x = p.lo
		}
		return &RandomDecimal{c.formatDecimal(x)}

	case correlatedTime:
		// In UTC, where no hour is ever lived twice: written in local time, the
		// hour a clock goes back would hold its values out of order.
		return &RandomDate{time.Unix(int64(math.Floor(x)), 0).UTC()}

	case correlatedID:
		if p.atom {
			return &RandomString{p.value}
		}
		value := encodeIdentifier(x, c.idWidth)
		var b strings.Builder
		b.WriteString(value)
		for b.Len() < correlationIDLength {
			b.WriteByte(correlationIDAlphabet[rand.Intn(len(correlationIDAlphabet))])
		}
		return &RandomString{c.pad(truncateRunes(b.String(), c.maxLength), "", padTo)}

	default:
		if p.common {
			return &RandomString{p.value}
		}
		// Rows padded to a width no longer share their value, so the padding
		// starts with where the row falls among the ones that would have, or
		// it would break their ties at random.
		if padTo <= 0 {
			return &RandomString{p.value}
		}
		return &RandomString{c.pad(p.value, encodeFine(frac), padTo)}
	}
}

// setDecimalBase picks the distribution NewRandomDecimal draws this column
// from, so that writing it in order moves none of its values.
//
// An exact numeric(p,s) is drawn evenly over [0, 10^(p-s)). A float, a double
// or a numeric declared without a precision is drawn as a uniform times a
// whole number below its binary precision: lopsided towards 0, and exactly 0
// whenever that number is, which is an atom of its own holding a share of the
// rows the common values leave.
func (c *correlatedColumn) setDecimalBase(precision, scale sql.NullInt64, atoms []correlationPiece) []correlationPiece {
	if precision.Valid && scale.Valid && precision.Int64 > 0 {
		c.decimalScale = max(scale.Int64, 0)
		c.decimalRange = 1
		if integerDigits := precision.Int64 - c.decimalScale; integerDigits > 0 {
			c.decimalRange = float64(pow10(integerDigits))
		}
		c.base = uniformBase{0, c.decimalRange}
		if c.unique && c.decimalRange*float64(pow10(c.decimalScale)) < 2*float64(c.total) {
			log.Warn().Str("table", c.table).Str("column", c.field.ColumnName).Int64("rows", c.total).
				Msgf("numeric(%d,%d) holds fewer than the %d values a unique column needs to be written in order without repeating", precision.Int64, scale.Int64, 2*c.total)
		}
		return atoms
	}

	c.decimalScale = -1
	if c.unique {
		log.Warn().Str("table", c.table).Str("column", c.field.ColumnName).
			Msg("a float written with six decimals can repeat, unique key or not, written in order or not")
	}
	if !precision.Valid || precision.Int64 <= 0 {
		c.base = uniformBase{0, 1}
		return atoms
	}

	common := 0.0
	for _, a := range atoms {
		common += a.weight
	}
	multipliers := precision.Int64
	zero := correlationPiece{atom: true, value: "0", weight: max(0, 1-common) / float64(multipliers)}
	if multipliers > 1 {
		c.base = newProductBase(multipliers - 1)
	}
	return append(atoms, zero)
}

// formatDecimal writes a value as NewRandomDecimal would, so that it is one
// the column accepts: its integer part below the range, as many digits after
// the point as the scale keeps, and both cut down rather than rounded up past
// what the column holds. Cutting is monotonic, so the order survives it.
func (c *correlatedColumn) formatDecimal(x float64) string {
	if c.decimalScale < 0 {
		return strconv.FormatFloat(max(x, 0), 'f', 6, 64)
	}
	integerPart := min(max(math.Floor(x), 0), c.decimalRange-1)
	if c.decimalScale == 0 {
		return strconv.FormatInt(int64(integerPart), 10)
	}
	digits := min(c.decimalScale, maxDecimalDigits)
	fraction := int64(math.Floor(min(max(x-integerPart, 0), 1) * float64(pow10(digits))))
	fraction = min(max(fraction, 0), pow10(digits)-1)
	return fmt.Sprintf("%d.%0*d", int64(integerPart), digits, fraction)
}

// productBase is U*K, U uniform over [0, 1) and K a whole number drawn evenly
// from 1 to k, which is how a float column is drawn once K = 0 is taken out.
// Its share below x is the average of min(1, x/j) over j; its quantiles have no
// closed form, so they are tabulated once and read back by interpolation.
type productBase struct {
	k     float64
	table []float64
}

const productBaseSteps = 4096

func newProductBase(k int64) *productBase {
	b := &productBase{k: float64(k), table: make([]float64, productBaseSteps+1)}
	for i := range b.table {
		target := float64(i) / productBaseSteps
		lo, hi := 0.0, b.k
		for range 60 {
			mid := (lo + hi) / 2
			if b.cdf(mid) < target {
				lo = mid
			} else {
				hi = mid
			}
		}
		b.table[i] = (lo + hi) / 2
	}
	return b
}

func (b *productBase) bounds() (float64, float64) { return 0, b.k }

func (b *productBase) cdf(x float64) float64 {
	if x <= 0 {
		return 0
	}
	sum := 0.0
	for j := 1.0; j <= b.k; j++ {
		sum += min(1, x/j)
	}
	return sum / b.k
}

func (b *productBase) quantile(p float64) float64 {
	at := min(max(p, 0), 1) * productBaseSteps
	i := min(int(at), productBaseSteps-1)
	return b.table[i] + (at-float64(i))*(b.table[i+1]-b.table[i])
}

// pad writes a value out to a length, as NewFilledString does, starting the
// padding with the given prefix.
func (c *correlatedColumn) pad(value, prefix string, padTo int64) string {
	if padTo <= 0 {
		return value
	}
	length := padTo
	if c.maxLength > 0 && length > c.maxLength {
		length = c.maxLength
	}
	characters := int64(len([]rune(value)))
	var b strings.Builder
	b.WriteString(value)
	for _, r := range prefix {
		if int64(b.Len()) >= length || (c.maxLength > 0 && characters >= c.maxLength) {
			break
		}
		b.WriteRune(r)
		characters++
	}
	for int64(b.Len()) < length && (c.maxLength <= 0 || characters < c.maxLength) {
		b.WriteByte(fillerAlphabet[rand.Intn(len(fillerAlphabet))])
		characters++
	}
	return truncateRunes(b.String(), c.maxLength)
}

// encodeIdentifier writes a position in [0, 1) as the leading characters of
// an identifier, most significant first, so that identifiers sort as their
// positions do.
func encodeIdentifier(at float64, width int) string {
	return encodeWith(correlationIDAlphabet, at, width)
}

func encodeFine(frac float64) string {
	return encodeWith(correlationFineAlphabet, frac, correlationFineWidth)
}

// encodeWith counts in whole numbers: it runs once per row, and math.Pow and
// math.Mod on floats cost more than everything else a row's value takes. The
// widths used keep base^width far below what a float64 holds exactly.
func encodeWith(alphabet string, at float64, width int) string {
	base := uint64(len(alphabet))
	steps := uint64(1)
	for range width {
		steps *= base
	}
	n := uint64(min(max(at, 0), math.Nextafter(1, 0)) * float64(steps))
	n = min(n, steps-1)
	out := make([]byte, width)
	for i := width - 1; i >= 0; i-- {
		out[i] = alphabet[n%base]
		n /= base
	}
	return string(out)
}

// correlatedTimeLayouts are the ways a common value of a timestamp column can
// be written in a statistics export or on the command line.
var correlatedTimeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999-07:00",
	"2006-01-02 15:04:05.999999-07",
	"2006-01-02 15:04:05.999999",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

func parseCorrelatedTime(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	for _, layout := range correlatedTimeLayouts {
		if t, err := time.Parse(layout, v); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.Errorf("cannot read %q as a time", v)
}

// PostgresCorrelation is pg_stats.correlation as ANALYZE computes it over a
// sample, keys[i] being the value of the i-th sampled row in physical order:
// the Pearson correlation between where each row sorts and where it sits,
// equal values sorting by where they sit (compute_scalar_stats in
// src/backend/commands/analyze.c).
func PostgresCorrelation(keys []float64) float64 {
	n := len(keys)
	if n < 2 {
		return 0
	}

	// A bucket sort rather than a comparison sort: the search runs this a
	// dozen times per column over ANALYZE's 30,000 rows, and the keys are
	// spread over a known range. Rows are dropped into their bucket in
	// position order, so the ones holding equal values already sit by
	// position, as postgres orders them, and only a bucket holding distinct
	// values out of order is sorted.
	lo, hi := slices.Min(keys), slices.Max(keys)
	buckets := make([]int, n)
	if hi > lo {
		for i, k := range keys {
			buckets[i] = min(int((k-lo)/(hi-lo)*float64(n)), n-1)
		}
	}
	starts := make([]int, n+1)
	for _, b := range buckets {
		starts[b+1]++
	}
	for b := 1; b <= n; b++ {
		starts[b] += starts[b-1]
	}
	order := make([]int, n)
	next := slices.Clone(starts[:n])
	for i, b := range buckets {
		order[next[b]] = i
		next[b]++
	}
	byKey := func(a, b int) int { return cmp.Compare(keys[a], keys[b]) }
	for b := 0; b < n; b++ {
		if bucket := order[starts[b]:starts[b+1]]; !slices.IsSortedFunc(bucket, byKey) {
			slices.SortStableFunc(bucket, byKey)
		}
	}

	var xysum float64
	for rank, position := range order {
		xysum += float64(rank) * float64(position)
	}
	fn := float64(n)
	xsum := (fn - 1) * fn / 2
	x2sum := (fn - 1) * fn * (2*fn - 1) / 6
	return (fn*xysum - xsum*xsum) / (fn*x2sum - xsum*xsum)
}

// feistel is a bijection of [0, n), so the rows written out of order can be
// given distinct slots without remembering which ones were already taken.
type feistel struct {
	n    uint64
	half uint
	mask uint64
	keys [4]uint64
}

func newFeistel(n int64, seed uint64) *feistel {
	bits := uint(2)
	for uint64(1)<<bits < uint64(n) {
		bits++
	}
	if bits%2 == 1 {
		bits++
	}
	f := &feistel{n: uint64(n), half: bits / 2}
	f.mask = uint64(1)<<f.half - 1
	for i := range f.keys {
		seed = splitmix64(seed)
		f.keys[i] = seed
	}
	return f
}

// at walks the cycle until it lands back in range: the network permutes the
// next power of four, at most four times larger than n.
func (f *feistel) at(i int64) int64 {
	x := uint64(i)
	for {
		l, r := x>>f.half, x&f.mask
		for _, k := range f.keys {
			l, r = r, l^(splitmix64(r^k)&f.mask)
		}
		x = l<<f.half | r
		if x < f.n {
			return int64(x)
		}
	}
}

func splitmix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}
