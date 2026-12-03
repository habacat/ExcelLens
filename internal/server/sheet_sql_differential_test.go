package server

import (
	"cmp"
	"fmt"
	"math/big"
	"math/rand"
	"slices"
	"strconv"
	"strings"
	"testing"

	"excellens/internal/workbook"
)

// The oracle uses Go loops over the original input, numeric comparisons in
// math/big, and its own type tags. It never calls ExcelLens parsing, matching,
// aggregation or ordering routines.
type referenceCell struct {
	kind byte
	raw  string
}
type referenceRow []referenceCell
type referenceFact struct{ key, amount, value referenceCell }
type referenceLookup struct{ key, label referenceCell }

var referenceNull = referenceCell{kind: '0'}

func refText(s string) referenceCell { return referenceCell{'t', s} }
func refNum(s string) referenceCell  { return referenceCell{'n', s} }
func refRat(s string) *big.Rat {
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		panic(s)
	}
	return r
}
func refCompare(a, b referenceCell) int {
	rank := func(c referenceCell) int {
		switch c.kind {
		case '0':
			return 0
		case 'n':
			return 1
		case 'b':
			return 2
		default:
			return 3
		}
	}
	if d := cmp.Compare(rank(a), rank(b)); d != 0 {
		return d
	}
	if a.kind == 'n' {
		return refRat(a.raw).Cmp(refRat(b.raw))
	}
	return strings.Compare(a.raw, b.raw)
}
func referenceXML(rows []referenceRow) string {
	var out strings.Builder
	out.WriteString("<sheetData>")
	for i, row := range rows {
		fmt.Fprintf(&out, `<row r="%d">`, i+1)
		for j, v := range row {
			if v.kind == '0' {
				continue
			}
			ref := workbook.ColumnName(j+1) + strconv.Itoa(i+1)
			switch v.kind {
			case 't':
				fmt.Fprintf(&out, `<c r="%s" t="inlineStr"><is><t>%s</t></is></c>`, ref, v.raw)
			default:
				fmt.Fprintf(&out, `<c r="%s" t="%c"><v>%s</v></c>`, ref, v.kind, v.raw)
			}
		}
		out.WriteString("</row>")
	}
	return out.String() + "</sheetData>"
}

func TestSQLRelationalDifferential(t *testing.T) {
	isolateTestStorage(t)
	keys := []referenceCell{refText("001"), refText("01"), refText("1"), refText("10"), refText("2"), refText(""), referenceNull}
	values := []referenceCell{refText("001"), refText("10"), refText("2"), refText(""), refNum("-0.0"), refNum("0"), refNum("9.007199254740993e15"), refNum("2.125"), refNum("9007199254740992.125"), refNum("1/3"), {'b', "1"}, {'b', "0"}, referenceNull, refNum(strings.Repeat("9", 41))}
	amounts := []referenceCell{refNum("0"), refNum("5"), refNum("-7"), refNum("9007199254740993.125"), refNum("0.875"), referenceNull}
	for seed := int64(1); seed <= 12; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			facts := make([]referenceFact, 38+rng.Intn(9))
			dims := make([]referenceLookup, 7+rng.Intn(5))
			left := []referenceRow{{refText("key"), refText("amount"), refText("C1")}}
			right := []referenceRow{{refText("key"), refText("label")}}
			for i := range facts {
				f := referenceFact{keys[rng.Intn(len(keys))], amounts[rng.Intn(len(amounts))], values[rng.Intn(len(values))]}
				facts[i] = f
				left = append(left, referenceRow{f.key, f.amount, f.value})
			}
			for i := range dims {
				d := referenceLookup{keys[rng.Intn(len(keys))], refText("L" + strconv.Itoa(rng.Intn(3)))}
				dims[i] = d
				right = append(right, referenceRow{d.key, d.label})
			}
			a, _ := recordOpen(t, editWorkbookFixture(t, map[string]string{"Facts": referenceXML(left), "Dims": referenceXML(right)}, "", ""))
			check := func(sql string, want []referenceRow) {
				t.Helper()
				out := decodeResponse[sheetSQLResult](t, sqlHTTP(t, a, sheetSQLRequest{Book: sourceBookID(a.currentWorkbook()), Sheet: "Facts", SQL: sql}))
				if len(out.Rows) != len(want) || out.More {
					t.Fatalf("%s: got %d want %d more=%t", sql, len(out.Rows), len(want), out.More)
				}
				for i, row := range out.Rows {
					if len(row.Kinds) != len(want[i]) || len(row.Values) != len(want[i]) {
						t.Fatalf("%s row %d wrong arity", sql, i)
					}
					for j, v := range want[i] {
						raw := row.Values[j]
						if row.Kinds[j] != v.kind || (raw == nil) != (v.kind == '0') {
							t.Fatalf("%s row %d col %d got kind %c want %+v", sql, i, j, row.Kinds[j], v)
						}
						if raw == nil {
							continue
						}
						if v.kind == 'b' {
							if v.raw == "1" {
								v.raw = "TRUE"
							} else {
								v.raw = "FALSE"
							}
						}
						if *raw != v.raw {
							t.Fatalf("%s row %d col %d got %q want %q", sql, i, j, *raw, v.raw)
						}
					}
				}
			}
			// Sort ties by the original row coordinate, including ties between exact numeric spellings.
			for _, desc := range []bool{false, true} {
				var rows []referenceRow
				for i, f := range facts {
					rows = append(rows, referenceRow{refNum(strconv.Itoa(i + 2)), f.key, f.value})
				}
				slices.SortStableFunc(rows, func(a, b referenceRow) int {
					d := refCompare(a[2], b[2])
					if desc {
						return -d
					}
					return d
				})
				direction := ""
				if desc {
					direction = " DESC"
				}
				skip, take := rng.Intn(9), 9+rng.Intn(15)
				check(fmt.Sprintf(`SELECT _row,C1,"C1" FROM Facts ORDER BY "C1"%s,_row LIMIT %d OFFSET %d`, direction, take, skip), rows[skip:skip+take])
			}
			threshold := 1 + rng.Intn(3)
			// Compare the complete group set and multiplicities. Independent scans for
			// both UNION arms exercise outer null-padding, duplicate keys and HAVING.
			var groups []referenceRow
			for _, outer := range []bool{true, false} {
				bag := map[referenceCell]int{}
				for _, f := range facts {
					matches := 0
					if f.key.kind != '0' {
						for _, d := range dims {
							if f.key == d.key {
								bag[d.label]++
								matches++
							}
						}
					}
					if matches == 0 && outer {
						bag[referenceNull]++
					}
				}
				for k, n := range bag {
					if n >= threshold {
						groups = append(groups, referenceRow{k, refNum(strconv.Itoa(n))})
					}
				}
			}
			slices.SortFunc(groups, func(a, b referenceRow) int {
				if d := refCompare(a[0], b[0]); d != 0 {
					return d
				}
				return refCompare(b[1], a[1])
			})
			arm := func(join string) string {
				return fmt.Sprintf("SELECT d.label AS category,COUNT(*) AS n FROM Facts f %s JOIN Dims d ON f.key=d.key GROUP BY d.label HAVING COUNT(*) >= %d", join, threshold)
			}
			check(arm("LEFT")+" UNION ALL "+arm("INNER")+" ORDER BY category,n DESC", groups)
			// DISTINCT runs separately in each arm, and duplicates across arms survive.
			var distinct []referenceRow
			for _, nonNull := range []bool{true, false} {
				seen := map[referenceCell]bool{}
				for _, f := range facts {
					if (f.amount.kind != '0') == nonNull && !seen[f.key] {
						seen[f.key] = true
						distinct = append(distinct, referenceRow{f.key})
					}
				}
			}
			slices.SortFunc(distinct, func(a, b referenceRow) int { return refCompare(a[0], b[0]) })
			check("SELECT DISTINCT key AS k FROM Facts WHERE amount IS NOT NULL UNION ALL SELECT DISTINCT key AS k FROM Facts WHERE amount IS NULL ORDER BY k", distinct)
			type tally struct {
				sum *big.Rat
				n   int
			}
			sums := map[referenceCell]*tally{}
			for _, f := range facts {
				if f.amount.kind == '0' || refRat(f.amount.raw).Sign() < 0 {
					continue
				}
				g := sums[f.key]
				if g == nil {
					g = &tally{sum: new(big.Rat)}
					sums[f.key] = g
				}
				g.sum.Add(g.sum, refRat(f.amount.raw))
				g.n++
			}
			var totals []referenceRow
			for key, g := range sums {
				if g.n >= threshold {
					raw := strings.TrimRight(strings.TrimRight(g.sum.FloatString(3), "0"), ".")
					totals = append(totals, referenceRow{key, refNum(raw), refNum(strconv.Itoa(g.n))})
				}
			}
			slices.SortFunc(totals, func(a, b referenceRow) int {
				if d := refCompare(b[1], a[1]); d != 0 {
					return d
				}
				return refCompare(a[0], b[0])
			})
			check(fmt.Sprintf("SELECT key,SUM(amount) AS total,COUNT(*) AS n FROM Facts WHERE amount >= 0 GROUP BY key HAVING COUNT(*) >= %d ORDER BY total DESC,key", threshold), totals)
		})
	}
}
