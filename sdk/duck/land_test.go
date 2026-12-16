//go:build duckdb_arrow

package duck

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	ice "github.com/apache/iceberg-go"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/iceberg"
)

func yes() *bool { v := true; return &v }

// count is a single number a query returns, as text.
func count(t *testing.T, s *Session, query string) string {
	t.Helper()
	got := first(t, s, query)
	if len(got) != 1 {
		t.Fatalf("%s: %v, want one value", query, got)
	}
	return got[0]
}

// A RESULT OF MANY BATCHES OF STRINGS LANDS EXACTLY, statistics included: a
// point lookup is pruned by each file's min and max, so a string the writer
// kept from a freed batch would make it miss.
func TestStringsAcrossManyBatchesLandExactly(t *testing.T) {
	l := newLake(t)
	into := iceberg.Table{Catalog: l.cat, Namespace: "bronze", Name: "skus", CreateTable: yes()}
	s := open(t)
	const rows = "SELECT i AS id, 'sku-' || lpad(i::VARCHAR, 6, '0') AS sku FROM range(100000) t(i)"

	rdr, err := s.Query(t.Context(), rows)
	if err != nil {
		t.Fatal(err)
	}
	batches := 0
	for rdr.Next() {
		batches++
	}
	rdr.Release()
	if batches < 3 {
		t.Fatalf("the result came in %d batches; the test needs at least 3", batches)
	}

	res, err := s.Land(t.Context(), rows, into, nil, sdk.WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsLoaded != 100000 || !res.TableCreated {
		t.Errorf("RowsLoaded %d, TableCreated %v; want 100000 rows in a new table", res.RowsLoaded, res.TableCreated)
	}

	r := open(t, Source{Name: "bronze.skus", Table: into})
	if got := count(t, r, "SELECT count(*) FROM bronze.skus JOIN ("+rows+") e USING (id, sku)"); got != "100000" {
		t.Errorf("%s rows came back equal, want 100000", got)
	}
	for _, sku := range []string{"sku-000000", "sku-050000", "sku-099999"} {
		if got := count(t, r, "SELECT count(*) FROM bronze.skus WHERE sku = '"+sku+"'"); got != "1" {
			t.Errorf("WHERE sku = %s found %s rows, want 1", sku, got)
		}
	}
}

// THE TABLE'S TYPES WIN OVER DUCKDB'S. A sum of BIGINT is decimal(38,0) in
// DuckDB and every column is nullable; the table says long, and id required.
func TestTheTablesTypesWinOverDuckDBs(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 700)
	totals := l.create("totals", ice.NewSchema(0,
		ice.NestedField{ID: 1, Name: "sku", Type: ice.PrimitiveTypes.String, Required: true},
		ice.NestedField{ID: 2, Name: "quantity", Type: ice.PrimitiveTypes.Int64},
	))
	s := open(t, Source{Name: "bronze.orders", Table: src})

	const sums = "SELECT sku, sum(quantity) AS quantity FROM bronze.orders GROUP BY sku"
	if got := columnTypes(t, s, sums); got[1] != "decimal(38, 0)" {
		t.Fatalf("DuckDB returns %v; the test expects sum to be decimal(38, 0)", got)
	}
	if _, err := s.Land(t.Context(), sums, totals, nil, sdk.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	r := open(t, Source{Name: "bronze.totals", Table: totals})
	// quantity is k % 100 for k < 700: 7 * 4950 over the 7 skus.
	if got := first(t, r, "SELECT count(*), sum(quantity)::BIGINT FROM bronze.totals"); !slices.Equal(got, []string{"7", "34650"}) {
		t.Errorf("count and sum %v, want 7 skus and 34650", got)
	}
	if got := columnTypes(t, r, "SELECT * FROM bronze.totals"); !slices.Equal(got, []string{"utf8", "int64"}) {
		t.Errorf("the table reads back as %v, want utf8 and int64", got)
	}

	_, err := s.Land(t.Context(), "SELECT NULL::VARCHAR AS sku, 1 AS quantity", totals, nil, sdk.WriteOptions{})
	if err == nil || !strings.Contains(err.Error(), "sku") || !strings.Contains(err.Error(), "required") {
		t.Errorf("a NULL in a required column: %v; want a refusal naming sku", err)
	}
}

// A COLUMN THE TABLE DOES NOT HAVE, OR ONE IT MISSES, IS REFUSED BY NAME:
// Land never alters a table.
func TestColumnsThatAreNotTheTablesAreRefusedByName(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 10)
	s := open(t, Source{Name: "bronze.orders", Table: src})

	_, err := s.Land(t.Context(), "SELECT id, sku FROM bronze.orders", src, nil, sdk.WriteOptions{})
	if err == nil || !strings.Contains(err.Error(), "quantity") {
		t.Errorf("a missing column: %v; want a refusal naming quantity", err)
	}
	_, err = s.Land(t.Context(), "SELECT *, 1 AS extra FROM bronze.orders", src, nil, sdk.WriteOptions{})
	if err == nil || !strings.Contains(err.Error(), "extra") {
		t.Errorf("an extra column: %v; want a refusal naming extra", err)
	}
}

// WITH EVOLVESCHEMA THE QUERY DECIDES THE COLUMNS AND THEIR TYPES: a
// rebuilt model whose query changed. quantity, a decimal before, comes back
// as the text the query now makes of it, not CAST back; orders is added.
// Without the option the same query is refused.
func TestEvolveSchemaLandsTheQuerysOwnColumns(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 700)
	s := open(t, Source{Name: "bronze.orders", Table: src})
	into := iceberg.Table{Catalog: l.cat, Namespace: "bronze", Name: "by_sku", CreateTable: yes()}
	if _, err := s.Land(t.Context(), "SELECT sku, sum(quantity) AS quantity FROM bronze.orders GROUP BY sku", into, nil, sdk.WriteOptions{}); err != nil {
		t.Fatal(err)
	}

	const changed = "SELECT sku, sum(quantity)::VARCHAR AS quantity, count(*) AS orders FROM bronze.orders GROUP BY sku"
	if _, err := s.Land(t.Context(), changed, into, nil, sdk.WriteOptions{}); err == nil || !strings.Contains(err.Error(), "orders") {
		t.Errorf("a changed query without EvolveSchema: %v; want a refusal naming orders", err)
	}
	if _, err := s.Land(t.Context(), changed, into, nil, sdk.WriteOptions{}, iceberg.EvolveSchema); err != nil {
		t.Fatal(err)
	}

	r := open(t, Source{Name: "bronze.by_sku", Table: into})
	if got := columnTypes(t, r, "SELECT sku, quantity, orders FROM bronze.by_sku"); !slices.Equal(got, []string{"utf8", "utf8", "int64"}) {
		t.Errorf("the table reads back as %v, want utf8, utf8 and int64", got)
	}
	// quantity is k % 100 for k < 700, so each of the 7 skus sums to 4950.
	if got := first(t, r, "SELECT count(*), min(quantity), sum(orders)::BIGINT FROM bronze.by_sku"); !slices.Equal(got, []string{"7", "4950", "700"}) {
		t.Errorf("count, quantity and orders %v, want 7 skus, 4950 and 700", got)
	}
}

// A TIMESTAMPTZ LANDS AS THE SAME INSTANT, with the process in
// America/Sao_Paulo (TestMain): iceberg-go refuses any zone but UTC.
func TestATimestamptzLandsAsTheSameInstant(t *testing.T) {
	l := newLake(t)
	into := iceberg.Table{Catalog: l.cat, Namespace: "bronze", Name: "events", CreateTable: yes()}
	s := open(t)

	const at = "SELECT 1 AS id, TIMESTAMPTZ '2026-12-15 10:00:00+00' AS at_utc"
	if _, err := s.Land(t.Context(), at, into, nil, sdk.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	r := open(t, Source{Name: "bronze.events", Table: into})
	if got, want := count(t, r, "SELECT epoch(at_utc)::BIGINT FROM bronze.events"), fmt.Sprint(base.Unix()); got != want {
		t.Errorf("epoch %s, want %s (%s)", got, want, base)
	}
}

// A FILTER REPLACES WHAT IT MATCHES, and a BatchKey replayed writes nothing:
// what an incremental model lands with.
func TestAFilterReplacesWhatItMatchesAndAReplayWritesNothing(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 10)
	s := open(t)

	const fresh = "SELECT id, 'NEW' AS sku, 0::BIGINT AS quantity, TIMESTAMPTZ '2026-12-15 00:00:00+00' AS placed_at FROM range(3, 6) t(id)"
	filter := ice.IsIn(ice.Reference("id"), int64(3), int64(4), int64(5))
	opt := sdk.WriteOptions{BatchKey: "orders/3-5"}
	if _, err := s.Land(t.Context(), fresh, src, filter, opt); err != nil {
		t.Fatal(err)
	}
	res, err := s.Land(t.Context(), fresh, src, filter, opt)
	if err != nil || res.Strategy != "already-committed" {
		t.Errorf("the replay: %+v, %v; want already-committed", res, err)
	}

	r := open(t, Source{Name: "bronze.orders", Table: src})
	if got := first(t, r, "SELECT count(*), count(*) FILTER (WHERE sku = 'NEW') FROM bronze.orders"); !slices.Equal(got, []string{"10", "3"}) {
		t.Errorf("count and new %v, want 10 rows, 3 of them replaced", got)
	}
}

// columnTypes is a query's Arrow column types.
func columnTypes(t *testing.T, s *Session, query string) []string {
	t.Helper()
	rdr, err := s.Query(t.Context(), query+" LIMIT 0")
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rdr.Release()
	var out []string
	for _, f := range rdr.Schema().Fields() {
		out = append(out, f.Type.String())
	}
	return out
}
