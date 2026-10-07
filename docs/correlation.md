# How `--correlation` works

This explains the algorithm behind `--correlation`: how a column is written so
that postgres measures the `pg_stats.correlation` asked for, without changing
which values the column holds. The code is in `generate/correlation.go`. The
command-line side is in `cmd/run.go` (`checkCorrelations`,
`correlationsFromStats`) and `cmd/verify.go` (`checkCorrelations`).

## 1. What is being reproduced

`pg_stats.correlation` measures how closely a column's values follow the order
the rows sit in on disk, from -1 (exactly backwards) to 1 (exactly in order).
`cost_index` interpolates an index scan's I/O cost between two bounds on the
square of it:

```
max_IO_cost = one page read per row fetched      (random order)
min_IO_cost = one page read per page touched     (perfect order)
run_cost    = max_IO_cost + correlation² × (min_IO_cost − max_IO_cost)
```

Generated at random, every column comes out at about 0, whereas a `created_at` or
an order number in a real table usually sits near 1. Here is the same index
scan, forced, over two weeks of a year of `orders` (500k rows):

| `--correlation` | measured | `Index Scan using orders_created_at_idx` |
|---|---|---|
| (none) | -0.007 | cost=0.42..23577.56 |
| 0.5 | 0.503 | cost=0.42..17553.95 |
| 0.9 | 0.901 | cost=0.42..5172.72 |
| 1 | 1.000 | cost=0.42..851.56 |

Left to choose, the planner switched from a parallel sequential scan to that
index scan at 1.

### How postgres computes it

`compute_scalar_stats` in `src/backend/commands/analyze.c` works on the rows
ANALYZE sampled (30,000 at the default statistics target), in physical order:

1. it sorts them by value, and **breaks ties between equal values by physical
   position**;
2. it computes the Pearson correlation between each row's rank in that sort and
   its physical position.

Step 1's tie-breaking matters a great deal below (section 5).
`PostgresCorrelation` reimplements this formula, so the code can measure what
postgres would see without a database.

## 2. Why sorting each bulk is not enough

The tool inserts in bulks of `--bulk-size` rows. The obvious idea is to draw a
bulk's values and sort them before writing. It does not work. Each bulk draws
over the whole range of values, so the table becomes a sawtooth: ordered inside
each bulk, unrelated between bulks. Simulated with postgres' formula, 200k rows,
bulks of 1000:

| strategy | `pg_stats.correlation` |
|---|---|
| each bulk draws over the whole range, then is sorted | **0.0036** (≈ bulk size / rows) |
| bulk *k* draws only from quantiles [k/K, (k+1)/K), then is sorted | **1.0** |
| correlation 1, bulks reaching the table out of order across 3 workers | 0.99992 |

To be ordered across the whole table, a row's value has to depend on its
position in the **whole table**, not just within its bulk. The last row also shows that
workers finishing out of order barely matter for the global figure, as long as
the table is much larger than workers × bulk size.

## 3. The design: a quantile per row, a value per quantile

Each row gets a **quantile** *u* in [0, 1). The column's **inverse
distribution** turns *u* into a value. The two halves are independent:

- **how *u* is chosen decides the correlation.** For a share *q* of the rows
  (the ordered rows), *u* is the row's own position over the table's row
  count: `u = (position + 0.5) / N`, or its mirror `1 − …` for a negative
  target. The other rows get a random *u*. Because both halves are spread evenly
  over [0, 1), mixing them doesn't change the distribution, and Pearson
  correlation comes out at exactly *q* when values never repeat. Simulated:
  *q* = 0.3, 0.7, 0.95 measured 0.2999, 0.6986, 0.9499.
- **how *u* becomes a value decides the distribution.** Common values keep their
  frequencies, NULLs their fraction, and ranges their shape.

The rest of this document covers how each half is built.

## 4. A column's distribution: pieces

At setup, `newCorrelatedColumn` builds the column's distribution as a list of
**pieces in sort order**. A piece is a `correlationPiece`:

- an **atom**: one exact value holding a share of the rows (`weight`). It is
  either a *common* value (`common: true`, from `--stat-file`,
  `--values-freq-map` or a query literal) or a value drawn from a pool (see
  below);
- a **range** `[lo, hi)` holding its share of the rows, spread the way the
  column's base distribution spreads values. It also stores `plo`/`phi`, the
  share of the base distribution below `lo` and below `hi`.

`normalize` scales the weights to add up to 1 and builds `starts`, the
cumulative weight before each piece. Finding the piece *u* falls in is then a
binary search (`pieceAt`).

### `spreadAround`: laying common values out along a range

`spreadAround(base, atoms)` sorts the common values by position, then walks the
range from start to end. Before each common value, it emits a range covering the
gap since the previous one, then emits the common value itself. Each range is
weighted by `rest × (base.cdf(to) − base.cdf(from))`, where `rest` is the share
the common values leave.

Example with a uniform base over `[0, 1000)`, `42` on 30% of rows, `700` on 10%,
so `rest = 0.60`:

| piece | covers | weight | starts at |
|---|---|---|---|
| range | 0 … 41 | 0.60 × 42/1000 = **0.0252** | 0 |
| atom | 42 | **0.30** | 0.0252 |
| range | 42 … 699 | 0.60 × 658/1000 = **0.3948** | 0.3252 |
| atom | 700 | **0.10** | 0.72 |
| range | 700 … 999 | 0.60 × 300/1000 = **0.18** | 0.82 |

The uniform part keeps the same density everywhere (0.06% of rows per unit of
value). It is exactly the random path's uniform draw, cut into stretches around
the common values.

Why not "uniform range plus common values placed anywhere": the order has to
match **value** order. If 42 came after the whole range, its rows would sit in
the table after rows holding 999. Postgres sorts 42 first, so the correlation
would collapse.

Edge cases the walk handles:

- **a common value outside the range** (a `-5`, a timestamp before
  `--min-generated-time`) is clamped to the edge. The range before it is empty,
  so it simply comes first, and it still sorts correctly.
- **two common values at the same position** leave a gap of width 0, which is
  skipped.
- **common values covering 100% or more of the rows** leave `rest = 0`: no
  ranges, a purely categorical column. `normalize` rescales the weights.
- the walk only moves forward (`cursor = max(cursor, at)`), so no range runs
  backwards.

For an `int` column the range is `[0, 2³¹)`, so a common value like 42 sits at
the very start, and the range before it weighs about 10⁻⁸. At correlation 1 the
table opens with the plateau of 42s and then climbs through large integers. A
timestamp behaves more naturally: a common date falls inside the generated time
window, at its proper place in time.

### Base distributions

`correlationBase` is the distribution the random path draws a value from outside
the common values: `bounds()`, `cdf(x)` and `quantile(p)`. A range is read back
as `base.quantile(plo + frac × (phi − plo))`, where `frac` is how far into the
piece *u* falls.

- **`uniformBase`**: integers, timestamps, exact numerics and identifiers.
- **`productBase`**: `float`, `double precision`, `real` and unconstrained
  `numeric` columns, so that writing them in order changes none of their values.
  `NewRandomDecimal` draws these as `U × K`: a uniform fraction times a whole
  number below the column's binary precision (53 for a postgres double, 24 for a
  `real`, 12 for a MySQL `FLOAT`). That distribution leans heavily towards 0:
  - `K = 0` happens on one row in *precision* and gives exactly 0. That is a
    point mass, added as an atom of its own (not a common one), holding
    `rest / precision`;
  - for `K ≥ 1` the share below *x* is the average of `min(1, x/j)` over
    `j = 1…k`. It has no closed-form inverse, so `newProductBase` tabulates
    4,096 quantiles by bisection once and reads them back by linear
    interpolation.

### Per type

| column | kind | how *u* becomes a value |
|---|---|---|
| `smallint` … `bigint` | `correlatedInt` | `floor` over the range, clamped below `hi` and below the bigint limit |
| `date`, `datetime`, `timestamp` | `correlatedTime` | Unix seconds over `--min/--max-generated-time`, written in **UTC**, so the hour clocks go back in autumn cannot repeat values out of order |
| `numeric(p,s)`, `decimal(p,s)` | `correlatedDecimal` | over `[0, 10^(p−s))` with `s` digits, **cut, not rounded**, so the top of a `numeric(5,2)` is `999.99`, never `1000.00` (`formatDecimal`) |
| `float`, `double`, `real`, unconstrained `numeric` | `correlatedDecimal` | `productBase`, written with six decimals as the random path does |
| free text (`code`, the default text column, any unique text) | `correlatedID` | the position is written into the first characters of an identifier |
| text shaped by its name (`city`, `email`, …) | `correlatedPool` | a value picked from a sorted pool |

**Identifiers** (`identifierPieces`, `encodeIdentifier`). The coordinate is
written in base 31, using gofakeit's own ID alphabet with its repeated `g`
removed (`23456789abcdefghjkmnpqrstuvwxyz`), most significant digit first. The
rest is filled randomly up to 20 characters, so the value looks like any other
generated ID. Digits then lowercase letters sort the same way under C and the
usual glibc and ICU locales. To place a common value such as `'pg'` among
identifiers, Go would need to know the column's collation. Instead, 1,024
evenly spaced marker identifiers are sorted together with the common values by
the database (`db.SortStrings`, one `ORDER BY v COLLATE …` per column). Each
common value takes the coordinate halfway between its two neighbouring markers.

**Pools** (`poolPieces`). A name or an email cannot be made to sort where it is
wanted. Instead:

1. up to 20,000 values are drawn from the faker, counting how often each comes up;
2. they are sorted together with the common values, again by the database;
3. every value becomes an atom: a common value keeps its frequency, and a drawn
   one gets its share of the rest in proportion to how often the faker produced
   it.

The faker's own skew is kept: a frequent first name stays frequent. The cost is
a cap of 20,000 distinct values for the column while it is correlated.

## 5. Repeated values and the ordered share

### The floor

Because postgres puts equal values in position order (section 1), a column with
repeated values **already reads as correlated in random order**. Inside a group
of equal values, rank and position rise together. Between groups, random order
gives no relationship. A group holding a share *w* of the rows contributes about
*w²*, so in random order the column reads about **Σ w²**. `tieShare` computes
this. Simulated against postgres' formula:

| column in random order | Σ w² | measured |
|---|---|---|
| 50/50 | 0.50 | 0.4994 |
| four values at 25% | 0.25 | 0.2506 |
| 70/20/10 | 0.54 | 0.5393 |
| a range, every value distinct | 0 | ≈ 0 |

"Floor" is loose wording: it is the correlation at *q* = 0, the starting point.
A positive target cannot go below it with this mechanism. A negative target
goes below it, because the ordered rows are then written descending.

So the share of ordered rows cannot simply be |target|. Asking for 0.6 on a
70/20/10 column and writing 60% of rows in order would overshoot, since random
order already gives 0.54. A closed form, `q = (ρ − H)/(1 − H)` with H the floor,
gave 0.614 for a 0.6 target, which is close but not exact. So the share is
searched for instead.

### When the search is skipped

If the floor is at most **0.0001**, the share is taken to be |target|, with no
search. Skipping is off by at most about the floor, and ANALYZE's own sample of
30,000 rows wobbles by about 1/√30000 ≈ 0.006 between runs, 60 times more. The
0.0001 is a judgement call, not something derived. Examples:

- integer or timestamp with no common values: no atoms, floor 0, no search;
- integer with 42 at 60% and 7 at 15%: 0.36 + 0.0225 ≈ 0.38, search;
- a `city` column from the pool (a few hundred cities): about 1/300 ≈ 0.003,
  search;
- unique columns: no value repeats, no search.

### The search (`calibrateOrderedShare`)

The search simulates a 30,000-row sample, the size ANALYZE reads, spread over
the table's positions, and measures it with `PostgresCorrelation`:

- all random draws (which rows are ordered, the random quantiles, which rows are
  NULL) are made **once, up front**. The measured correlation then moves only
  with the share being tried, which bisection needs.
- the generator uses a **fixed seed** (`rand.NewSource(1)`). That generator never
  writes a value to the table; it only estimates one number, and the same flags
  give the same share on every run, so two runs' logs can be compared. A
  variable seed would not make the estimate more accurate: a 30,000-row sample
  carries about ±0.006 of error either way. A fixed seed makes that a constant
  offset rather than a different one each run. Inserted rows use the global,
  clock-seeded generator.
- **14 rounds of bisection** settle the share to within 0.0001.
- a target out of reach, such as 0.2 on a column whose floor is 0.54, is warned
  about, and the closest reachable share is used.

### Two shares, searched lazily

Padding a value to a row width makes it distinct, so it stops tying. Common
values are never padded, so they always tie (`ties`). That gives two shares:

- `orderedTied`, for values that are not padded;
- `orderedDistinct`, for values padded to a width target. Only a text column
  aimed at a row width ever needs it.

Each is an `orderedShare` behind a `sync.Once`, searched the first time `fill`
needs it (`orderedShareFor`). Most columns search once.

## 6. Writing a bulk (`fill`, `render`)

`Insert.fillCorrelated` calls `fill` **inside `insertMutex`**, after the bulk was
generated and before it is rendered into an INSERT. The correlated columns are
left empty while the bulk is generated (`generateFieldsRow` only decides their
NULLs at that point).

1. **Read the state without committing it.** `next` (the next physical position)
   and `randomUsed` (how many unique-column rows took a random slot) are copied
   locally.
2. **For each row**, at position `start + i`:
   - **NULLs work the way the random path does.** There, `Null` is a
     *conditional* probability (`null_frac / (1 − Σ common)`, see
     `mergeNullFraction`), and an injected common value overrides a NULL. So *u*
     is computed even for a row already drawn NULL. If it lands on a common
     value, the value wins; otherwise the NULL stays. Without this, a dump with
     `null_frac` 0.10 came out at 0.40.
   - **choose *u***: ordered (`orderedQuantile(position)`), random
     (`rand.Float64()`), or, for a unique column, a slot (below).
   - **`render(u)`** finds the piece and turns *u* into a getter.
3. **Return a commit function** that sets `next` and `randomUsed` to their new
   values. `Insert.insert` calls it only after the INSERT succeeded. A bulk that
   failed and is retried is filled again from the same positions.

Because positions are handed out when a bulk takes the lock, whichever bulk is
written next gets the next positions, whatever order the workers finished
generating in. No ticket ordering is needed.

A **preview** (`preview = true`) spreads the bulk over the whole table and
commits nothing. The row-width calibration uses it to measure correlated values
without moving the cursor.

### Unique columns

Mixing in random rows would make values collide. Instead there are 2N slots:

- an ordered row takes the even slot `2 × position`;
- a random row takes the odd slot `2 × perm(j) + 1`, where *j* counts the random
  rows and `perm` is a **Feistel network**: a bijection of [0, N), so no two
  random rows share a slot either, and nothing has to remember which ones were
  used.

`feistel` runs 4 rounds over the next power of four above N, with `splitmix64`
as the round function. A result outside [0, N) is run through again until it
falls inside ("cycle walking"), which keeps it a bijection on [0, N).

### Padding

`pad` follows `NewFilledString`'s rules: lengths are counted in bytes, the
column's limit in characters. A pool value is padded starting with
`encodeFine(frac)`, its position among the rows sharing that value, written in
`0-9a-z`. Otherwise the padding would break those ties at random and lower the
correlation. Common values are never padded. The prefix is only computed when
the value is padded.

## 7. What the table looks like

These were generated with the real code: the example column from section 4,
100k rows. Each plot shows value (vertical) against physical position
(horizontal), denser cells darker (`.` < `:` < `o` < `#`). `spreadAround`'s
pieces are the same at every correlation; only the quantiles the rows get
change.

### Correlation 1: every row in order

```
 917-1000 |                                                         ###|
 833-917  |     .                                                ###:  |
 750-833  |                                                   ###:     |
 667-750  |                                         .#########         |
 583-667  |                                       ###:                 |
 500-583  |                                    ###:                    |
 417-500  |                                 ###                        |
 333-417  |                              ###:                          |
 250-333  |                           ###:                             |
 167-250  |                        ###                                 |
  83-167  |                     ###:                               .   |
   0-83   |#####################:                                      |
           start of table                                end of table
```

The first 2.5% of the table climbs from 0 to 41, the next 30% is a plateau of
42, values then climb to 699, 10% are a plateau of 700, and the last 18% climb to
999. Sorting the column by value gives exactly this sequence, which is what a
correlation of 1 means.

### Correlation 0.5: 42.0% of rows in order, measured 0.499

```
 917-1000 |:::::::::::::::::::::::::::::::::::::::::::::::::::::::::###|
 833-917  |:o:::::::::::::::::::::::::::::::::::o::::::::::::::::###:::|
 750-833  |:::::::o::::::::::::o:::o::::::::::::::::::::::::::###::::::|
 667-750  |oooooooooooooooooooooooooooooooooooooooooo#########ooooooooo|
 583-667  |:::::::::::o::::::::::::::::::o::::o:::###o:::::o::::::o::::|
 500-583  |::::::::::::::::::::::::::::::::::::###:::::::::::::::::::::|
 417-500  |:::::::::::::::o:::::::::::::::::###oo::::::::::::::::::::::|
 333-417  |:::::::::::::::::::o::::::::::###o::::o::::::::::::o::::o:::|
 250-333  |::::::o::::::::::o:::::o:::###o:::o:::o::::::o::::::::::::::|
 167-250  |:::::::::::::::::::::o::###o:::::::::::::o::::::::::::::::::|
  83-167  |::::::::o::::o:::::::###::::::o:o:::::::::o:::::::::::::::::|
   0-83   |############################################################|
```

| tenth of table | 1 | 2 | 3 | 4 | 5 | 6 | 7 | 8 | 9 | 10 |
|---|---|---|---|---|---|---|---|---|---|---|
| `= 42` | 50% | 58% | 60% | 29% | 17% | 18% | 17% | 18% | 17% | 18% |
| `= 700` | 6% | 6% | 5% | 6% | 7% | 6% | 6% | **39%** | 15% | 6% |
| median of the others | 348 | 519 | 484 | 152 | 278 | 427 | 571 | 628 | 735 | 866 |

Two populations lie on top of each other: the diagonal `###` band is the ordered
rows, and the even `:` cloud is the random rows. 42 sits on about 17% of every
stretch from the random rows, with a plateau in the first third from the ordered
ones. Averaged over the table, 42 and 700 still hold 30% and 10%. Only 42% of
rows are ordered, not 50%, because the floor here is 0.3² + 0.1² ≈ 0.10.

### Correlation −0.2: 30.7% of rows in order, measured −0.200

```
 917-1000 |###:o:o:::o::oo:o:::::::o:::o:::oo::::o:o::::::::oo:o:o::::o|
 833-917  |:oo###:o:ooo::o:o::o:oo::::::oo:::::::::o:::::oooo:::o::::o:|
 750-833  |:o:::o###oo::oo:::o:::o:oo:o:::oo:o::o::ooo:::oo::o:::::o::o|
 667-750  |ooooooooo#########oooooooooooooooooooooooooooooooooooooooooo|
 583-667  |o::::ooo:o:oo::::o###::::oo:o::oooo:oo::ooo:::o:o:ooo::o::::|
 500-583  |:o:o::o::::::oo:oo:oo###:::o:o:o::::oo:o:::o::::o:ooooooooo:|
 417-500  |::o:::::oo:o::o:o:::o:o:###::::::o:o::::::::o:::::o::o:::oo:|
 333-417  |oo:::::oo::o::o::o::o:o::::###oo::oo:o:::::o:::oo:ooo:o:oo:o|
 250-333  |::o::ooo:oo:ooo:oo:::oo::ooo:o###:oo::o:o:oo::o::::oo:oooo::|
 167-250  |ooo:o:o::::oo:::o:oo:::::::::::::###:::o:o::oo:ooo::::o:::o:|
  83-167  |o::ooo:::oooo:ooo::::::ooo:::oo:oo:o###::oo::o:o::::o:::::::|
   0-83   |############################################################|
```

| tenth of table | 1 | 2 | 3 | 4 | 5 | 6 | 7 | 8 | 9 | 10 |
|---|---|---|---|---|---|---|---|---|---|---|
| `= 42` | 21% | 20% | 21% | 21% | 21% | 21% | 29% | 52% | 51% | 44% |
| `= 700` | 7% | 13% | **32%** | 7% | 7% | 7% | 7% | 7% | 7% | 7% |
| median of the others | 840 | 717 | 559 | 568 | 432 | 296 | 222 | 501 | 508 | 402 |

The ordered rows run backwards: the band starts top-left at 999 and descends,
and the plateaus come in reverse order (700 early, 42 at the end). 30.7% of rows
are ordered, more than 20%, because the repeated values push the correlation up
by about +0.10 even in random order, and the descending rows have to cancel that
first.

### In practice

The setting changes where values sit, not which values there are. A lookup on
one common value, say `WHERE v = 42`, finds its rows packed into the first third
of the table at correlation 1. At 0.5 there's a dense stretch plus a thin layer
on every page, so an index scan for 42 still touches pages across the whole
table. Postgres can't see that difference: it costs the scan from the
correlation alone.

## 8. `export-stat` and `--stat-file`

`export-stat` dumps `pg_stats.correlation` for each column. It's one number with
nothing of the data in it, unlike `most_common_vals`. `correlationsFromStats`
then writes each column the run can generate in order at the measured
correlation, with these rules:

- **between −0.1 and 0.1 it is ignored.** The scan cost moves on the square,
  less than 1% of the way between its bounds at 0.1, and random order already
  gives about 0. This also keeps near-zero name or email columns out of the
  capped pool.
- **columns the run can't write in order are passed over**, not refused, because
  a dump covers every column whatever its type. Foreign keys get an info line
  naming the measured value. Unsupported types, identity and generated columns,
  and columns a `--query` leaves out get a debug line.
- **`--correlation` overrides the dump** for every column it names.
- a dump taken before this change has no `correlation` field and behaves as
  before.

`TestExportStatCorrelationRoundTrip` fills a table in a known order, runs the
SQL `export-stat` prints, empties the table, regenerates it from the dump alone,
and checks that postgres measures the same correlations again (1.000 → 1.000,
−0.597 → −0.596).

## 9. `verify`

`verify` reads `pg_stats.correlation` back after its `VACUUM ANALYZE`, and holds
it against the dump's correlation or `--correlation` (which overrides the dump).

The comparison is on the **signed square**, `ρ × |ρ|`, with an absolute
tolerance:

- **the square** is the figure the index scan is costed on, so 0.95 against 1 is
  0.0975 apart, outside the default 0.05;
- **absolute**, because a relative comparison means nothing for a target of 0;
- **the sign is kept**: −0.9 and 0.9 cost a scan the same, but the table is
  written the other way round, so a partition or a BRIN range laid out along
  that column fills the other way too. They are 1.62 apart, so OFF. Near 0 the
  sign does not matter, because both squares are tiny (0.05 against −0.06 is
  ok).

Columns the run cannot write in order (foreign keys, unsupported types) are
printed as advisory and never fail `--strict`. MySQL keeps no correlation, and
`verify` says so.

```
Correlation  (--correlation)
  public.bench.amount     reported 0.600   generated -0.000 ρ²-0.360   OFF
  public.bench.city       reported 0.800   generated  0.803 ρ²+0.005   ok
  public.bench.status     reported 0.800   generated  0.805 ρ²+0.008   ok
```

## 10. Cost

Benchmark on a 100k-row table with 3 workers, before the fixes below. `status` has
5 common values covering every row; `city` comes from the pool. Times are
medians of interleaved runs:

| | dry-run, 100k | insert into postgres, 100k | dry-run, 1M |
|---|---|---|---|
| no correlation | 0.49 s | 2.74 s | 4.22 s |
| `status` | 0.92 s | 3.12 s (+14%) | 4.89 s |
| `city` | 0.82 s | 2.93 s (+7%) | 5.24 s |
| both | 1.25 s | 3.35 s (+22%) | 5.86 s |

The CPU profiles showed two costs:

1. **a fixed setup of about 0.4 s per column**, whatever the row count: the
   search for the ordered share, which ran twice per column (tied and padded) at
   30 rounds, each evaluating postgres' formula on 30,000 rows;
2. **about 0.3–0.8 µs per row**, serialized because the fill runs inside the
   insert lock. For `city`, 85% of it was `encodeFine`, computing a padding
   prefix for every row even when nothing was padded, with `math.Pow` and
   `math.Mod`.

The fixes that were kept:

| fix | effect |
|---|---|
| each share searched the first time it is needed, 14 rounds instead of 30 | setup 432 ms → 128 ms per column |
| padding prefix only computed when padding, in whole-number arithmetic (`encodeWith`) | removes most of the per-row cost of pool columns |
| bucket sort in `PostgresCorrelation` | one evaluation 9.5 ms → about 2.5 ms; setup 128 ms → 53 ms |

**The bucket sort.** The values handed to `PostgresCorrelation` are spread over
a known range, and rows are visited in position order:

1. each row is dropped into one of *n* buckets by where its value falls between
   the smallest and largest;
2. rows go in in position order, so rows with equal values are already ordered
   by position, as postgres orders them;
3. only a bucket holding different values out of order is sorted.

A test holds it to exactly what a comparison sort gives on six kinds of input.
What remains is mostly the bucket holding a common value, which also catches a
few range values just below it and is then fully sorted.

**One fix was dropped.** Sorting (value, position) pairs directly, instead of
row numbers pointing at the values, was expected to be 2–3× faster. Measured, it
went from 9.6 ms to 9.3 ms, which is noise: 30,000 values fit in the CPU cache,
and both versions use the same sorting algorithm. It was reverted.

## 11. Limits

- **foreign keys are not covered.** Their values are sampled from the parent,
  and keeping a parent sampler's distribution while ordering it is the subject
  of PLAN-E.
- **MySQL**: the rows are written in order, but InnoDB stores a table in primary
  key order, so the order only shows on disk with an auto-increment primary key.
  The optimizer reads no correlation either way.
- **name-shaped text** is capped at 20,000 distinct values while correlated.
- **common values among identifiers** are placed halfway between two markers, so
  a few generated identifiers can sort on the wrong side of them. Measured
  effect: 0.691 for a 0.7 target.
- **unique columns** ignore common values, with a log line, since a repeated
  value would break the key. A unique `float` can still repeat at six decimals,
  as it already could; a warning says so.
- **very wide numerics** (past about 15 significant digits) get float rounding in
  their trailing digits. The order holds, but there are fewer distinct values
  than the type allows.
- **correlated timestamps are written in UTC**, while random ones are written in
  local time.
- **the per-row fill runs inside the insert lock**, so it is not spread across
  workers. Moving it out would need bulks to be written in the order their
  positions were handed out.
