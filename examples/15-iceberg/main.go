// Command 15-iceberg keeps a lake on this machine -- an Iceberg table whose
// catalog is a SQLite file and whose warehouse is a directory -- with no
// server, no cloud and no cgo:
//
//	go run ./15-iceberg
//
// Six loads land six snapshots; a replay of the last one, under the same
// BatchKey, lands nothing; a Delete removes rows by a filter, copy-on-write;
// Plan says what a reader would read; Maintain compacts the small files the
// loads left. The same program serves a lake on S3 with a Postgres catalog by
// changing the Catalog, and nothing else.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/from"
	"brevis.sh/brevis/sdk/iceberg"
	ice "github.com/apache/iceberg-go"

	_ "modernc.org/sqlite" // the SQLite catalog's driver, in pure Go
)

// orders is the table's declaration, the columns the files carry. An Iceberg
// table is created from it, typed, and never inferred from the rows.
var orders = sdk.Schema{
	{Name: "sku", Type: sdk.TypeString, Required: true},
	{Name: "quantity", Type: sdk.TypeInt64},
}

func main() {
	dir, err := os.MkdirTemp("", "brevis-lake-*")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	// Six days of orders, as six files an upstream job dropped; W-2 sells
	// every day.
	var days []string
	for d := 1; d <= 6; d++ {
		day := fmt.Sprintf("2026-09-%02d", d)
		rows := fmt.Sprintf(`{"sku":"W-%d","quantity":%d}`+"\n"+`{"sku":"W-2","quantity":%d}`+"\n", d+2, d, 10*d)
		if err := os.WriteFile(filepath.Join(dir, day+".ndjson"), []byte(rows), 0o600); err != nil {
			log.Fatal(err)
		}
		days = append(days, day)
	}

	lake := iceberg.Catalog{
		Name:      "lake",
		Type:      iceberg.SQLite,
		DSN:       "file:" + filepath.Join(dir, "catalog.db"),
		Warehouse: "file://" + filepath.Join(dir, "warehouse"),
	}
	create := true
	table := iceberg.Table{Catalog: lake, Namespace: "bronze", Name: "orders", CreateTable: &create}

	ctx := context.Background()

	// One load per day, each under its own BatchKey, so one snapshot and one
	// small file per day; then the last day again, as a retried run would. The
	// replay finds its key in the table and lands nothing.
	for _, day := range append(days, days[len(days)-1]) {
		res, err := load(ctx, table, filepath.Join(dir, day+".ndjson"), "orders/"+day)
		if err != nil {
			log.Fatalf("load %s: %v", day, err)
		}
		fmt.Printf("load %s: %s, %d rows\n", day, res.Strategy, res.Rows)
	}

	// Every row of W-2 goes, copy-on-write: the files holding one are rewritten
	// without it, and no delete file is written.
	del, err := table.Delete(ctx, ice.EqualTo(ice.Reference("sku"), "W-2"), sdk.WriteOptions{})
	if err != nil {
		log.Fatalf("delete: %v", err)
	}
	fmt.Printf("delete sku = W-2: %d rows removed\n", del.RowsLoaded)

	// What a reader of the current snapshot reads, from the metadata alone.
	report(ctx, "before maintenance", table)

	// Compaction replaces the small files the loads left with one.
	m, err := table.Maintain(ctx, iceberg.DefaultMaintenance())
	if err != nil {
		log.Fatalf("maintain: %v", err)
	}
	fmt.Printf("maintain: %d files compacted into %d\n", m.FilesRewritten, m.FilesWritten)

	report(ctx, "after maintenance", table)
}

// load reads one day's file into the table, under the day's BatchKey.
func load(ctx context.Context, table iceberg.Table, path, key string) (*sdk.Result, error) {
	data, err := sdk.Extract(ctx, sdk.Source{From: from.Files{Path: path}})
	if err != nil {
		return nil, err
	}
	data = sdk.Transform(data, sdk.Accept("sku", "quantity"))
	return sdk.Load(ctx, data, sdk.Target{To: table, Schema: orders, BatchKey: key})
}

func report(ctx context.Context, when string, table iceberg.Table) {
	plan, err := table.Plan(ctx)
	if err != nil {
		log.Fatalf("plan: %v", err)
	}
	var records int64
	for _, f := range plan.Files {
		records += f.Records
	}
	fmt.Printf("plan %s: snapshot %d, %d files, %d records\n", when, plan.SnapshotID, len(plan.Files), records)
}
