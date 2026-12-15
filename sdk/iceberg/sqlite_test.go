package iceberg

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite" // the consumer's import: the "sqlite" driver the SQLite catalog opens
)

// A LAKE WITH NO SERVER: the catalog is a SQLite file and the warehouse a
// directory, and everything the destination does works on them -- create,
// append, plan, maintain, the batch key -- and survives the process, because
// the file is the catalog.
func TestASQLiteCatalogIsALakeInAFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	lake := Catalog{
		Name:      "sqlite-lake",
		Type:      SQLite,
		DSN:       "file:" + filepath.Join(dir, "catalog.db"),
		Warehouse: "file://" + filepath.Join(dir, "warehouse"),
	}
	t.Cleanup(func() { opened.forget(lake.Name) })

	tbl := Table{Catalog: lake, Namespace: "bronze", Name: "events", CreateTable: yes()}
	writeBatches(t, tbl, 6)

	plan, err := tbl.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Files) != 6 {
		t.Fatalf("%d files after six appends, want 6", len(plan.Files))
	}
	if landed, err := tbl.Landed(ctx, "plan-5"); err != nil || !landed {
		t.Fatalf("Landed(plan-5) = %v, %v; want true", landed, err)
	}

	rep, err := tbl.Maintain(ctx, DefaultMaintenance())
	if err != nil {
		t.Fatal(err)
	}
	if rep.FilesRewritten != 6 || rep.FilesWritten != 1 {
		t.Errorf("maintenance compacted %d files into %d, want 6 into 1", rep.FilesRewritten, rep.FilesWritten)
	}

	// Another process opening the same file: the table is there, compacted.
	opened.forget(lake.Name)
	plan, err = tbl.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var records int64
	for _, f := range plan.Files {
		records += f.Records
	}
	if len(plan.Files) != 1 || records != 12 {
		t.Errorf("reopened: %d files, %d records; want 1 file, 12 records", len(plan.Files), records)
	}
}

// NO DRIVER, NO GUESS: the destination imports no SQLite, so a consumer who
// forgot the blank import is told which two to choose from, and the DSN is
// not in the message.
func TestASQLiteCatalogWithoutADriverNamesBothImports(t *testing.T) {
	saved := sqliteDrivers
	sqliteDrivers = []string{"no-such-sqlite"}
	t.Cleanup(func() { sqliteDrivers = saved })

	lake := Catalog{Name: "no-driver", Type: SQLite, DSN: "file:/tmp/secret-path.db"}
	t.Cleanup(func() { opened.forget(lake.Name) })
	_, err := lake.Open(context.Background())
	if err == nil {
		t.Fatal("opened a SQLite catalog with no driver registered")
	}
	for _, want := range []string{`"no-driver"`, "sqlite", "modernc.org/sqlite", "github.com/mattn/go-sqlite3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "secret-path") {
		t.Errorf("error %q echoes the DSN", err)
	}
}
