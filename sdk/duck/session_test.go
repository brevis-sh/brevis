//go:build duckdb_arrow

package duck

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"

	"brevis.sh/brevis/sdk/iceberg"
)

// THE WRONG ANSWER OF 2026-12-14 DOES NOT COME BACK. Through an Arrow stream
// from Go, this query returned the sum of id read as int32 and counted every
// row: DuckDB pushed the projection and the filter into a stream that ignored
// both. Read from the Parquet files, it is exact.
func TestASumOfALaterColumnUnderAFilterIsExact(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	for i := range 4 {
		l.add("orders", i*25_000, 25_000)
	}
	s := open(t, Source{Name: "bronze.orders", Table: src})

	got := first(t, s, "SELECT count(*), sum(quantity)::BIGINT FROM bronze.orders WHERE quantity >= 90")
	// quantity is k % 100 for k < 100,000: a thousand rows of each of 90..99.
	if want := []string{"10000", "945000"}; !slices.Equal(got, want) {
		t.Errorf("count and sum = %v, want %v", got, want)
	}
}

// A COLUMN RENAMED AFTER ITS FILE WAS WRITTEN STILL READS: by field id, the
// file's quantity is the table's qty. By name it would be two columns, half
// NULL each.
func TestARenamedAndAnAddedColumnReadByFieldID(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 1000)

	txn := l.load("orders").NewTransaction()
	us := txn.UpdateSchema(true, false)
	us.RenameColumn([]string{"quantity"}, "qty").AddColumn([]string{"note"}, ice.PrimitiveTypes.String, "", false, nil)
	if err := us.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	l.add("orders", 1000, 1000)

	s := open(t, Source{Name: "bronze.orders", Table: src})
	if got, want := columns(t, s, "SELECT * FROM bronze.orders LIMIT 0"), []string{"id", "sku", "qty", "placed_at", "note"}; !slices.Equal(got, want) {
		t.Errorf("columns %v, want %v", got, want)
	}
	// k % 100 over 0..1999 sums to 20 * 4950; note exists for the second thousand only.
	got := first(t, s, "SELECT count(qty), sum(qty)::BIGINT, count(note) FROM bronze.orders")
	if want := []string{"2000", "99000", "1000"}; !slices.Equal(got, want) {
		t.Errorf("count(qty), sum(qty), count(note) = %v, want %v", got, want)
	}
}

// A SOURCE READ TWICE IN ONE QUERY IS READ TWICE. A stream from Go can be
// consumed once: a self-join over it counted 0, with no error.
func TestASourceReadTwiceInAQueryCountsBothTimes(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 500)
	s := open(t, Source{Name: "bronze.orders", Table: src})

	for range 2 {
		if got := first(t, s, "SELECT count(*) FROM bronze.orders a JOIN bronze.orders b ON a.id = b.id"); !slices.Equal(got, []string{"500"}) {
			t.Errorf("self-join counted %v, want 500", got)
		}
		got := first(t, s, "SELECT (SELECT count(*) FROM bronze.orders), (SELECT count(*) FROM bronze.orders)")
		if !slices.Equal(got, []string{"500", "500"}) {
			t.Errorf("two subqueries counted %v, want 500 and 500", got)
		}
	}
}

// A SOURCE READS THE SNAPSHOT IT WAS GIVEN, and two names can read two
// snapshots of one table in the same session.
func TestASourceReadsTheSnapshotItWasGiven(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	old := l.add("orders", 0, 300)
	now := l.add("orders", 300, 200)

	s := open(t,
		Source{Name: "bronze.orders", Table: src, At: []iceberg.PlanOption{iceberg.AtSnapshot(old)}},
		Source{Name: "orders_now", Table: src},
	)
	if got := first(t, s, "SELECT (SELECT count(*) FROM bronze.orders), (SELECT count(*) FROM orders_now)"); !slices.Equal(got, []string{"300", "500"}) {
		t.Errorf("counted %v, want 300 at the old snapshot and 500 now", got)
	}
	want := map[string]int64{"bronze.orders": old, "orders_now": now}
	if got := s.Snapshots(); !maps.Equal(got, want) {
		t.Errorf("Snapshots() = %v, want %v", got, want)
	}
}

// A TABLE WITH NO SNAPSHOT IS EMPTY, NOT AN ERROR, and keeps its columns: a
// model reading a table nothing landed in yet reads no rows.
func TestATableWithNoSnapshotReadsNoRowsWithItsColumns(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	s := open(t, Source{Name: "bronze.orders", Table: src})

	if got := first(t, s, "SELECT count(*) FROM bronze.orders"); !slices.Equal(got, []string{"0"}) {
		t.Errorf("counted %v, want 0", got)
	}
	if got, want := columns(t, s, "SELECT * FROM bronze.orders"), []string{"id", "sku", "quantity", "placed_at"}; !slices.Equal(got, want) {
		t.Errorf("columns %v, want %v", got, want)
	}
	if got := s.Snapshots()["bronze.orders"]; got != 0 {
		t.Errorf("snapshot %d, want 0", got)
	}
}

// A TABLE WITH DELETE FILES IS REFUSED: reading its data files alone would
// return the rows they delete.
func TestATableWithDeleteFilesIsRefused(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 10)

	txn := l.load("orders").NewTransaction()
	if err := txn.SetProperties(ice.Properties{table.WriteDeleteModeKey: table.WriteModeMergeOnRead}); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	txn = l.load("orders").NewTransaction()
	if err := txn.Delete(t.Context(), ice.EqualTo(ice.Reference("id"), int64(3)), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}

	_, err := Open(t.Context(), Options{}, Source{Name: "bronze.orders", Table: src})
	if !errors.Is(err, iceberg.ErrDeleteFiles) || !strings.Contains(err.Error(), "bronze.orders") {
		t.Errorf("Open = %v; want iceberg.ErrDeleteFiles naming the source", err)
	}
}

// THE SESSION IS IN UTC WHATEVER THE MACHINE SAYS (TestMain puts the process
// in America/Sao_Paulo). DuckDB stamps a timestamptz with the session's
// zone, and iceberg-go refuses any zone but UTC.
func TestTheSessionIsInUTC(t *testing.T) {
	l := newLake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 3)
	s := open(t, Source{Name: "bronze.orders", Table: src})

	if got := first(t, s, "SELECT current_setting('TimeZone')"); !slices.Equal(got, []string{"UTC"}) {
		t.Errorf("TimeZone %v, want UTC", got)
	}
	rdr, err := s.Query(t.Context(), "SELECT placed_at FROM bronze.orders WHERE id = 2")
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Release()
	ts, ok := rdr.Schema().Field(0).Type.(*arrow.TimestampType)
	if !ok || ts.TimeZone != "UTC" {
		t.Fatalf("placed_at is %s, want a timestamp in UTC", rdr.Schema().Field(0).Type)
	}
	if !rdr.Next() {
		t.Fatal(rdr.Err())
	}
	got := rdr.RecordBatch().Column(0).(*array.Timestamp).Value(0).ToTime(ts.Unit)
	if want := base.Add(2 * time.Second); !got.Equal(want) {
		t.Errorf("placed_at = %s, want %s", got, want)
	}
}

// A NAME THE SQL CANNOT WRITE WITHOUT QUOTES IS REFUSED, and so is one name
// twice, by name and before any table is read: these tables have no
// catalog, so reading one would fail differently.
func TestANameIsRefusedByName(t *testing.T) {
	for _, name := range []string{"Bronze.events", "a.b.c", `ev"ents`, "", "1events", "bronze."} {
		_, err := Open(t.Context(), Options{}, Source{Name: name})
		if err == nil || !strings.Contains(err.Error(), "lower case") || !strings.Contains(err.Error(), fmt.Sprintf("%q", name)) {
			t.Errorf("Source %q: %v; want a refusal naming it", name, err)
		}
	}
	_, err := Open(t.Context(), Options{}, Source{Name: "events"}, Source{Name: "events"})
	if err == nil || !strings.Contains(err.Error(), "named twice") {
		t.Errorf("one name twice: %v; want a refusal", err)
	}
}

// THE OPTIONS REACH DUCKDB, and a value DuckDB refuses is refused naming the
// field it came from.
func TestTheOptionsReachDuckDB(t *testing.T) {
	s, err := Open(t.Context(), Options{MemoryLimit: "512MB", Threads: 2, TempDirectory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	if got := first(t, s, "SELECT current_setting('threads')"); !slices.Equal(got, []string{"2"}) {
		t.Errorf("threads %v, want 2", got)
	}

	if _, err := Open(t.Context(), Options{MemoryLimit: "a lot"}); err == nil || !strings.Contains(err.Error(), "Options.MemoryLimit") {
		t.Errorf("MemoryLimit a lot: %v; want a refusal naming Options.MemoryLimit", err)
	}
	if _, err := Open(t.Context(), Options{Threads: -1}); err == nil || !strings.Contains(err.Error(), "Options.Threads") {
		t.Errorf("Threads -1: %v; want a refusal naming Options.Threads", err)
	}
}

// A FILE OUTSIDE THE MACHINE IS REFUSED until httpfs comes, instead of
// handing DuckDB a path it would try to fetch.
// A GCS FILE IS REFUSED BY ITS PATH: DuckDB signs GCS with an HMAC key, and
// Catalog.IO has a service account and no such key. An S3 file is read as it is.
func TestAGCSFileIsRefusedAndAnS3OneIsRead(t *testing.T) {
	plan := iceberg.ReadPlan{Table: "lake.bronze.orders", SnapshotID: 1, Schema: orders,
		Files: []iceberg.PlanFile{{Path: "gs://lake/bronze/orders/data/a.parquet"}}}
	_, err := viewOf("bronze.orders", plan)
	if err == nil || !strings.Contains(err.Error(), "gs://lake") || !strings.Contains(err.Error(), "HMAC") {
		t.Errorf("viewOf a gs file: %v; want a refusal naming the path and the HMAC key", err)
	}

	plan.Files[0].Path = "s3://lake/bronze/orders/data/a.parquet"
	view, err := viewOf("bronze.orders", plan)
	if err != nil || !strings.Contains(view[len(view)-1], "'s3://lake/bronze/orders/data/a.parquet'") {
		t.Errorf("viewOf an s3 file: %q, %v; want the path read as it is", view, err)
	}
}

// NOTHING HERE REGISTERS AN ARROW STREAM WITH DUCKDB. It is the one rule this
// package exists to keep, and a call to it compiles and passes a test that
// only reads every column.
func TestNothingRegistersAnArrowStream(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, call := range []string{"RegisterView(", "arrow_scan("} {
			if strings.Contains(string(src), call) {
				t.Errorf("%s calls %s; a stream from Go gives wrong results without an error", f, call)
			}
		}
	}
}

// BenchmarkOpen is what a database of its own per session costs: with no
// source, and with one table of four files planned and made a view.
func BenchmarkOpen(b *testing.B) {
	l := newLake(b)
	src := l.create("orders", orders)
	for i := range 4 {
		l.add("orders", i*100, 100)
	}
	for _, c := range []struct {
		name    string
		sources []Source
	}{{"no source", nil}, {"one table of four files", []Source{{Name: "bronze.orders", Table: src}}}} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				s, err := Open(b.Context(), Options{}, c.sources...)
				if err != nil {
					b.Fatal(err)
				}
				if err := s.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
