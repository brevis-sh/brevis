package iceberg

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"brevis.sh/brevis/sdk"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	ice "github.com/apache/iceberg-go"
)

// rebuilt is n rows of a model whose query changed: amount is gone, country
// is new, and ingestion_loaded_at is now text. Every column is nullable, as
// a query engine hands it over.
func rebuilt(t *testing.T, n int) array.RecordReader {
	t.Helper()
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "event_id", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "occurred_at", Type: &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}, Nullable: true},
		{Name: "country", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "ingestion_loaded_at", Type: arrow.BinaryTypes.String, Nullable: true},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	for i := range n {
		b.Field(0).(*array.StringBuilder).Append(fmt.Sprintf("e-%d", i))
		b.Field(1).(*array.TimestampBuilder).Append(arrow.Timestamp(1_790_000_000_000_000 + i))
		b.Field(2).(*array.StringBuilder).Append([]string{"BR", "PT"}[i%2])
		b.Field(3).(*array.StringBuilder).Append("yesterday")
	}
	rec := b.NewRecordBatch()
	t.Cleanup(rec.Release)
	rdr, err := array.NewRecordReader(sc, []arrow.RecordBatch{rec})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rdr.Release)
	return rdr
}

// A REBUILD WITH EVOLVESCHEMA MAKES THE TABLE THE ROWS' SHAPE, in one
// commit, and keeps its history: the snapshot before still plans with the
// columns it had. A column that stayed keeps its field id.
func TestAnOverwriteWithEvolveSchemaMakesTheTableTheRowsShape(t *testing.T) {
	ctx := context.Background()
	tbl := tenFiles(t)
	old := loadEvents(t, tbl)
	before := snapshotID(old)
	idOf := func(sc *ice.Schema, name string) int {
		f, ok := sc.FindFieldByName(name)
		if !ok {
			return -1
		}
		return f.ID
	}

	res, err := tbl.Overwrite(ctx, rebuilt(t, 6), nil, sdk.WriteOptions{BatchKey: "rebuild"}, EvolveSchema)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsLoaded != 6 {
		t.Errorf("%d rows written, want 6", res.RowsLoaded)
	}
	now := loadEvents(t, tbl)
	var names []string
	for _, f := range now.Schema().Fields() {
		names = append(names, f.Name+":"+f.Type.String())
	}
	if got, want := strings.Join(names, ","), "event_id:string,occurred_at:timestamptz,country:string,ingestion_loaded_at:string"; got != want {
		t.Errorf("columns %s, want %s", got, want)
	}
	if a, b := idOf(old.Schema(), "event_id"), idOf(now.Schema(), "event_id"); a != b {
		t.Errorf("event_id went from field id %d to %d; a column that stayed keeps its id", a, b)
	}
	if f, _ := now.Schema().FindFieldByName("event_id"); f.Required {
		t.Error("event_id is still required, and the rows may leave it NULL")
	}
	if _, records := planned(t, tbl); records != 6 {
		t.Errorf("%d records after the rebuild, want 6", records)
	}
	if n := matching(t, tbl, ice.EqualTo(ice.Reference("country"), "BR")); n != 3 {
		t.Errorf("country = BR reads %d rows, want 3", n)
	}
	if got := len(now.Metadata().Snapshots()) - len(old.Metadata().Snapshots()); got != 2 {
		t.Errorf("%d snapshots added, want 2: the delete and the append of one commit", got)
	}

	past, err := tbl.Plan(ctx, AtSnapshot(before))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := past.Schema.FindFieldByName("amount"); !ok {
		t.Error("the snapshot before the rebuild lost its amount column")
	}
	if past.Schema.ID == now.Schema().ID {
		t.Error("the snapshot before the rebuild plans with the new schema")
	}
}

// THE SAME COLUMNS CHANGE NOTHING: a rebuild of a model whose query did not
// change commits no new schema.
func TestEvolveSchemaWithTheSameColumnsAddsNoSchema(t *testing.T) {
	tbl := tenFiles(t)
	before := loadEvents(t, tbl).Metadata().Schemas()
	if _, err := tbl.Overwrite(context.Background(), arrowRows(t, 5, 0), ice.AlwaysTrue{}, sdk.WriteOptions{}, EvolveSchema); err != nil {
		t.Fatal(err)
	}
	if after := loadEvents(t, tbl).Metadata().Schemas(); len(after) != len(before) {
		t.Errorf("%d schemas after, %d before: nothing changed and a schema was added", len(after), len(before))
	}
}

// EVOLVESCHEMA ON A FILTER IS REFUSED, and so is an option the module does
// not know, before a file is written.
func TestEvolveSchemaRefusesAFilterAndUnknownOptions(t *testing.T) {
	ctx := context.Background()
	tbl := tenFiles(t)
	onDisk := parquetOnDisk(t, tbl)

	filter := ice.EqualTo(ice.Reference("event_id"), "e-1")
	if _, err := tbl.Overwrite(ctx, rebuilt(t, 1), filter, sdk.WriteOptions{}, EvolveSchema); err == nil || !strings.Contains(err.Error(), "whole table") {
		t.Errorf("EvolveSchema with a filter: %v", err)
	}
	if _, err := tbl.Overwrite(ctx, arrowRows(t, 1, 0), nil, sdk.WriteOptions{}, OverwriteOption("merge")); err == nil || !strings.Contains(err.Error(), `unknown option "merge"`) {
		t.Errorf("an unknown option: %v", err)
	}
	if got := parquetOnDisk(t, tbl); got != onDisk {
		t.Errorf("a refused overwrite wrote %d files", got-onDisk)
	}
}

// A SCHEMA THAT MOVED WHILE THE ROWS WERE WRITTEN IS REFUSED: the files carry
// the field ids of the schema they were written for. A table that only got
// more rows is overwritten as before.
func TestEvolveSchemaRefusesASchemaThatMovedUnderIt(t *testing.T) {
	ctx := context.Background()
	stage := func(tbl Table) ([]ice.DataFile, *evolution) {
		stale := loadEvents(t, tbl)
		ev, err := tbl.evolution(stale, rebuilt(t, 2).Schema())
		if err != nil {
			t.Fatal(err)
		}
		staged, err := tbl.stage(ctx, ev.table, rebuilt(t, 2))
		if err != nil {
			t.Fatal(err)
		}
		return staged, ev
	}

	tbl := tenFiles(t)
	cat, err := tbl.Catalog.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	staged, ev := stage(tbl)
	stale := loadEvents(t, tbl)
	if _, err := tbl.Write(ctx, eventRows(1, 50000), sdk.WriteOptions{Columns: events.Names(), Schema: events, BatchKey: "late"}); err != nil {
		t.Fatal(err)
	}
	if err := tbl.overwrite(ctx, cat, stale, staged, ice.AlwaysTrue{}, ev, sdk.WriteOptions{}, &sdk.LoadResult{}); err != nil {
		t.Fatalf("a table that only got more rows: %v", err)
	}
	if _, records := planned(t, tbl); records != 2 {
		t.Errorf("%d records, want the 2 rebuilt", records)
	}

	// A fresh table: on the one above, dropping what was added would give
	// back the same field ids, and the files would still be right.
	tbl = tenFiles(t)
	if cat, err = tbl.Catalog.Open(ctx); err != nil {
		t.Fatal(err)
	}
	staged, ev = stage(tbl)
	stale = loadEvents(t, tbl)
	txn := stale.NewTransaction()
	if err := txn.UpdateSchema(true, false).AddColumn([]string{"region"}, ice.PrimitiveTypes.String, "", false, nil).Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	err = tbl.overwrite(ctx, cat, stale, staged, ice.AlwaysTrue{}, ev, sdk.WriteOptions{}, &sdk.LoadResult{})
	if err == nil || !strings.Contains(err.Error(), "schema changed") {
		t.Errorf("a schema that moved under the overwrite: %v", err)
	}
}
