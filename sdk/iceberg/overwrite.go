package iceberg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"brevis.sh/brevis/sdk"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
)

// Overwrite replaces the rows filter matches with rows, in one commit: every
// row of the table when filter is nil. It is what a query engine writes a
// model's result with -- the whole table for a rebuild, the keys that came
// in again for an incremental one -- and it is copy-on-write, as Delete is.
//
// rows is Arrow because that is what a query engine hands over, and it is
// read ONCE: its rows become data files before anything is committed, and a
// commit that conflicts with another writer reapplies "delete what filter
// matches, add these files" on the reloaded table. The query is not run
// again, and the filter holds against the table as it is when the commit
// lands. With files already written, iceberg-go commits that as two
// snapshots, a delete and an append, in one catalog commit; both carry the
// BatchKey.
//
// Its columns are the table's, by name, both ways: an overwrite does not
// alter the table unless told to with EvolveSchema, and a missing column
// would land NULL. A table that does not exist is created from the rows'
// Arrow schema when CreateTable says so -- typed, so not inferred --
// partitioned by PartitionBy as Write does.
//
// opt carries the BatchKey and nothing else. RowsLoaded is the rows
// written, Objects their files.
func (t Table) Overwrite(ctx context.Context, rows array.RecordReader, filter ice.BooleanExpression, opt sdk.WriteOptions, how ...OverwriteOption) (*sdk.LoadResult, error) {
	start := time.Now()
	res := &sdk.LoadResult{Strategy: "overwrite", Format: "parquet", Dedup: sdk.DedupNone}
	done := func(err error) (*sdk.LoadResult, error) {
		res.Duration = time.Since(start)
		return res, err
	}
	if err := t.check(); err != nil {
		return done(err)
	}
	if rows == nil {
		return done(fmt.Errorf("iceberg: Overwrite on %s needs rows; to empty the table, Delete with iceberg.AlwaysTrue{}", t.Describe()))
	}
	if err := t.refuseRowLevel("Overwrite", opt); err != nil {
		return done(err)
	}
	evolve, err := t.evolveWanted(filter, how)
	if err != nil {
		return done(err)
	}
	if filter == nil {
		filter = ice.AlwaysTrue{}
	}
	cat, err := t.Catalog.Open(ctx)
	if err != nil {
		return done(err)
	}
	tbl, err := cat.LoadTable(ctx, t.identifier())
	switch {
	case err == nil:
		if err := checkPartition(tbl.Spec(), tbl.Schema(), t.PartitionBy); err != nil {
			return done(err)
		}
	case errors.Is(err, catalog.ErrNoSuchTable):
		if tbl, res.TableCreated, err = t.createFromArrow(ctx, cat, rows.Schema(), opt); err != nil {
			return done(err)
		}
	default:
		return done(fmt.Errorf("iceberg: loading %s: %w", t.Describe(), err))
	}
	if err := t.checkCopyOnWrite(tbl); err != nil {
		return done(err)
	}
	// Before the files are written: a replay writes nothing at all.
	if keyed := lastCommitted(tbl, opt.BatchKey); keyed != nil {
		res.Strategy = strategyAlreadyCommitted
		res.RowsLoaded = summaryInt(keyed, "added-records")
		return done(nil)
	}
	var ev *evolution
	into := tbl
	if evolve {
		if ev, err = t.evolution(tbl, rows.Schema()); err != nil {
			return done(err)
		}
		into = ev.table
	} else if err := t.sameColumns(tbl.Schema(), rows.Schema()); err != nil {
		return done(err)
	}
	staged, err := t.stage(ctx, into, rows)
	if err != nil {
		return done(err)
	}
	return done(t.overwrite(ctx, cat, tbl, staged, filter, ev, opt, res))
}

// stage writes rows as data files of tbl and commits nothing. The batches
// are retained before WriteRecords takes them, because it releases what it
// consumes and the reader releases them too.
func (t Table) stage(ctx context.Context, tbl *table.Table, rows array.RecordReader) ([]ice.DataFile, error) {
	batches := func(yield func(arrow.RecordBatch, error) bool) {
		for rec, err := range array.IterFromReader(rows) {
			if rec != nil {
				rec.Retain()
			}
			if !yield(rec, err) {
				return
			}
		}
	}
	var staged []ice.DataFile
	for df, err := range table.WriteRecords(ctx, tbl, rows.Schema(), batches) {
		if err != nil {
			return nil, fmt.Errorf("iceberg: writing the rows of an overwrite of %s: %w", t.Describe(), err)
		}
		staged = append(staged, df)
	}
	return staged, nil
}

// overwrite commits the staged files in place of what filter matches,
// reapplying both on the reloaded table when another writer got there
// first. The files are never written again. With ev, the schema change goes
// in the same commit, and an attempt refuses a table whose schema moved
// under it: the files carry the field ids of the schema they were written
// for.
func (t Table) overwrite(ctx context.Context, cat catalog.Catalog, tbl *table.Table, staged []ice.DataFile, filter ice.BooleanExpression, ev *evolution, opt sdk.WriteOptions, res *sdk.LoadResult) error {
	props := summary(opt)
	var already *table.Snapshot
	_, err := t.retry(ctx, cat, tbl, "overwriting", func(tbl *table.Table) (*table.Table, error) {
		if already = lastCommitted(tbl, opt.BatchKey); already != nil {
			return tbl, nil
		}
		if err := t.checkCopyOnWrite(tbl); err != nil {
			return nil, err
		}
		txn := tbl.NewTransaction()
		if ev != nil {
			got, err := evolveSchema(tbl, txn, ev.to)
			if err != nil {
				return nil, fmt.Errorf("evolving the schema: %w", err)
			}
			if !got.Schema().Equals(ev.table.Schema()) {
				return nil, fmt.Errorf("its schema changed while the rows were written; run the overwrite again")
			}
		}
		// As in Delete: iceberg-go commits an empty delete snapshot when no
		// file can match, so its planner is asked first.
		tasks, err := tbl.Scan(table.WithRowFilter(filter)).PlanFiles(ctx)
		if err != nil {
			return nil, err
		}
		if len(tasks) > 0 {
			if err := txn.Delete(ctx, filter, props); err != nil {
				return nil, err
			}
		}
		if err := txn.AddDataFiles(ctx, staged, props); err != nil {
			return nil, err
		}
		return txn.Commit(ctx)
	})
	if err != nil {
		return err
	}
	if already != nil {
		res.Strategy = strategyAlreadyCommitted
		res.RowsLoaded = summaryInt(already, "added-records")
		return nil
	}
	for _, df := range staged {
		res.RowsLoaded += df.Count()
		res.BytesStaged += df.FileSizeBytes()
		res.Objects = append(res.Objects, df.FilePath())
	}
	slices.Sort(res.Objects)
	return nil
}

// lastCommitted is the latest snapshot the batch key names: an overwrite's
// append, whose added-records are the rows it wrote, comes after its delete.
func lastCommitted(tbl *table.Table, key string) *table.Snapshot {
	if key == "" {
		return nil
	}
	var last *table.Snapshot
	for _, s := range tbl.Metadata().Snapshots() {
		if s.Summary != nil && s.Summary.Properties[batchKeyProperty] == key {
			last = &s
		}
	}
	return last
}

// sameColumns refuses rows whose top-level columns are not the table's, by
// name, naming what is missing and what is extra. Types are iceberg-go's to
// check when the files are written: the same, or promotable.
func (t Table) sameColumns(sc *ice.Schema, as *arrow.Schema) error {
	var missing, extra []string
	inRows := map[string]bool{}
	for _, f := range as.Fields() {
		inRows[f.Name] = true
		if _, ok := sc.FindFieldByName(f.Name); !ok {
			extra = append(extra, f.Name)
		}
	}
	for _, f := range sc.Fields() {
		if !inRows[f.Name] {
			missing = append(missing, f.Name)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return nil
	}
	var parts []string
	if len(missing) > 0 {
		parts = append(parts, "the table has "+strings.Join(missing, ", ")+" and the rows do not")
	}
	if len(extra) > 0 {
		parts = append(parts, "the rows have "+strings.Join(extra, ", ")+" and the table does not")
	}
	return fmt.Errorf("iceberg: Overwrite on %s: %s. An overwrite does not alter the table; "+
		"select the table's columns, or pass iceberg.EvolveSchema on an overwrite of the whole table", t.Describe(), strings.Join(parts, "; "))
}

// createFromArrow creates the table from the rows' Arrow schema, which is
// typed: nothing is inferred. Under the same CreateTable rule as Write.
func (t Table) createFromArrow(ctx context.Context, cat catalog.Catalog, as *arrow.Schema, opt sdk.WriteOptions) (*table.Table, bool, error) {
	if want, origin := t.createWanted(opt); !want {
		return nil, false, fmt.Errorf("iceberg: the table %s does not exist, and CreateTable is false (%s). "+
			"Set CreateTable to true to create it from the rows' schema, or create it in the catalog first", t.Describe(), origin)
	}
	// Nanosecond timestamps are taken down to microseconds, which is what an
	// Iceberg v2 timestamp holds.
	sc, err := table.ArrowSchemaToIcebergWithFreshIDs(as, true)
	if err != nil {
		return nil, false, fmt.Errorf("iceberg: creating %s from the rows' Arrow schema: %w", t.Describe(), err)
	}
	return t.createTable(ctx, cat, sc, t.PartitionBy)
}
