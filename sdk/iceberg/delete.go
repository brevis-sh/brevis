package iceberg

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"brevis.sh/brevis/sdk"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
)

// copyOnWrite is the only write mode this module commits in: Table.Plan
// refuses a snapshot with delete files, because a reader of the file list
// alone would count deleted rows. Created tables say it for all three
// row-level operations, so that Spark or Trino writing to them do not switch
// to merge-on-read on their own.
const copyOnWrite = table.WriteModeCopyOnWrite

// rowLevelModes are the table properties that choose how a row-level
// operation writes. iceberg-go names only the delete one; the other two are
// the Iceberg spec's, which Spark reads.
var rowLevelModes = []string{table.WriteDeleteModeKey, "write.update.mode", "write.merge.mode"}

// Delete removes the rows filter matches, copy-on-write: each data file that
// may hold a matching row is rewritten without it, and no delete file is
// written. "May": iceberg-go chooses the files by their column bounds, so a
// file whose min and max straddle a value is rewritten even when no row of
// it matches. A filter no file's bounds admit commits nothing.
//
// filter is iceberg-go's own expression -- iceberg.EqualTo, IsIn,
// GreaterThanEqual -- on column names. Every row is iceberg.AlwaysTrue{},
// said explicitly: a nil filter is refused, not read as "all".
//
// opt carries the BatchKey and nothing else: a key that already names a
// snapshot deletes nothing and reports already-committed, as an append does.
// The result's RowsLoaded is the rows REMOVED, Objects the files the
// rewrite wrote, BytesStaged their size.
//
// shortcut: a file the bounds admit but that holds no match is rewritten
// unchanged; reading every candidate first to skip it costs a full read.
func (t Table) Delete(ctx context.Context, filter ice.BooleanExpression, opt sdk.WriteOptions) (*sdk.LoadResult, error) {
	start := time.Now()
	res := &sdk.LoadResult{Strategy: "delete", Format: "parquet", Dedup: sdk.DedupNone}
	done := func(err error) (*sdk.LoadResult, error) {
		res.Duration = time.Since(start)
		return res, err
	}
	if err := t.check(); err != nil {
		return done(err)
	}
	if filter == nil {
		return done(fmt.Errorf("iceberg: Delete on %s needs a filter; to remove every row, pass iceberg.AlwaysTrue{}", t.Describe()))
	}
	if err := t.refuseRowLevel("Delete", opt); err != nil {
		return done(err)
	}
	cat, err := t.Catalog.Open(ctx)
	if err != nil {
		return done(err)
	}
	tbl, err := cat.LoadTable(ctx, t.identifier())
	if errors.Is(err, catalog.ErrNoSuchTable) {
		return done(fmt.Errorf("iceberg: Delete on %s: the table does not exist", t.Describe()))
	}
	if err != nil {
		return done(fmt.Errorf("iceberg: loading %s: %w", t.Describe(), err))
	}
	if err := t.checkCopyOnWrite(tbl); err != nil {
		return done(err)
	}

	before := snapshotID(tbl)
	props := summary(opt)
	var already *table.Snapshot
	tbl, err = t.retry(ctx, cat, tbl, "deleting from", func(tbl *table.Table) (*table.Table, error) {
		if already = committed(tbl, opt.BatchKey); already != nil {
			return tbl, nil
		}
		// Checked again on every attempt: the table reloaded after a
		// conflict is another writer's, and may have been switched.
		if err := t.checkCopyOnWrite(tbl); err != nil {
			return nil, err
		}
		// iceberg-go commits an empty snapshot for a filter that touches no
		// file; its own planner, on metadata, says whether one could.
		tasks, err := tbl.Scan(table.WithRowFilter(filter)).PlanFiles(ctx)
		if err != nil {
			return nil, err
		}
		if len(tasks) == 0 {
			return tbl, nil
		}
		txn := tbl.NewTransaction()
		if err := txn.Delete(ctx, filter, props); err != nil {
			return nil, err
		}
		return txn.Commit(ctx)
	})
	if err != nil {
		return done(err)
	}
	if already != nil {
		res.Strategy = strategyAlreadyCommitted
		res.RowsLoaded = removedRows(already)
		return done(nil)
	}
	if snap := tbl.CurrentSnapshot(); snap != nil && snap.SnapshotID != before {
		res.RowsLoaded = removedRows(snap)
		res.BytesStaged = summaryInt(snap, "added-files-size")
		res.Objects = addedFiles(ctx, tbl, snap)
	}
	return done(nil)
}

// refuseRowLevel is refuse for Delete and Overwrite: of WriteOptions they
// honor the BatchKey, and every other field set is refused by name rather
// than ignored. Run is what the engine knows, not an option.
func (t Table) refuseRowLevel(op string, opt sdk.WriteOptions) error {
	set := map[string]bool{
		"Columns":     len(opt.Columns) > 0,
		"Schema":      len(opt.Schema) > 0,
		"Discovered":  len(opt.Discovered) > 0,
		"PartitionBy": opt.PartitionBy != "",
		"FoldsCase":   opt.FoldsCase,
		"Dedup":       opt.Dedup != "" && opt.Dedup != sdk.DedupNone,
		"DedupKey":    opt.DedupKey != "",
	}
	for _, name := range []string{"Columns", "Schema", "Discovered", "PartitionBy", "FoldsCase", "Dedup", "DedupKey"} {
		if set[name] {
			return fmt.Errorf("iceberg: %s on %s takes a BatchKey and no %s; the rows' shape is the table's", op, t.Describe(), name)
		}
	}
	return nil
}

// checkCopyOnWrite refuses a table set to merge-on-read by someone else:
// iceberg-go would honor it and write delete files, and Plan would then
// refuse the table.
func (t Table) checkCopyOnWrite(tbl *table.Table) error {
	if mode := tbl.Properties().Get(table.WriteDeleteModeKey, table.WriteDeleteModeDefault); mode != copyOnWrite {
		return fmt.Errorf("iceberg: %s has %s=%s, and a merge-on-read delete writes delete files, which Plan refuses; "+
			"set it to %s", t.Describe(), table.WriteDeleteModeKey, mode, copyOnWrite)
	}
	return nil
}

func snapshotID(tbl *table.Table) int64 {
	if snap := tbl.CurrentSnapshot(); snap != nil {
		return snap.SnapshotID
	}
	return 0
}

// removedRows is what a copy-on-write snapshot took out of the table: it
// removes whole files and adds them back rewritten, so its summary counts
// the files' records on both sides, and the rows gone are the difference.
func removedRows(snap *table.Snapshot) int64 {
	return summaryInt(snap, "deleted-records") - summaryInt(snap, "added-records")
}

// summaryInt reads one counter of a snapshot's summary; zero when absent.
func summaryInt(snap *table.Snapshot, key string) int64 {
	if snap.Summary == nil {
		return 0
	}
	v, _ := strconv.ParseInt(snap.Summary.Properties[key], 10, 64)
	return v
}
