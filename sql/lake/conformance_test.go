package lake

import (
	"fmt"
	"strings"
	"testing"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/duck"
	"brevis.sh/brevis/sdk/iceberg"
)

// brevis-sql's conformance cases for an incremental model
// (sql/internal/dialect/dialecttest), the ones the tests in
// incremental_test.go do not already make: the same source rows, the same
// model, and the answer Postgres gives.

func incRow(k int, v, w string) string {
	return fmt.Sprintf("SELECT %d AS k, '%s' AS v, TIMESTAMP '%s' AS w", k, v, w)
}

// incSource replaces silver.inc_src with the given rows.
func incSource(t *testing.T, c Connection, rows ...string) {
	t.Helper()
	s, err := duck.Open(t.Context(), duck.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	yes := true
	src := iceberg.Table{Catalog: c.Catalog, Namespace: "silver", Name: "inc_src", CreateTable: &yes}
	if _, err := s.Land(t.Context(), strings.Join(rows, "\nUNION ALL\n"), src, nil, sdk.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
}

func incModel(lookback string) map[string]string {
	return map[string]string{"silver.inc": "/* brevis\nmaterialized: incremental\nunique_key: [k]\nwatermark: w\n" +
		lookback + "*/\nSELECT k, v, w FROM silver.inc_src\n"}
}

func countOf(t *testing.T, c Connection, ref string) string {
	t.Helper()
	return read(t, c, "SELECT count(*) FROM "+ref, ref)[0]
}

// AN EMPTY TARGET STILL TAKES THE FIRST ROWS: `w > (SELECT MAX(w))` is NULL
// over an empty table, and the IS NULL arm of NewRows is what admits them.
func TestConformanceAnEmptyTargetStillTakesTheFirstRows(t *testing.T) {
	c := lakeOf(t, 1)
	incSource(t, c, "SELECT * FROM ("+incRow(1, "x", "2026-01-01 00:00:00")+") z WHERE 1 = 0")
	build(t, c, incModel(""), Options{})
	if n := countOf(t, c, "silver.inc"); n != "0" {
		t.Fatalf("the fixture holds %s rows and should hold none", n)
	}
	incSource(t, c, incRow(1, "a", "2026-01-01 00:00:00"), incRow(2, "b", "2026-01-02 00:00:00"))
	build(t, c, incModel(""), Options{})
	if n := countOf(t, c, "silver.inc"); n != "2" {
		t.Errorf("%s rows, wanted 2: an empty target admitted nothing", n)
	}
}

// A LOOKBACK TAKES A LATE ROW THE STRICT FILTER LOSES: without one, a row
// tied with the greatest watermark and a late one are both lost; with an
// hour, both land and the row outside the window does not.
func TestConformanceALookbackTakesALateRowTheStrictFilterLoses(t *testing.T) {
	c := lakeOf(t, 1)
	incSource(t, c, incRow(1, "a", "2026-01-01 10:00:00"), incRow(2, "b", "2026-01-01 09:30:00"))
	build(t, c, incModel(""), Options{})
	incSource(t, c,
		incRow(1, "a", "2026-01-01 10:00:00"),
		incRow(2, "b", "2026-01-01 09:30:00"),
		incRow(3, "tied", "2026-01-01 10:00:00"),
		incRow(4, "late", "2026-01-01 09:45:00"),
		incRow(5, "too old", "2026-01-01 05:00:00"))
	build(t, c, incModel(""), Options{})
	if n := countOf(t, c, "silver.inc"); n != "2" {
		t.Fatalf("%s rows without a lookback, wanted 2: the strict filter should lose both", n)
	}
	build(t, c, incModel("lookback: 1h\n"), Options{})
	if n := countOf(t, c, "silver.inc"); n != "4" {
		t.Errorf("%s rows with a one hour lookback, wanted 4: the tied and the late row, not the one outside the window", n)
	}
}
