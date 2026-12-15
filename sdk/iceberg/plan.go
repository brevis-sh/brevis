package iceberg

import (
	"context"
	"errors"
	"fmt"
	"time"

	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// A ReadPlan is the Go half of reading a table: which snapshot, which
// columns by field id, which data files. It reads no row.
//
// WHY A PLAN AND NOT A SCAN, measured in the spike S4 (2026-12-14): handing
// DuckDB an Arrow stream from iceberg-go's Scan returned wrong results with
// no error -- DuckDB pushes projection and filters into the stream, the
// stream ignores both, and DuckDB reads the wrong column -- and was 7x to 57x
// slower once worked around. What held up was the reverse split: iceberg-go
// resolves the snapshot, the schema and the files, and the reader opens the
// Parquet itself, matching columns by field id so a renamed column still
// reads. That reader needs cgo and lives elsewhere; this module stays pure Go
// and does not know who reads.
type ReadPlan struct {
	// Table is the table as Describe names it, catalog.namespace.table.
	Table string

	// SnapshotID is the snapshot planned. Zero means the table has no
	// snapshot yet: Files is empty and Schema still says the columns.
	SnapshotID int64

	// Schema is that snapshot's schema, not the table's current one, with
	// the field ids a reader matches Parquet columns by.
	Schema *ice.Schema

	// Files are the data files of the snapshot.
	Files []PlanFile
}

// A PlanFile is one data file of the plan.
type PlanFile struct {
	// Path is the file as the table's FileIO names it: s3://, gs:// or file://.
	Path    string
	Records int64
	Bytes   int64
}

// ErrDeleteFiles is a snapshot with delete files. A reader of Files alone
// would return the rows they delete, so the plan refuses instead of warning.
// The lake is copy-on-write, which is also iceberg-go's default
// (write.delete.mode): nothing this repository writes makes delete files.
var ErrDeleteFiles = errors.New("iceberg: the table has delete files; this reader takes copy-on-write tables only")

// A PlanOption picks the snapshot to plan. Without one, the current snapshot.
type PlanOption func(*planConfig)

type planConfig struct {
	snapshotID *int64
	asOf       *time.Time
}

// AtSnapshot plans that snapshot, for a read that has to be reproducible.
func AtSnapshot(id int64) PlanOption {
	return func(c *planConfig) { c.snapshotID = &id }
}

// AsOf plans the snapshot that was current at that instant, from the table's
// history: a rewritten or expired past is not invented.
func AsOf(at time.Time) PlanOption {
	return func(c *planConfig) { c.asOf = &at }
}

// Plan resolves what to read, opening the table's metadata and manifests and
// no data file.
func (t Table) Plan(ctx context.Context, opts ...PlanOption) (ReadPlan, error) {
	if err := t.check(); err != nil {
		return ReadPlan{}, err
	}
	var cfg planConfig
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.snapshotID != nil && cfg.asOf != nil {
		return ReadPlan{}, errors.New("iceberg: AtSnapshot and AsOf name two snapshots; pass one")
	}
	cat, err := t.Catalog.Open(ctx)
	if err != nil {
		return ReadPlan{}, err
	}
	tbl, err := cat.LoadTable(ctx, t.identifier())
	if err != nil {
		return ReadPlan{}, fmt.Errorf("iceberg: loading %s: %w", t.Describe(), err)
	}

	plan := ReadPlan{Table: t.Describe(), Schema: tbl.Schema()}
	snap, err := t.pick(tbl.Metadata(), cfg)
	if err != nil || snap == nil {
		return plan, err
	}
	plan.SnapshotID = snap.SnapshotID
	plan.Schema = schemaOf(tbl.Metadata(), snap)

	tasks, err := tbl.Scan(table.WithSnapshotID(snap.SnapshotID)).PlanFiles(ctx)
	if err != nil {
		return ReadPlan{}, fmt.Errorf("iceberg: planning %s at snapshot %d: %w", t.Describe(), snap.SnapshotID, err)
	}
	for _, task := range tasks {
		if len(task.DeleteFiles)+len(task.EqualityDeleteFiles)+len(task.DeletionVectorFiles) > 0 {
			return ReadPlan{}, fmt.Errorf("iceberg: planning %s at snapshot %d: %s has deletes against it: %w",
				t.Describe(), snap.SnapshotID, task.File.FilePath(), ErrDeleteFiles)
		}
		plan.Files = append(plan.Files, PlanFile{
			Path:    task.File.FilePath(),
			Records: task.File.Count(),
			Bytes:   task.File.FileSizeBytes(),
		})
	}
	return plan, nil
}

// pick is the snapshot the options name, or the current one; nil when the
// table has none and nothing was asked for.
func (t Table) pick(meta table.Metadata, cfg planConfig) (*table.Snapshot, error) {
	switch {
	case cfg.snapshotID != nil:
		if s := meta.SnapshotByID(*cfg.snapshotID); s != nil {
			return s, nil
		}
		return nil, fmt.Errorf("iceberg: %s has no snapshot %d; it may have been expired", t.Describe(), *cfg.snapshotID)
	case cfg.asOf != nil:
		at := cfg.asOf.UnixMilli()
		var id int64
		var first *table.SnapshotLogEntry
		for e := range meta.SnapshotLogs() {
			if first == nil {
				first = &e
			}
			if e.TimestampMs <= at {
				id = e.SnapshotID
			}
		}
		if id == 0 {
			if first == nil {
				return nil, fmt.Errorf("iceberg: %s has no snapshot history, so nothing was current at %s",
					t.Describe(), cfg.asOf.UTC().Format(time.RFC3339))
			}
			return nil, fmt.Errorf("iceberg: %s had no snapshot at %s; its history starts at %s",
				t.Describe(), cfg.asOf.UTC().Format(time.RFC3339), time.UnixMilli(first.TimestampMs).UTC().Format(time.RFC3339))
		}
		if s := meta.SnapshotByID(id); s != nil {
			return s, nil
		}
		return nil, fmt.Errorf("iceberg: %s had snapshot %d at %s, and it has been expired",
			t.Describe(), id, cfg.asOf.UTC().Format(time.RFC3339))
	}
	return meta.CurrentSnapshot(), nil
}

// schemaOf is the schema the snapshot was written with; a snapshot that does
// not say (format v1 history) reads with the current one.
func schemaOf(meta table.Metadata, snap *table.Snapshot) *ice.Schema {
	if snap.SchemaID != nil {
		for _, s := range meta.Schemas() {
			if s.ID == *snap.SchemaID {
				return s
			}
		}
	}
	return meta.CurrentSchema()
}
