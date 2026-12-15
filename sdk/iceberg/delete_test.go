package iceberg

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"brevis.sh/brevis/sdk"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// tenFiles is a table of ten appends of a thousand rows, e-0 to e-9999,
// one data file each.
func tenFiles(t *testing.T) Table {
	t.Helper()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	for i := range 10 {
		opt := sdk.WriteOptions{Columns: events.Names(), Schema: events, BatchKey: fmt.Sprintf("load-%d", i)}
		if _, err := tbl.Write(context.Background(), eventRows(1000, 1000*i), opt); err != nil {
			t.Fatal(err)
		}
	}
	return tbl
}

// ids is e-from .. e-(from+n-1).
func ids(from, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("e-%d", from+i)
	}
	return out
}

// planned is what Plan says the table holds: files and records. Plan refuses
// a delete file, so a plan at all is the proof there is none.
func planned(t *testing.T, tbl Table) (files int, records int64) {
	t.Helper()
	plan, err := tbl.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan.Files {
		records += f.Records
	}
	return len(plan.Files), records
}

// matching counts the rows a filter matches, reading the data.
func matching(t *testing.T, tbl Table, filter ice.BooleanExpression) int64 {
	t.Helper()
	cat, err := tbl.Catalog.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, err := cat.LoadTable(context.Background(), tbl.identifier())
	if err != nil {
		t.Fatal(err)
	}
	at, err := got.Scan(table.WithRowFilter(filter)).ToArrowTable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer at.Release()
	return at.NumRows()
}

// A DELETE REMOVES EXACTLY WHAT IT MATCHES, copy-on-write: 150 ids in three
// of the ten files are gone, the three files are rewritten without them,
// the other seven are untouched, and the table still plans -- no delete file.
func TestDeleteRemovesExactlyTheMatchingRowsAndWritesNoDeleteFile(t *testing.T) {
	tbl := tenFiles(t)
	gone := append(append(ids(0, 50), ids(1000, 50)...), ids(5000, 50)...)
	filter := ice.IsIn(ice.Reference("event_id"), gone...)

	res, err := tbl.Delete(context.Background(), filter, sdk.WriteOptions{BatchKey: "delete-1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsLoaded != 150 || res.Strategy != "delete" {
		t.Errorf("result: %d rows, strategy %q; want 150 rows removed by delete", res.RowsLoaded, res.Strategy)
	}
	// Three files hold a match; the bounds of a few more admit one, and
	// iceberg-go rewrites those too.
	if len(res.Objects) < 3 || len(res.Objects) > 10 {
		t.Errorf("the delete wrote %d files, want at least the 3 that held a match", len(res.Objects))
	}
	files, records := planned(t, tbl)
	if files != 10 || records != 10000-150 {
		t.Errorf("after the delete: %d files, %d records; want 10 files, %d records", files, records, 10000-150)
	}
	if n := matching(t, tbl, filter); n != 0 {
		t.Errorf("%d deleted rows are still read", n)
	}
	if n := matching(t, tbl, ice.EqualTo(ice.Reference("event_id"), "e-50")); n != 1 {
		t.Errorf("e-50, beside the deleted ones in the first file, is read %d times; want 1", n)
	}
}

// A FILTER NO FILE'S BOUNDS ADMIT COMMITS NOTHING: iceberg-go would commit
// an empty snapshot, and the history would say a delete ran.
func TestADeleteMatchingNothingCommitsNothing(t *testing.T) {
	tbl := tenFiles(t)
	before := snapshotID(loadEvents(t, tbl))

	res, err := tbl.Delete(context.Background(), ice.EqualTo(ice.Reference("event_id"), "nope"), sdk.WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsLoaded != 0 {
		t.Errorf("RowsLoaded = %d, want 0", res.RowsLoaded)
	}
	if after := snapshotID(loadEvents(t, tbl)); after != before {
		t.Errorf("the current snapshot moved from %d to %d on a delete that matched nothing", before, after)
	}
}

// THE BATCH KEY MAKES A DELETE HAPPEN ONCE: the same ids land again after
// the first delete, and a replay of that delete, under its key, leaves them.
func TestADeleteWithTheSameBatchKeyTwiceDeletesOnce(t *testing.T) {
	ctx := context.Background()
	tbl := tenFiles(t)
	filter := ice.IsIn(ice.Reference("event_id"), ids(0, 10)...)
	if _, err := tbl.Delete(ctx, filter, sdk.WriteOptions{BatchKey: "delete-once"}); err != nil {
		t.Fatal(err)
	}
	opt := sdk.WriteOptions{Columns: events.Names(), Schema: events, BatchKey: "reload"}
	if _, err := tbl.Write(ctx, eventRows(10, 0), opt); err != nil {
		t.Fatal(err)
	}

	res, err := tbl.Delete(ctx, filter, sdk.WriteOptions{BatchKey: "delete-once"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Strategy != strategyAlreadyCommitted || res.RowsLoaded != 10 {
		t.Errorf("replay: strategy %q, %d rows; want %s, reporting the 10 the first removed", res.Strategy, res.RowsLoaded, strategyAlreadyCommitted)
	}
	if n := matching(t, tbl, filter); n != 10 {
		t.Errorf("%d of the reloaded rows remain, want all 10", n)
	}
	if landed, err := tbl.Landed(ctx, "delete-once"); err != nil || !landed {
		t.Errorf("Landed(delete-once) = %v, %v; want true", landed, err)
	}
}

// MERGE-ON-READ IS REFUSED: a table someone switched would get delete files
// from iceberg-go, and Plan would then refuse it. Nothing is committed.
func TestADeleteRefusesAMergeOnReadTable(t *testing.T) {
	ctx := context.Background()
	tbl := tenFiles(t)
	cur := loadEvents(t, tbl)
	txn := cur.NewTransaction()
	if err := txn.SetProperties(map[string]string{table.WriteDeleteModeKey: table.WriteModeMergeOnRead}); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	before := snapshotID(loadEvents(t, tbl))

	_, err := tbl.Delete(ctx, ice.EqualTo(ice.Reference("event_id"), "e-1"), sdk.WriteOptions{})
	if err == nil || !strings.Contains(err.Error(), "write.delete.mode=merge-on-read") {
		t.Fatalf("error %v does not name write.delete.mode=merge-on-read", err)
	}
	if after := snapshotID(loadEvents(t, tbl)); after != before {
		t.Error("a refused delete committed a snapshot")
	}
}

// A CREATED TABLE SAYS COPY-ON-WRITE for all three row-level operations, so
// another engine writing to it does not switch on its own.
func TestACreatedTableIsCopyOnWrite(t *testing.T) {
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	writeBatches(t, tbl, 1)
	props := loadEvents(t, tbl).Properties()
	for _, k := range []string{"write.delete.mode", "write.update.mode", "write.merge.mode"} {
		if got := props[k]; got != "copy-on-write" {
			t.Errorf("%s = %q, want copy-on-write", k, got)
		}
	}
}

// WHAT A DELETE WILL NOT TAKE is said by name: a nil filter is not "all",
// an option it would ignore is refused, and a missing table is not created.
func TestADeleteRefusesANilFilterAnIgnoredOptionAndAMissingTable(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events"}
	all := ice.AlwaysTrue{}
	cases := []struct {
		name   string
		filter ice.BooleanExpression
		opt    sdk.WriteOptions
		want   string
	}{
		{"nil filter", nil, sdk.WriteOptions{}, "iceberg.AlwaysTrue{}"},
		{"schema", all, sdk.WriteOptions{Schema: events}, "no Schema"},
		{"dedup", all, sdk.WriteOptions{Dedup: sdk.DedupMerge}, "no Dedup"},
		{"missing table", all, sdk.WriteOptions{}, "does not exist"},
	}
	for _, c := range cases {
		_, err := tbl.Delete(ctx, c.filter, c.opt)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v does not say %q", c.name, err, c.want)
		}
	}
}
