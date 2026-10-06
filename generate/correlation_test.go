package generate

import (
	"database/sql"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Percona-Lab/random-data-load/db"
	"github.com/Percona-Lab/random-data-load/frequency"
)

func TestPostgresCorrelation(t *testing.T) {
	n := 10000
	ascending := make([]float64, n)
	descending := make([]float64, n)
	coin := make([]float64, n)
	for i := range ascending {
		ascending[i] = float64(i)
		descending[i] = float64(n - i)
		coin[i] = float64((i * 7919) % 2) // two values, evenly mixed
	}
	cases := []struct {
		name string
		keys []float64
		want float64
	}{
		{"ascending", ascending, 1},
		{"descending", descending, -1},
		// equal values sort by position, so two values in random order read
		// as half correlated: the sum of the squared frequencies
		{"two values mixed", coin, 0.5},
	}
	for _, c := range cases {
		if got := PostgresCorrelation(c.keys); math.Abs(got-c.want) > 0.01 {
			t.Errorf("%s: got %.4f, want %.4f", c.name, got, c.want)
		}
	}
}

// fillColumn writes a column out in bulks, as a run would, and returns the
// sort key of every row in physical order.
func fillColumn(t *testing.T, c *correlatedColumn, bulk int) []float64 {
	t.Helper()
	keys := make([]float64, 0, c.total)
	for written := int64(0); written < c.total; {
		size := min(int64(bulk), c.total-written)
		rows := make([]*GetterWrapper, size)
		for i := range rows {
			rows[i] = &GetterWrapper{}
		}
		c.fill(rows, 0, false)()
		for _, row := range rows {
			switch v := row.Elem.(type) {
			case *RandomInt:
				keys = append(keys, float64(v.value))
			case *RandomDate:
				keys = append(keys, float64(v.value.Unix()))
			case *RandomDecimal:
				f, err := strconv.ParseFloat(v.text, 64)
				if err != nil {
					t.Fatalf("decimal %q does not read back: %v", v.text, err)
				}
				keys = append(keys, f)
			case *RandomString:
				// a common value, quoted as the random path injects it
				f, _ := strconv.ParseFloat(strings.Trim(v.value, "'"), 64)
				keys = append(keys, f)
			default:
				t.Fatalf("unexpected value %T", row.Elem)
			}
		}
		written += size
	}
	return keys
}

func newTestColumn(t *testing.T, dataType string, target float64, rows int64, unique bool, freq frequency.Frequency) *correlatedColumn {
	t.Helper()
	return newTestColumnWithNulls(t, dataType, target, rows, unique, freq, 0)
}

func newTestColumnWithNulls(t *testing.T, dataType string, target float64, rows int64, unique bool, freq frequency.Frequency, nullShare float64) *correlatedColumn {
	t.Helper()
	table := &db.Table{Schema: "public", Name: "t"}
	if unique {
		table.UniqueKeys = [][]string{{"c"}}
	}
	minTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	maxTime := minTime.AddDate(1, 0, 0)
	c, err := newCorrelatedColumn(table, db.Field{ColumnName: "c", DataType: dataType}, target, rows, freq, nullShare, &minTime, &maxTime, 255)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCorrelatedColumnReachesItsTarget(t *testing.T) {
	categorical := frequency.Frequency{IndexValues: []string{"1", "2", "3"}, IndexFrequencies: []float64{0.7, 0.2, 0.1}}
	cases := []struct {
		name     string
		dataType string
		target   float64
		unique   bool
		freq     frequency.Frequency
	}{
		{"integer in order", "bigint", 1, false, frequency.Frequency{}},
		{"integer in random order", "bigint", 0, false, frequency.Frequency{}},
		{"integer halfway", "int", 0.5, false, frequency.Frequency{}},
		{"integer descending", "int", -0.9, false, frequency.Frequency{}},
		{"timestamp", "timestamp", 0.95, false, frequency.Frequency{}},
		// in random order this column reads 0.54 already, so 0.6 takes far
		// fewer ordered rows than 60%
		{"three common values", "int", 0.6, false, categorical},
		{"common values on a range", "int", 0.8, false, frequency.Frequency{IndexValues: []string{"42"}, IndexFrequencies: []float64{0.3}}},
		{"unique integer", "int", 0.7, true, frequency.Frequency{}},
		{"unique timestamp descending", "timestamp", -1, true, frequency.Frequency{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestColumn(t, tc.dataType, tc.target, 50000, tc.unique, tc.freq)
			keys := fillColumn(t, c, 1000)
			got := PostgresCorrelation(keys)
			t.Logf("correlation %.4f, asked for %.4f, ordered share %.4f", got, tc.target, c.orderedShareFor(false))
			if math.Abs(got-tc.target) > 0.03 {
				t.Errorf("correlation %.4f, asked for %.4f", got, tc.target)
			}
			if tc.unique {
				sorted := slices.Clone(keys)
				slices.Sort(sorted)
				if len(slices.Compact(sorted)) != len(keys) {
					t.Errorf("a unique column repeated a value")
				}
			}
		})
	}
}

// The share of each common value has to survive being put in order.
func TestCorrelatedColumnKeepsItsFrequencies(t *testing.T) {
	c := newTestColumn(t, "int", 1, 20000, false, frequency.Frequency{IndexValues: []string{"7", "9"}, IndexFrequencies: []float64{0.5, 0.25}})
	keys := fillColumn(t, c, 1000)
	counts := map[float64]int{}
	for _, k := range keys {
		counts[k]++
	}
	for value, want := range map[float64]float64{7: 0.5, 9: 0.25} {
		if got := float64(counts[value]) / float64(len(keys)); math.Abs(got-want) > 0.01 {
			t.Errorf("value %v on %.3f of the rows, want %.3f", value, got, want)
		}
	}
}

// The NULLs are drawn on the rows the common values leave, as they are for a
// column written at random, so both shares come out as an export measured
// them, and the correlation over what is not NULL is still the one asked for.
func TestCorrelatedColumnNullsAndCommonValues(t *testing.T) {
	const rows = 50000
	// what --stat-file makes of null_frac 0.1 next to common values on 0.6
	nullShare := 0.1 / (1 - 0.6)
	c := newTestColumnWithNulls(t, "int", 0.9, rows, false, frequency.Frequency{IndexValues: []string{"42"}, IndexFrequencies: []float64{0.6}}, nullShare)

	keys := []float64{}
	nulls, common := 0, 0
	for written := 0; written < rows; written += 1000 {
		bulk := make([]*GetterWrapper, 1000)
		for i := range bulk {
			bulk[i] = &GetterWrapper{}
			if rand.Float64() < nullShare {
				bulk[i].Elem = &Null{}
			}
		}
		c.fill(bulk, 0, false)()
		for _, row := range bulk {
			switch v := row.Elem.(type) {
			case *Null:
				nulls++
			case *RandomInt:
				if v.value == 42 {
					common++
				}
				keys = append(keys, float64(v.value))
			}
		}
	}
	if got := float64(nulls) / rows; math.Abs(got-0.1) > 0.01 {
		t.Errorf("NULL on %.3f of the rows, want 0.1", got)
	}
	if got := float64(common) / rows; math.Abs(got-0.6) > 0.01 {
		t.Errorf("42 on %.3f of the rows, want 0.6", got)
	}
	if got := PostgresCorrelation(keys); math.Abs(got-0.9) > 0.03 {
		t.Errorf("correlation %.4f, asked for 0.9", got)
	}
}

// A bulk that failed is written again at the positions it was given.
func TestCorrelatedColumnRetryKeepsPositions(t *testing.T) {
	c := newTestColumn(t, "bigint", 1, 1000, false, frequency.Frequency{})
	first := []*GetterWrapper{{}, {}}
	c.fill(first, 0, false) // never committed
	second := []*GetterWrapper{{}, {}}
	c.fill(second, 0, false)()
	for i := range first {
		if first[i].Elem.String() != second[i].Elem.String() {
			t.Errorf("row %d: %s then %s, a retried bulk moved", i, first[i].Elem, second[i].Elem)
		}
	}
	if c.next != 2 {
		t.Errorf("next position %d after one bulk of 2", c.next)
	}
}

// A NULL takes its position and is left alone.
func TestCorrelatedColumnLeavesNulls(t *testing.T) {
	c := newTestColumn(t, "bigint", 1, 1000, false, frequency.Frequency{})
	rows := []*GetterWrapper{{}, {Elem: &Null{}}, {}}
	c.fill(rows, 0, false)()
	if _, null := rows[1].Elem.(*Null); !null {
		t.Errorf("a NULL was overwritten with %s", rows[1].Elem)
	}
}

func TestFeistelIsABijection(t *testing.T) {
	for _, n := range []int64{1, 2, 3, 17, 1000, 4097} {
		f := newFeistel(n, 42)
		seen := make([]bool, n)
		for i := int64(0); i < n; i++ {
			v := f.at(i)
			if v < 0 || v >= n || seen[v] {
				t.Fatalf("n=%d: %d maps to %d, out of range or taken twice", n, i, v)
			}
			seen[v] = true
		}
	}
}

func TestEncodeIdentifierSortsAsItsPosition(t *testing.T) {
	previous := ""
	for i := 0; i < 5000; i++ {
		s := encodeIdentifier(float64(i)/5000, 6)
		if s <= previous {
			t.Fatalf("%q at %d does not sort after %q", s, i, previous)
		}
		previous = s
	}
}

func newDecimalTestColumn(t *testing.T, dataType string, precision, scale sql.NullInt64, target float64, rows int64, freq frequency.Frequency) *correlatedColumn {
	t.Helper()
	minTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	maxTime := minTime.AddDate(1, 0, 0)
	field := db.Field{ColumnName: "c", DataType: dataType, NumericPrecision: precision, NumericScale: scale}
	c, err := newCorrelatedColumn(&db.Table{Schema: "public", Name: "t"}, field, target, rows, freq, 0, &minTime, &maxTime, 255)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func valid(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }

func TestCorrelatedDecimalReachesItsTarget(t *testing.T) {
	cases := []struct {
		name             string
		dataType         string
		precision, scale sql.NullInt64
		target           float64
		freq             frequency.Frequency
	}{
		{"numeric(10,2) in order", "decimal", valid(10), valid(2), 1, frequency.Frequency{}},
		{"numeric(10,2) halfway", "decimal", valid(10), valid(2), 0.5, frequency.Frequency{}},
		{"numeric(4,0) descending", "decimal", valid(4), valid(0), -0.8, frequency.Frequency{}},
		{"numeric(10,2) around a common value", "decimal", valid(10), valid(2), 0.9, frequency.Frequency{IndexValues: []string{"9.99"}, IndexFrequencies: []float64{0.3}}},
		{"double precision", "double", valid(53), sql.NullInt64{}, 0.9, frequency.Frequency{}},
		{"mysql float", "float", valid(12), sql.NullInt64{}, 0.7, frequency.Frequency{}},
		{"unconstrained numeric", "decimal", sql.NullInt64{}, sql.NullInt64{}, 0.95, frequency.Frequency{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newDecimalTestColumn(t, tc.dataType, tc.precision, tc.scale, tc.target, 50000, tc.freq)
			keys := fillColumn(t, c, 1000)
			got := PostgresCorrelation(keys)
			t.Logf("correlation %.4f, asked for %.4f, ordered share %.4f", got, tc.target, c.orderedShareFor(false))
			if math.Abs(got-tc.target) > 0.03 {
				t.Errorf("correlation %.4f, asked for %.4f", got, tc.target)
			}
		})
	}
}

// Written in order, a float keeps the distribution the random path draws it
// from: lopsided towards 0, and exactly 0 on one row in precision.
func TestCorrelatedFloatKeepsItsDistribution(t *testing.T) {
	const rows = 100000
	c := newDecimalTestColumn(t, "double", valid(53), sql.NullInt64{}, 1, rows, frequency.Frequency{})
	ordered := fillColumn(t, c, 1000)

	random := make([]float64, rows)
	for i := range random {
		f, _ := strconv.ParseFloat(NewRandomDecimal(valid(53), sql.NullInt64{}).text, 64)
		random[i] = f
	}

	zeros := func(values []float64) float64 {
		n := 0
		for _, v := range values {
			if v == 0 {
				n++
			}
		}
		return float64(n) / float64(len(values))
	}
	quantile := func(values []float64, q float64) float64 {
		sorted := slices.Clone(values)
		slices.Sort(sorted)
		return sorted[int(q*float64(len(sorted)-1))]
	}

	if got, want := zeros(ordered), zeros(random); math.Abs(got-want) > 0.005 {
		t.Errorf("exactly 0 on %.4f of the rows, the random path has %.4f", got, want)
	}
	for _, q := range []float64{0.25, 0.5, 0.9} {
		got, want := quantile(ordered, q), quantile(random, q)
		if math.Abs(got-want) > 0.05*max(want, 1) {
			t.Errorf("quantile %.2f at %.3f, the random path has %.3f", q, got, want)
		}
	}
}

// Cut down rather than rounded: the top of a numeric(5,2) is 999.99, and a
// value rounded up to 1000.00 would be refused.
func TestCorrelatedDecimalStaysInRange(t *testing.T) {
	c := newDecimalTestColumn(t, "decimal", valid(5), valid(2), 1, 1000, frequency.Frequency{})
	for _, u := range []float64{0, 0.5, math.Nextafter(1, 0)} {
		got := c.render(u, 0).String()
		f, err := strconv.ParseFloat(got, 64)
		if err != nil || f < 0 || f > 999.99 || !strings.Contains(got, ".") || len(got[strings.Index(got, ".")+1:]) != 2 {
			t.Errorf("u=%g wrote %q, outside of numeric(5,2)", u, got)
		}
	}
	if got := c.render(math.Nextafter(1, 0), 0).String(); got != "999.99" {
		t.Errorf("the top of the range is %q, want 999.99", got)
	}
}

// The common value is written as it was given, and keeps its share.
func TestCorrelatedDecimalKeepsCommonValues(t *testing.T) {
	c := newDecimalTestColumn(t, "decimal", valid(10), valid(2), 1, 20000, frequency.Frequency{IndexValues: []string{"9.99"}, IndexFrequencies: []float64{0.4}})
	common := 0
	for written := 0; written < 20000; written += 1000 {
		bulk := make([]*GetterWrapper, 1000)
		for i := range bulk {
			bulk[i] = &GetterWrapper{}
		}
		c.fill(bulk, 0, false)()
		for _, row := range bulk {
			if v, ok := row.Elem.(*RandomString); ok && v.value == "9.99" {
				common++
			}
		}
	}
	if got := float64(common) / 20000; math.Abs(got-0.4) > 0.01 {
		t.Errorf("9.99 on %.3f of the rows, want 0.4", got)
	}
}

// BenchmarkPostgresCorrelation is one step of the calibration search: a
// sample of the size ANALYZE reads, a third of it tied on a few values.
func BenchmarkPostgresCorrelation(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	keys := make([]float64, correlationSampleRows)
	for i := range keys {
		if rng.Float64() < 0.3 {
			keys[i] = float64(rng.Intn(5))
		} else {
			keys[i] = rng.Float64()
		}
	}
	b.ResetTimer()
	for b.Loop() {
		PostgresCorrelation(keys)
	}
}

// BenchmarkCorrelatedColumnSetup is what a column with common values costs
// before its first row: building its pieces and finding its ordered share.
func BenchmarkCorrelatedColumnSetup(b *testing.B) {
	freq := frequency.Frequency{IndexValues: []string{"1", "2", "3", "4", "5"}, IndexFrequencies: []float64{0.4, 0.3, 0.2, 0.07, 0.03}}
	minTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	maxTime := minTime.AddDate(1, 0, 0)
	for b.Loop() {
		c, err := newCorrelatedColumn(&db.Table{Name: "t"}, db.Field{ColumnName: "c", DataType: "int"}, 0.8, 100000, freq, 0, &minTime, &maxTime, 255)
		if err != nil {
			b.Fatal(err)
		}
		c.fill([]*GetterWrapper{{}}, 0, true)
	}
}

// sortedCorrelation is the formula with a plain comparison sort, which the
// bucket sort has to agree with exactly.
func sortedCorrelation(keys []float64) float64 {
	n := len(keys)
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool {
		ka, kb := keys[order[a]], keys[order[b]]
		if ka != kb {
			return ka < kb
		}
		return order[a] < order[b]
	})
	var xysum float64
	for rank, position := range order {
		xysum += float64(rank) * float64(position)
	}
	fn := float64(n)
	xsum := (fn - 1) * fn / 2
	x2sum := (fn - 1) * fn * (2*fn - 1) / 6
	return (fn*xysum - xsum*xsum) / (fn*x2sum - xsum*xsum)
}

func TestPostgresCorrelationMatchesASort(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	shapes := map[string]func(i, n int) float64{
		"distinct":   func(i, n int) float64 { return rng.Float64() },
		"few values": func(i, n int) float64 { return float64(rng.Intn(3)) },
		"one value":  func(i, n int) float64 { return 4 },
		"ties among a range": func(i, n int) float64 {
			if rng.Float64() < 0.4 {
				return 0.25
			}
			return rng.Float64()
		},
		"partly ordered": func(i, n int) float64 {
			if rng.Float64() < 0.7 {
				return float64(i)
			}
			return rng.Float64() * float64(n)
		},
		"clustered": func(i, n int) float64 { return 1e-9*rng.Float64() + float64(rng.Intn(2))*1e6 },
	}
	for name, shape := range shapes {
		for _, n := range []int{2, 3, 50, 5000} {
			keys := make([]float64, n)
			for i := range keys {
				keys[i] = shape(i, n)
			}
			want := sortedCorrelation(keys)
			if got := PostgresCorrelation(keys); got != want && !(math.IsNaN(got) && math.IsNaN(want)) {
				t.Errorf("%s, %d rows: %v, a sort gives %v", name, n, got, want)
			}
		}
	}
}
