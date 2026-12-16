package lake

import (
	"slices"
	"strings"
	"testing"

	"github.com/apache/iceberg-go/catalog"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/duck"
	"brevis.sh/brevis/sdk/iceberg"
)

// source replaces bronze.events with the rows of a VALUES list of
// (id, sku, qty, hour), hour being the hours after 2026-01-01 00:00.
func source(t *testing.T, c Connection, values string) {
	t.Helper()
	s, err := duck.Open(t.Context(), duck.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	yes := true
	events := iceberg.Table{Catalog: c.Catalog, Namespace: "bronze", Name: "events", CreateTable: &yes}
	q := "SELECT id, sku, qty, TIMESTAMP '2026-01-01 00:00:00' + to_hours(hour) AS updated_at FROM (VALUES " +
		values + ") v(id, sku, qty, hour)"
	if _, err := s.Land(t.Context(), q, events, nil, sdk.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
}

// snapshots is how many commits a table has had.
func snapshots(t *testing.T, c Connection, ns, name string) int {
	t.Helper()
	tbl, err := c.Catalog.Conn.LoadTable(t.Context(), catalog.ToIdentifier(ns, name))
	if err != nil {
		t.Fatal(err)
	}
	return len(tbl.Metadata().Snapshots())
}

func incremental(key, extra string) string {
	return "/* brevis\nmaterialized: incremental\nunique_key: [" + key + "]\nwatermark: updated_at\n" + extra +
		"*/\nSELECT id, sku, qty, updated_at FROM bronze.events\n"
}

// rows is the model's table, ordered, as "id:sku:qty" strings.
func rows(t *testing.T, c Connection, ref string) string {
	t.Helper()
	got := read(t, c, "SELECT string_agg(id || ':' || sku || ':' || qty, ' ' ORDER BY id, sku) FROM "+ref, ref)
	return got[0]
}

func build(t *testing.T, c Connection, models map[string]string, opt Options) Built {
	t.Helper()
	p := projectOf(t, models)
	order, err := p.Select("")
	if err != nil {
		t.Fatal(err)
	}
	res, err := Build(t.Context(), c, p, order, opt)
	if err != nil {
		t.Fatal(err)
	}
	return res.Built[len(res.Built)-1]
}

// AN INCREMENTAL MODEL REPLACES THE KEYS THAT ARRIVED: the first build is a
// table build; the next takes only what passed the watermark, the latest
// version of a key wins, and nothing is duplicated. Run again with nothing
// new, it commits nothing.
func TestAnIncrementalModelReplacesTheKeysThatArrived(t *testing.T) {
	c := lakeOf(t, 1)
	models := map[string]string{"silver.events": incremental("id", "")}
	source(t, c, "(1, 'a', 10, 1), (2, 'b', 20, 2), (3, 'c', 30, 3)")
	b := build(t, c, models, Options{})
	if *b.Rows != 3 || b.Watermark != "2026-01-01T03:00:00Z" {
		t.Errorf("first build: %d rows, watermark %q", *b.Rows, b.Watermark)
	}

	// id 2 corrected twice in the same batch, id 4 new, id 1 old and unchanged.
	source(t, c, "(1, 'a', 10, 1), (2, 'b', 21, 4), (2, 'b', 22, 5), (4, 'd', 40, 4)")
	b = build(t, c, models, Options{})
	if got := rows(t, c, "silver.events"); got != "1:a:10 2:b:22 3:c:30 4:d:40" {
		t.Errorf("after the second build: %s", got)
	}
	if *b.Rows != 4 || b.Watermark != "2026-01-01T05:00:00Z" {
		t.Errorf("second build: %d rows, watermark %q", *b.Rows, b.Watermark)
	}

	before := snapshots(t, c, "silver", "events")
	b = build(t, c, models, Options{})
	if after := snapshots(t, c, "silver", "events"); after != before {
		t.Errorf("a build with nothing new committed %d snapshot(s)", after-before)
	}
	if *b.Rows != 4 || b.Watermark != "2026-01-01T05:00:00Z" {
		t.Errorf("third build: %d rows, watermark %q", *b.Rows, b.Watermark)
	}
}

// A LOOKBACK RE-READS THE WINDOW AND DUPLICATES NOTHING: a row that arrives
// late, older than the watermark but inside the window, lands; the rows the
// window re-reads replace themselves.
func TestALookbackRereadsWithoutDuplicating(t *testing.T) {
	c := lakeOf(t, 1)
	models := map[string]string{"silver.events": incremental("id", "lookback: 2h\n")}
	source(t, c, "(1, 'a', 10, 1), (2, 'b', 20, 5)")
	build(t, c, models, Options{})
	source(t, c, "(1, 'a', 10, 1), (2, 'b', 20, 5), (3, 'c', 30, 4)")
	b := build(t, c, models, Options{})
	if got := rows(t, c, "silver.events"); got != "1:a:10 2:b:20 3:c:30" {
		t.Errorf("after the late row: %s", got)
	}
	if *b.Rows != 3 {
		t.Errorf("%d rows, want 3", *b.Rows)
	}
}

// WITHOUT ONE, the same late row is past the strict watermark and is not
// read, as on Postgres: the lookback is what reads it.
func TestWithoutALookbackALateRowIsNotRead(t *testing.T) {
	c := lakeOf(t, 1)
	models := map[string]string{"silver.events": incremental("id", "")}
	source(t, c, "(1, 'a', 10, 1), (2, 'b', 20, 5)")
	build(t, c, models, Options{})
	source(t, c, "(1, 'a', 10, 1), (2, 'b', 20, 5), (3, 'c', 30, 4)")
	build(t, c, models, Options{})
	if got := rows(t, c, "silver.events"); got != "1:a:10 2:b:20" {
		t.Errorf("after the late row: %s", got)
	}
}

// A COMPOSITE KEY replaces the rows whose whole key arrived, and only those:
// (1, 'a') is replaced, (1, 'b') shares the id and stays.
func TestACompositeKeyReplacesTheWholeKeyOnly(t *testing.T) {
	c := lakeOf(t, 1)
	models := map[string]string{"silver.events": incremental("id, sku", "")}
	source(t, c, "(1, 'a', 10, 1), (1, 'b', 11, 1), (2, 'a', 20, 2)")
	build(t, c, models, Options{})
	source(t, c, "(1, 'a', 12, 3), (3, 'a', 30, 3)")
	build(t, c, models, Options{})
	if got := rows(t, c, "silver.events"); got != "1:a:12 1:b:11 2:a:20 3:a:30" {
		t.Errorf("after the second build: %s", got)
	}
}

// --FULL-REFRESH REBUILDS FROM SCRATCH: a row the source no longer has goes.
func TestAFullRefreshRebuildsFromScratch(t *testing.T) {
	c := lakeOf(t, 1)
	models := map[string]string{"silver.events": incremental("id", "")}
	source(t, c, "(1, 'a', 10, 1), (2, 'b', 20, 2)")
	build(t, c, models, Options{})
	source(t, c, "(2, 'b', 20, 2)")
	build(t, c, models, Options{})
	if got := rows(t, c, "silver.events"); got != "1:a:10 2:b:20" {
		t.Errorf("an incremental build removed a row: %s", got)
	}
	b := build(t, c, models, Options{FullRefresh: true})
	if got := rows(t, c, "silver.events"); got != "2:b:20" || *b.Rows != 1 {
		t.Errorf("after --full-refresh: %s, %d rows", got, *b.Rows)
	}
}

// A KEY OF A TYPE THE FILTER DOES NOT MATCH is refused by its name, before
// anything is written.
func TestAKeyOfAnotherTypeIsRefusedByName(t *testing.T) {
	c := lakeOf(t, 1)
	m := "/* brevis\nmaterialized: incremental\nunique_key: [ratio]\nwatermark: updated_at\n*/\n" +
		"SELECT qty / 3.0 AS ratio, updated_at FROM bronze.events\n"
	source(t, c, "(1, 'a', 10, 1)")
	build(t, c, map[string]string{"silver.ratios": m}, Options{})
	source(t, c, "(1, 'a', 10, 1), (2, 'b', 20, 2)")
	p := projectOf(t, map[string]string{"silver.ratios": m})
	_, err := Build(t.Context(), c, p, []string{"silver.ratios"}, Options{})
	if err == nil || !strings.Contains(err.Error(), "unique_key ratio") {
		t.Errorf("%v; want a refusal naming unique_key ratio", err)
	}
	if !slices.Equal(read(t, c, "SELECT count(*) FROM silver.ratios", "silver.ratios"), []string{"1"}) {
		t.Error("the refused build wrote")
	}
}

// AN INCREMENTAL MODEL WHOSE COLUMNS CHANGED ASKS FOR A REBUILD: it writes
// nothing and names what changed; --full-refresh rebuilds it as it now is,
// a retyped column moving to the end.
func TestAnIncrementalModelWhoseColumnsChangedAsksForAFullRefresh(t *testing.T) {
	c := lakeOf(t, 1)
	source(t, c, "(1, 'a', 10, 1)")
	build(t, c, map[string]string{"silver.events": incremental("id", "")}, Options{})
	changed := "/* brevis\nmaterialized: incremental\nunique_key: [id]\nwatermark: updated_at\n*/\n" +
		"SELECT id, qty::VARCHAR AS qty, updated_at, 1 AS batch FROM bronze.events\n"
	source(t, c, "(1, 'a', 10, 1), (2, 'b', 20, 2)")
	p := projectOf(t, map[string]string{"silver.events": changed})
	_, err := Build(t.Context(), c, p, []string{"silver.events"}, Options{})
	for _, want := range []string{"drops sku", "turns qty from int into string", "adds batch", "--full-refresh"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v; want it to say %q", err, want)
		}
	}
	if got := rows(t, c, "silver.events"); got != "1:a:10" {
		t.Errorf("the refused build wrote: %s", got)
	}
	if _, err := Build(t.Context(), c, p, []string{"silver.events"}, Options{FullRefresh: true}); err != nil {
		t.Fatal(err)
	}
	if got := columnsOf(t, c, "silver", "events"); !slices.Equal(got, []string{"id", "updated_at", "qty", "batch"}) {
		t.Errorf("after --full-refresh: columns %v", got)
	}
}
