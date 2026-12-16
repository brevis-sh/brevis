package iceberg

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"brevis.sh/brevis/sdk"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// arrowRows is n events from e-from as Arrow with names and no field ids,
// the way a query engine hands its result over.
func arrowRows(t *testing.T, n, from int) array.RecordReader {
	t.Helper()
	rdr, err := newReader(events, eventRows(n, from))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rdr.Release)
	return rdr
}

// parquetOnDisk counts the data files in the table's directory, committed
// or not: what an overwrite wrote, whatever it then did with it.
func parquetOnDisk(t *testing.T, tbl Table) int {
	t.Helper()
	loc := strings.TrimPrefix(loadEvents(t, tbl).Location(), "file://")
	files, err := filepath.Glob(filepath.Join(loc, "data", "*.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	return len(files)
}

// AN OVERWRITE WITHOUT A FILTER IS THE WHOLE TABLE: what a rebuilt model
// writes. Only the new rows are read now, and the snapshot before it still
// plans to the old ones.
func TestAnOverwriteWithoutAFilterReplacesEveryRow(t *testing.T) {
	ctx := context.Background()
	tbl := tenFiles(t)
	before := snapshotID(loadEvents(t, tbl))

	res, err := tbl.Overwrite(ctx, arrowRows(t, 5, 20000), nil, sdk.WriteOptions{BatchKey: "rebuild-1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsLoaded != 5 || res.Strategy != "overwrite" || len(res.Objects) == 0 {
		t.Errorf("result %+v, want 5 rows written by overwrite, with their files", res)
	}
	if _, records := planned(t, tbl); records != 5 {
		t.Errorf("%d records after the overwrite, want 5", records)
	}
	old, err := tbl.Plan(ctx, AtSnapshot(before))
	if err != nil {
		t.Fatal(err)
	}
	var records int64
	for _, f := range old.Files {
		records += f.Records
	}
	if records != 10000 {
		t.Errorf("the snapshot before plans to %d records, want 10000", records)
	}
}

// AN OVERWRITE BY A FILTER IS WHAT AN INCREMENTAL MODEL WRITES: the rows
// whose key came in again are replaced, every other row stays.
func TestAnOverwriteByAFilterReplacesOnlyThoseRows(t *testing.T) {
	tbl := tenFiles(t)
	filter := ice.IsIn(ice.Reference("event_id"), ids(0, 20)...)

	if _, err := tbl.Overwrite(context.Background(), arrowRows(t, 10, 0), filter, sdk.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, records := planned(t, tbl); records != 10000-20+10 {
		t.Errorf("%d records, want %d: twenty replaced by ten", records, 10000-20+10)
	}
	if n := matching(t, tbl, filter); n != 10 {
		t.Errorf("%d rows under the filter, want the 10 written", n)
	}
	if n := matching(t, tbl, ice.EqualTo(ice.Reference("event_id"), "e-20")); n != 1 {
		t.Errorf("e-20, outside the filter, is read %d times; want 1", n)
	}
}

// A TABLE THAT MOVED BEFORE THE COMMIT GETS THE SAME FILES, NOT NEW ONES:
// the rows were staged against a table another writer then appended to.
// The overwrite reloads, deletes what the filter matches NOW -- the late
// e-1 included -- and adds the files it already wrote. iceberg-go's own
// retry is off on this table, so the reload is Overwrite's.
func TestAnOverwriteReappliesOnAMovedTableWithoutRewritingItsFiles(t *testing.T) {
	ctx := context.Background()
	tbl := tenFiles(t)
	cat, err := tbl.Catalog.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	txn := loadEvents(t, tbl).NewTransaction()
	if err := txn.SetProperties(map[string]string{table.CommitNumRetriesKey: "0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	stale := loadEvents(t, tbl)
	staged, err := tbl.stage(ctx, stale, arrowRows(t, 5, 0))
	if err != nil {
		t.Fatal(err)
	}
	// The late append: e-1 matches the filter, e-30000 does not.
	late := append(eventRows(1, 1), eventRows(1, 30000)...)
	if _, err := tbl.Write(ctx, late, sdk.WriteOptions{Columns: events.Names(), Schema: events, BatchKey: "late"}); err != nil {
		t.Fatal(err)
	}
	filter := ice.IsIn(ice.Reference("event_id"), ids(0, 1000)...)
	res := &sdk.LoadResult{}
	if err := tbl.overwrite(ctx, cat, stale, staged, filter, nil, sdk.WriteOptions{BatchKey: "moved"}, res); err != nil {
		t.Fatal(err)
	}
	if _, records := planned(t, tbl); records != 10000+2-1000-1+5 {
		t.Errorf("%d records, want %d: the late e-1 replaced too, e-30000 kept", records, 10000+2-1000-1+5)
	}
	if n := matching(t, tbl, ice.EqualTo(ice.Reference("event_id"), "e-30000")); n != 1 {
		t.Errorf("the late row outside the filter is read %d times, want 1", n)
	}
	// The rows' files are the staged ones; the delete rewrites its own on
	// every attempt, and those of a failed one are orphans for lake-ops.
	if len(res.Objects) != len(staged) || res.Objects[0] != staged[0].FilePath() {
		t.Errorf("committed %v, want the staged %s", res.Objects, staged[0].FilePath())
	}
}

// THE BATCH KEY MAKES AN OVERWRITE HAPPEN ONCE, and a replay writes nothing
// at all: no file on disk, because the key is looked for before staging.
func TestAnOverwriteWithTheSameBatchKeyTwiceWritesOnce(t *testing.T) {
	ctx := context.Background()
	tbl := tenFiles(t)
	filter := ice.IsIn(ice.Reference("event_id"), ids(0, 10)...)
	if _, err := tbl.Overwrite(ctx, arrowRows(t, 10, 0), filter, sdk.WriteOptions{BatchKey: "once"}); err != nil {
		t.Fatal(err)
	}
	before := snapshotID(loadEvents(t, tbl))
	onDisk := parquetOnDisk(t, tbl)

	res, err := tbl.Overwrite(ctx, arrowRows(t, 10, 0), filter, sdk.WriteOptions{BatchKey: "once"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Strategy != strategyAlreadyCommitted || res.RowsLoaded != 10 || len(res.Objects) != 0 {
		t.Errorf("replay %+v, want already-committed reporting the 10 rows, no files", res)
	}
	if after := snapshotID(loadEvents(t, tbl)); after != before {
		t.Error("the replay committed")
	}
	if got := parquetOnDisk(t, tbl); got != onDisk {
		t.Errorf("the replay wrote %d files", got-onDisk)
	}
	if landed, err := tbl.Landed(ctx, "once"); err != nil || !landed {
		t.Errorf("Landed(once) = %v, %v; want true", landed, err)
	}
}

// OTHER COLUMNS ARE REFUSED, BOTH WAYS, before a file is written: an
// overwrite does not alter the table, and a missing column would land NULL.
func TestAnOverwriteRefusesColumnsThatAreNotTheTables(t *testing.T) {
	ctx := context.Background()
	tbl := tenFiles(t)
	onDisk := parquetOnDisk(t, tbl)

	other := arrow.NewSchema([]arrow.Field{
		{Name: "event_id", Type: arrow.BinaryTypes.String},
		{Name: "country", Type: arrow.BinaryTypes.String},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, other)
	defer b.Release()
	b.Field(0).(*array.StringBuilder).Append("e-1")
	b.Field(1).(*array.StringBuilder).Append("BR")
	rec := b.NewRecordBatch()
	defer rec.Release()
	rdr, err := array.NewRecordReader(other, []arrow.RecordBatch{rec})
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Release()

	_, err = tbl.Overwrite(ctx, rdr, nil, sdk.WriteOptions{})
	if err == nil {
		t.Fatal("an overwrite with other columns went through")
	}
	for _, want := range []string{"occurred_at", "country", "does not alter"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	if got := parquetOnDisk(t, tbl); got != onDisk {
		t.Errorf("a refused overwrite wrote %d files", got-onDisk)
	}
}

// A MISSING TABLE IS CREATED FROM THE ROWS' ARROW SCHEMA, which is typed:
// a model's first run. It is copy-on-write like every created table.
func TestAnOverwriteCreatesTheTableFromTheRowsSchema(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "silver", Name: "events", CreateTable: yes()}
	res, err := tbl.Overwrite(ctx, arrowRows(t, 3, 0), nil, sdk.WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TableCreated || res.RowsLoaded != 3 {
		t.Errorf("result %+v, want the table created with 3 rows", res)
	}
	created, err := tbl.Catalog.Conn.LoadTable(ctx, tbl.identifier())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range events {
		if _, ok := created.Schema().FindFieldByName(c.Name); !ok {
			t.Errorf("the created table has no %s", c.Name)
		}
	}
	if got := created.Properties()[table.WriteDeleteModeKey]; got != copyOnWrite {
		t.Errorf("%s = %q, want %s", table.WriteDeleteModeKey, got, copyOnWrite)
	}

	without := Table{Catalog: tbl.Catalog, Namespace: "silver", Name: "other", CreateTable: no()}
	if _, err := without.Overwrite(ctx, arrowRows(t, 1, 0), nil, sdk.WriteOptions{}); err == nil || !strings.Contains(err.Error(), "CreateTable is false") {
		t.Errorf("a missing table without CreateTable: %v", err)
	}
}

// NO ROWS EMPTY THE TABLE: a rebuilt model whose query returned nothing.
func TestAnOverwriteWithNoRowsEmptiesTheTable(t *testing.T) {
	tbl := tenFiles(t)
	if _, err := tbl.Overwrite(context.Background(), arrowRows(t, 0, 0), nil, sdk.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
	if files, records := planned(t, tbl); files != 0 || records != 0 {
		t.Errorf("%d files, %d records; want an empty table", files, records)
	}
}
