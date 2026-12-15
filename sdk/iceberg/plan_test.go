package iceberg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/sdk"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
)

// writeBatches writes n batches of two rows, one snapshot each.
func writeBatches(t *testing.T, tbl Table, n int) {
	t.Helper()
	for i := range n {
		opt := sdk.WriteOptions{Columns: events.Names(), Schema: events, BatchKey: fmt.Sprintf("plan-%d", i)}
		if _, err := tbl.Write(context.Background(), eventRows(2, 2*i), opt); err != nil {
			t.Fatal(err)
		}
	}
}

func loadEvents(t *testing.T, tbl Table) *table.Table {
	t.Helper()
	got, err := tbl.Catalog.Conn.LoadTable(context.Background(), catalog.ToIdentifier("bronze", "events"))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// THE PLAN IS THE CURRENT SNAPSHOT'S FILES AND SCHEMA: one file per append
// on an unpartitioned table, the records they hold, and the field ids the
// table was created with -- what a reader matches Parquet columns by.
func TestPlanListsTheCurrentSnapshotsFiles(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	writeBatches(t, tbl, 3)

	plan, err := tbl.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cur := loadEvents(t, tbl)
	if plan.SnapshotID != cur.CurrentSnapshot().SnapshotID {
		t.Errorf("SnapshotID = %d, want the current %d", plan.SnapshotID, cur.CurrentSnapshot().SnapshotID)
	}
	if plan.Table != "lake.bronze.events" {
		t.Errorf("Table = %q, want lake.bronze.events", plan.Table)
	}
	var records int64
	for _, f := range plan.Files {
		records += f.Records
		if f.Bytes <= 0 || !strings.HasSuffix(f.Path, ".parquet") {
			t.Errorf("file %+v: want a Parquet path with a size", f)
		}
	}
	if len(plan.Files) != 3 || records != 6 {
		t.Errorf("%d files and %d records, want 3 and 6", len(plan.Files), records)
	}
	for _, name := range events.Names() {
		got, ok := plan.Schema.FindFieldByName(name)
		want, _ := cur.Schema().FindFieldByName(name)
		if !ok || got.ID != want.ID {
			t.Errorf("column %s: field id %d, want %d", name, got.ID, want.ID)
		}
	}
}

// A PAST SNAPSHOT PLANS WHAT WAS THERE THEN, and one that does not exist is
// an error naming it, not the current table.
func TestPlanAtSnapshot(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	writeBatches(t, tbl, 3)
	first := loadEvents(t, tbl).Metadata().Snapshots()[0].SnapshotID

	plan, err := tbl.Plan(ctx, AtSnapshot(first))
	if err != nil {
		t.Fatal(err)
	}
	if plan.SnapshotID != first || len(plan.Files) != 1 {
		t.Errorf("AtSnapshot(%d): snapshot %d with %d files, want 1 file", first, plan.SnapshotID, len(plan.Files))
	}
	if _, err := tbl.Plan(ctx, AtSnapshot(999)); err == nil || !strings.Contains(err.Error(), "999") {
		t.Errorf("AtSnapshot(999) = %v; want an error naming 999", err)
	}
	if _, err := tbl.Plan(ctx, AtSnapshot(first), AsOf(time.Now())); err == nil {
		t.Error("AtSnapshot and AsOf together: want an error")
	}
}

// AS OF AN INSTANT IS THE SNAPSHOT CURRENT THEN; before the history starts
// nothing was, and the error says where the history starts.
func TestPlanAsOf(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	before := time.Now().Add(-time.Hour)
	writeBatches(t, tbl, 2)

	plan, err := tbl.Plan(ctx, AsOf(time.Now().Add(time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	if plan.SnapshotID != loadEvents(t, tbl).CurrentSnapshot().SnapshotID {
		t.Errorf("AsOf(now) planned snapshot %d, want the current one", plan.SnapshotID)
	}
	if _, err := tbl.Plan(ctx, AsOf(before)); err == nil || !strings.Contains(err.Error(), "history starts") {
		t.Errorf("AsOf before the first snapshot = %v; want an error saying where the history starts", err)
	}
}

// A RENAMED COLUMN KEEPS ITS FIELD ID, the added one gets a new id, the
// current plan lists the files of both schemas, and a snapshot from before
// the rename plans with the schema it was written with (the S4 case).
func TestPlanCarriesTheSnapshotsSchema(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	writeBatches(t, tbl, 1)
	before := loadEvents(t, tbl)
	amount, _ := before.Schema().FindFieldByName("amount")
	first := before.CurrentSnapshot().SnapshotID

	txn := before.NewTransaction()
	us := txn.UpdateSchema(true, false)
	us.RenameColumn([]string{"amount"}, "value").AddColumn([]string{"note"}, ice.PrimitiveTypes.String, "", false, nil)
	if err := us.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	renamed := sdk.Schema{events[0], events[1], {Name: "value", Type: sdk.TypeNumeric}, events[3], {Name: "note", Type: sdk.TypeString}}
	rows := []sdk.Envelope{row("e-9", fields{
		"event_id": "e-9", "occurred_at": "2026-11-09T10:00:00Z", "value": "9.50",
		"ingestion_loaded_at": loadedAt, "note": "after the rename",
	})}
	if _, err := tbl.Write(ctx, rows, sdk.WriteOptions{Columns: renamed.Names(), Schema: renamed, BatchKey: "renamed"}); err != nil {
		t.Fatal(err)
	}

	plan, err := tbl.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	value, ok := plan.Schema.FindFieldByName("value")
	if !ok || value.ID != amount.ID {
		t.Errorf("value: field id %d, want amount's %d", value.ID, amount.ID)
	}
	if note, ok := plan.Schema.FindFieldByName("note"); !ok || note.ID == amount.ID {
		t.Errorf("note: %+v, want a column with a new field id", note)
	}
	if len(plan.Files) != 2 {
		t.Errorf("%d files, want the 2 written before and after the rename", len(plan.Files))
	}

	old, err := tbl.Plan(ctx, AtSnapshot(first))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := old.Schema.FindFieldByName("amount"); !ok {
		t.Errorf("the first snapshot planned with %v, want the schema it was written with, with amount", old.Schema)
	}
}

// A TABLE WITH NO SNAPSHOT IS AN EMPTY PLAN, NOT AN ERROR: the reader makes
// an empty view with the columns. A missing table is an error that still
// matches catalog.ErrNoSuchTable.
func TestPlanOfAnEmptyOrMissingTable(t *testing.T) {
	ctx := context.Background()
	lake := onDisk(t)
	tbl := Table{Catalog: lake, Namespace: "bronze", Name: "events"}

	if _, err := tbl.Plan(ctx); !errors.Is(err, catalog.ErrNoSuchTable) {
		t.Errorf("Plan of a missing table = %v; want catalog.ErrNoSuchTable", err)
	}

	if err := lake.Conn.CreateNamespace(ctx, catalog.ToIdentifier("bronze"), nil); err != nil {
		t.Fatal(err)
	}
	sc, err := IcebergSchema(events)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lake.Conn.CreateTable(ctx, catalog.ToIdentifier("bronze", "events"), sc); err != nil {
		t.Fatal(err)
	}
	plan, err := tbl.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if plan.SnapshotID != 0 || len(plan.Files) != 0 || plan.Schema.NumFields() != len(events) {
		t.Errorf("empty table: snapshot %d, %d files, %d columns; want 0, 0, %d",
			plan.SnapshotID, len(plan.Files), plan.Schema.NumFields(), len(events))
	}
}

// A DELETE FILE NEVER REACHES A READER: a merge-on-read delete makes one, and
// the plan refuses naming the data file it applies to.
func TestPlanRefusesDeleteFiles(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	writeBatches(t, tbl, 1)

	txn := loadEvents(t, tbl).NewTransaction()
	if err := txn.SetProperties(ice.Properties{table.WriteDeleteModeKey: table.WriteModeMergeOnRead}); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	txn = loadEvents(t, tbl).NewTransaction()
	if err := txn.Delete(ctx, ice.EqualTo(ice.Reference("event_id"), "e-0"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	_, err := tbl.Plan(ctx)
	if !errors.Is(err, ErrDeleteFiles) || !strings.Contains(err.Error(), ".parquet") {
		t.Errorf("Plan with a delete file = %v; want ErrDeleteFiles naming the data file", err)
	}
}

// THE PLAN OPENS NO DATA FILE: with every Parquet gone from disk it still
// lists them, because it read only metadata and manifests.
func TestPlanOpensNoDataFile(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	writeBatches(t, tbl, 3)
	plan, err := tbl.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range plan.Files {
		if err := os.Remove(strings.TrimPrefix(f.Path, "file://")); err != nil {
			t.Fatal(err)
		}
	}

	again, err := tbl.Plan(ctx)
	if err != nil {
		t.Fatalf("Plan with the data files gone: %v; it must not open them", err)
	}
	if len(again.Files) != 3 {
		t.Errorf("%d files, want 3", len(again.Files))
	}
}
