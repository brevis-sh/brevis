package iceberg

import (
	"context"
	"errors"
	"strings"
	"testing"

	"brevis.sh/brevis/sdk"
	"github.com/apache/iceberg-go/catalog"
)

// LANDED ANSWERS BY THE BATCH KEY THE WRITE PUT IN THE SNAPSHOT: a writer
// that gave up on a commit asks this before it calls the batch lost, so
// "yes" is a snapshot with that key and "no" is a table read in full that
// has none.
func TestLandedFindsTheSnapshotTheBatchKeyNamed(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	opt := sdk.WriteOptions{Columns: events.Names(), Schema: events, BatchKey: "2026-12-14T10:00:00Z/1"}
	if _, err := tbl.Write(ctx, eventRows(3, 1), opt); err != nil {
		t.Fatal(err)
	}

	for key, want := range map[string]bool{opt.BatchKey: true, "2026-12-14T10:00:00Z/2": false} {
		got, err := tbl.Landed(ctx, key)
		if err != nil || got != want {
			t.Errorf("Landed(%q) = %v, %v; want %v, nil", key, got, err, want)
		}
	}
}

// "I CANNOT TELL" IS NOT "IT DID NOT LAND": no key, or no table, is an
// error, so the caller does not dead-letter a batch it never looked for.
func TestLandedWithoutAKeyOrATableIsAnError(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events"}

	if got, err := tbl.Landed(ctx, ""); err == nil {
		t.Errorf("Landed(\"\") = %v, nil; want an error", got)
	}

	got, err := tbl.Landed(ctx, "k")
	if err == nil {
		t.Fatalf("Landed on a missing table = %v, nil; want an error", got)
	}
	if !strings.Contains(err.Error(), "bronze") || !strings.Contains(err.Error(), "events") {
		t.Errorf("error %q does not name the table", err)
	}
	if !errors.Is(err, catalog.ErrNoSuchTable) {
		t.Errorf("error %q does not wrap catalog.ErrNoSuchTable", err)
	}
}
