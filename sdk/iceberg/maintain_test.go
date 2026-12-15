package iceberg

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"brevis.sh/brevis/sdk"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
)

// appended is a table of n appends of one row each, under batch keys
// "m-0".."m-<n-1>": the shape the gateway's sink leaves, one file, one
// manifest and one snapshot per flush.
func appended(t *testing.T, n int) Table {
	t.Helper()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	for i := range n {
		opt := sdk.WriteOptions{Columns: events.Names(), Schema: events, BatchKey: fmt.Sprintf("m-%d", i)}
		if _, err := tbl.Write(context.Background(), eventRows(1, i), opt); err != nil {
			t.Fatal(err)
		}
	}
	return tbl
}

func current(t *testing.T, tbl Table) *table.Table {
	t.Helper()
	got, err := tbl.Catalog.Conn.LoadTable(context.Background(), catalog.ToIdentifier("bronze", "events"))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func dataFiles(t *testing.T, tbl Table) int {
	t.Helper()
	tasks, err := current(t, tbl).Scan().PlanFiles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(tasks)
}

func manifests(t *testing.T, tbl Table) int {
	t.Helper()
	ctx := context.Background()
	cur := current(t, tbl)
	fs, err := cur.FS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, err := cur.CurrentSnapshot().Manifests(ctx, fs)
	if err != nil {
		t.Fatal(err)
	}
	return len(got)
}

// contents is every row as event_id -> amount; a row read twice fails the
// test, so equal contents are the same rows, each once.
func contents(t *testing.T, tbl Table) map[string]string {
	t.Helper()
	ctx := context.Background()
	at, err := current(t, tbl).Scan(table.WithSelectedFields("event_id", "amount")).ToArrowTable(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer at.Release()
	out := map[string]string{}
	rdr := array.NewTableReader(at, 0)
	defer rdr.Release()
	for rdr.Next() {
		rec := rdr.RecordBatch()
		ids, amounts := rec.Column(0), rec.Column(1)
		for i := range int(rec.NumRows()) {
			id := ids.ValueStr(i)
			if _, dup := out[id]; dup {
				t.Fatalf("row %s is in the table twice", id)
			}
			out[id] = amounts.ValueStr(i)
		}
	}
	return out
}

func sameContents(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d rows, want %d", len(got), len(want))
	}
	for id, amount := range want {
		if got[id] != amount {
			t.Fatalf("row %s: amount %q, want %q", id, got[id], amount)
		}
	}
}

// TWO HUNDRED APPENDS BECOME ONE FILE, AND NOTHING ELSE CHANGES: the same
// rows with the same amounts, a snapshot that says compaction made it, and
// a batch key from before still found, because compaction expires nothing.
func TestCompactTurnsTwoHundredAppendsIntoOneFile(t *testing.T) {
	tbl := appended(t, 200)
	before := contents(t, tbl)

	rep, err := tbl.Maintain(context.Background(), Maintenance{Compact: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.FilesRewritten != 200 || rep.FilesWritten != 1 || rep.BytesRewritten <= 0 {
		t.Errorf("report %+v, want 200 files rewritten into 1", rep)
	}
	if n := dataFiles(t, tbl); n != 1 {
		t.Errorf("%d data files after compaction, want 1", n)
	}
	sameContents(t, contents(t, tbl), before)
	if got := current(t, tbl).CurrentSnapshot().Summary.Properties[maintenanceProperty]; got != "compact" {
		t.Errorf("the compaction snapshot says %s=%q, want compact", maintenanceProperty, got)
	}
	if landed, err := tbl.Landed(context.Background(), "m-0"); err != nil || !landed {
		t.Errorf("Landed(m-0) after compaction = %v, %v; want true", landed, err)
	}
}

// A COMPACTION WHOSE TABLE MOVED IS APPLIED TO THE NEW BASE, NOT REDONE:
// planned and rewritten on 20 files, it meets a 21st appended before its
// commit, reloads, and commits the same result on top of it. The append
// stays, nothing is doubled. iceberg-go's own retry is turned off on this
// table, so the reload is Maintain's: a catalog that raises the conflict
// raw gets no other.
func TestCompactReappliesOnAMovedTable(t *testing.T) {
	tbl := appended(t, 20)
	ctx := context.Background()
	cat, err := tbl.Catalog.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	txn := current(t, tbl).NewTransaction()
	if err := txn.SetProperties(map[string]string{table.CommitNumRetriesKey: "0"}); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	stale := current(t, tbl)
	opt := sdk.WriteOptions{Columns: events.Names(), Schema: events, BatchKey: "late"}
	if _, err := tbl.Write(ctx, eventRows(1, 500), opt); err != nil {
		t.Fatal(err)
	}
	before := contents(t, tbl)

	var rep MaintenanceReport
	if _, err := tbl.compact(ctx, cat, stale, Maintenance{Compact: true}, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.FilesRewritten != 20 || len(rep.Skipped) != 0 {
		t.Errorf("report %+v, want the 20 planned files rewritten", rep)
	}
	if n := dataFiles(t, tbl); n != 2 {
		t.Errorf("%d data files, want the compacted one and the late append", n)
	}
	sameContents(t, contents(t, tbl), before)
}

// A WRITER APPENDING ALL ALONG DOES NOT LOSE OR DOUBLE A ROW: every append
// that returned is in the table once, and the files appended meanwhile
// stay. Every 200 ms is far above the gateway's cadence, a flush a minute
// per stream; a writer faster than a compaction's commit (tens of
// milliseconds here) would win every race and starve it.
func TestCompactWhileAWriterAppends(t *testing.T) {
	tbl := appended(t, 60)
	ctx := context.Background()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var landed []int
	var werr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		w := Table{Catalog: tbl.Catalog, Namespace: "bronze", Name: "events"}
		for i := 1000; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
			opt := sdk.WriteOptions{Columns: events.Names(), Schema: events, BatchKey: fmt.Sprintf("w-%d", i)}
			if _, err := w.Write(ctx, eventRows(1, i), opt); err != nil {
				werr = err
				return
			}
			landed = append(landed, i)
		}
	}()

	rep, err := tbl.Maintain(ctx, Maintenance{Compact: true})
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if werr != nil {
		t.Fatalf("the writer failed: %v", werr)
	}
	if rep.FilesRewritten != 60 {
		t.Errorf("FilesRewritten = %d, want the 60 files compaction planned", rep.FilesRewritten)
	}
	got := contents(t, tbl)
	if len(got) != 60+len(landed) {
		t.Errorf("%d rows, want the 60 compacted and the %d appended meanwhile", len(got), len(landed))
	}
	for _, i := range landed {
		if _, ok := got[fmt.Sprintf("e-%d", i)]; !ok {
			t.Errorf("row e-%d was appended during the compaction and is gone", i)
		}
	}
}

// TWO COMPACTIONS OF THE SAME FILES: the first commits, and the second,
// planned on the same snapshot, finds its input gone and gives up without
// an error, saying so. The table is the first one's.
func TestTheSecondOfTwoCompactionsGivesUp(t *testing.T) {
	tbl := appended(t, 20)
	ctx := context.Background()
	before := contents(t, tbl)
	cat, err := tbl.Catalog.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stale := current(t, tbl)

	var first, second MaintenanceReport
	if _, err := tbl.compact(ctx, cat, current(t, tbl), Maintenance{Compact: true}, &first); err != nil {
		t.Fatal(err)
	}
	if _, err := tbl.compact(ctx, cat, stale, Maintenance{Compact: true}, &second); err != nil {
		t.Fatalf("the second compaction: %v; want it to give up without an error", err)
	}
	if first.FilesRewritten != 20 {
		t.Errorf("the first compaction rewrote %d files, want 20", first.FilesRewritten)
	}
	if second.FilesRewritten != 0 || len(second.Skipped) != 1 || !strings.Contains(second.Skipped[0], "another maintenance") {
		t.Errorf("the second report is %+v; want nothing rewritten and the reason in Skipped", second)
	}
	if n := dataFiles(t, tbl); n != 1 {
		t.Errorf("%d data files, want the first compaction's 1", n)
	}
	sameContents(t, contents(t, tbl), before)
}

// ONE MANIFEST PER APPEND BECOMES ONE.
func TestRewriteManifestsMergesOnePerAppend(t *testing.T) {
	tbl := appended(t, 200)
	if n := manifests(t, tbl); n != 200 {
		t.Fatalf("%d manifests before, want one per append", n)
	}
	rep, err := tbl.Maintain(context.Background(), Maintenance{RewriteManifests: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ManifestsRewritten != 200 {
		t.Errorf("ManifestsRewritten = %d, want 200", rep.ManifestsRewritten)
	}
	if n := manifests(t, tbl); n != 1 {
		t.Errorf("%d manifests after, want 1", n)
	}
}

// EXPIRY KEEPS RetainLast, AND KeepHistorySince HOLDS IT.
func TestExpiryKeepsTheLastAndCanBeHeld(t *testing.T) {
	tbl := appended(t, 12)
	time.Sleep(10 * time.Millisecond)
	ctx := context.Background()
	m := Maintenance{ExpireOlderThan: time.Millisecond, RetainLast: 3, KeepHistorySince: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)}

	rep, err := tbl.Maintain(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(current(t, tbl).Metadata().Snapshots()); n != 12 || rep.SnapshotsExpired != 0 {
		t.Errorf("held: %d snapshots, %d expired; want all 12 kept", n, rep.SnapshotsExpired)
	}
	if len(rep.Skipped) != 1 || !strings.Contains(rep.Skipped[0], "2026-12-14T10:00:00Z") {
		t.Errorf("Skipped = %q; want the hold and its time", rep.Skipped)
	}

	m.KeepHistorySince = time.Time{}
	if rep, err = tbl.Maintain(ctx, m); err != nil {
		t.Fatal(err)
	}
	if n := len(current(t, tbl).Metadata().Snapshots()); n != 3 || rep.SnapshotsExpired != 9 {
		t.Errorf("%d snapshots left, %d expired; want 3 left and 9 expired", n, rep.SnapshotsExpired)
	}
}

// orphanPair puts two Parquet files no snapshot references in the table's
// data directory: one four days old, one new.
func orphanPair(t *testing.T, tbl Table) (old, fresh string) {
	t.Helper()
	dir := filepath.Join(strings.TrimPrefix(current(t, tbl).Location(), "file://"), "data")
	old, fresh = filepath.Join(dir, "orphan-old.parquet"), filepath.Join(dir, "orphan-new.parquet")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("not referenced"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-4 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	return old, fresh
}

// AN ORPHAN PAST THE AGE GOES, A NEW ONE STAYS, AND UNDER A DAY IS REFUSED.
func TestOrphansPastTheAgeAreRemoved(t *testing.T) {
	tbl := appended(t, 3)
	ctx := context.Background()
	old, fresh := orphanPair(t, tbl)

	if _, err := tbl.Maintain(ctx, Maintenance{OrphansOlderThan: 23 * time.Hour}); err == nil {
		t.Error("OrphansOlderThan of 23h was accepted; want it refused")
	}
	rep, err := tbl.Maintain(ctx, Maintenance{OrphansOlderThan: 3 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OrphansRemoved != 1 {
		t.Errorf("OrphansRemoved = %d, want 1", rep.OrphansRemoved)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the four-day-old orphan is still there (%v)", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("the new orphan is gone: %v", err)
	}
	if n := dataFiles(t, tbl); n != 3 {
		t.Errorf("%d data files after removing orphans, want the 3 the table references", n)
	}
}

// A DRY RUN CHANGES NOTHING, AND REPORTS WHAT EACH STEP WOULD DO: the same
// compaction a real run then does, and the orphan it would remove.
func TestADryRunReportsAndChangesNothing(t *testing.T) {
	tbl := appended(t, 20)
	ctx := context.Background()
	old, _ := orphanPair(t, tbl)
	snap := current(t, tbl).CurrentSnapshot().SnapshotID
	m := DefaultMaintenance()
	m.DryRun = true

	dry, err := tbl.Maintain(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if got := current(t, tbl).CurrentSnapshot().SnapshotID; got != snap {
		t.Errorf("the dry run moved the table from snapshot %d to %d", snap, got)
	}
	if _, err := os.Stat(old); err != nil {
		t.Errorf("the dry run removed an orphan: %v", err)
	}
	if dry.FilesRewritten != 20 || dry.FilesWritten != 1 || dry.ManifestsRewritten != 20 || dry.OrphansRemoved != 1 {
		t.Errorf("dry run report %+v; want 20 files into 1, 20 manifests, 1 orphan", dry)
	}

	real, err := tbl.Maintain(ctx, Maintenance{Compact: true})
	if err != nil {
		t.Fatal(err)
	}
	if real.FilesRewritten != dry.FilesRewritten || real.FilesWritten != dry.FilesWritten || real.BytesRewritten != dry.BytesRewritten {
		t.Errorf("the real compaction %+v is not the one the dry run reported %+v", real, dry)
	}
}

// RetainLast UNDER ONE IS REFUSED, AND THE DEFAULTS RUN ON A SMALL TABLE.
func TestTheDefaultsRunAndRetainLastIsChecked(t *testing.T) {
	tbl := appended(t, 3)
	ctx := context.Background()
	if _, err := tbl.Maintain(ctx, Maintenance{ExpireOlderThan: time.Hour}); err == nil {
		t.Error("RetainLast of 0 with ExpireOlderThan was accepted; want it refused")
	}
	rep, err := tbl.Maintain(ctx, DefaultMaintenance())
	if err != nil {
		t.Fatal(err)
	}
	if rep.FilesRewritten != 0 || rep.SnapshotsExpired != 0 || rep.OrphansRemoved != 0 {
		t.Errorf("the defaults on three small appends did %+v; want no compaction (under five files), no expiry, no orphan", rep)
	}
	if n := dataFiles(t, tbl); n != 3 {
		t.Errorf("%d data files, want 3", n)
	}
}
