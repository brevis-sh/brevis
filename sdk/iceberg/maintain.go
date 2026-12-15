package iceberg

import (
	"context"
	"errors"
	"fmt"
	"time"

	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/compaction"
	"github.com/apache/iceberg-go/table/maintenance"
)

// A table the gateway appends to every minute is a table of small files,
// one manifest per append and one snapshot per append. Maintain is what
// keeps it readable: it compacts the files, merges the manifests, expires
// old snapshots and removes the files no snapshot references. The work is
// iceberg-go's; what is here is what iceberg-go does not know about this
// writer:
//
//   - COMPACTION RUNS ONCE AND ONLY ITS COMMIT IS RETRIED. A writer commits
//     every minute, so a compaction that conflicts and starts over would
//     never finish. The groups are read and rewritten one time; on a
//     conflict the table is reloaded and the same result is applied to the
//     new base, which keeps every file appended meanwhile. If an input file
//     is gone -- another compaction got there first -- this one gives up,
//     says so in the report, and the files it wrote are orphans for a later
//     run to remove.
//   - EXPIRY CAN BE HELD. A Write finds a replayed batch by the batch key in
//     the snapshots that exist; expire the snapshot and the replay lands
//     twice. KeepHistorySince is the caller saying a replay may still come,
//     and expiry does not run while it is set.
//   - ORPHANS HAVE A FLOOR. A writer puts its Parquet in the table before it
//     commits, so a short age would remove a file about to be committed.

// Maintenance is what Table.Maintain does, in this order: compact, rewrite
// the manifests, expire snapshots, remove orphan files. A zero field skips
// its step; DefaultMaintenance is what the gateway runs.
type Maintenance struct {
	// Compact rewrites the small data files into files of TargetFileSize.
	Compact bool

	// TargetFileSize is the size compaction writes toward; zero takes the
	// table's write.target-file-size-bytes, and that defaults to 512 MiB.
	TargetFileSize int64

	// RewriteManifests merges the manifests, one per append, into few.
	RewriteManifests bool

	// ExpireOlderThan expires snapshots older than this, keeping the last
	// RetainLast whatever their age. Zero expires nothing; RetainLast has
	// to be at least 1 when it is set.
	ExpireOlderThan time.Duration
	RetainLast      int

	// OrphansOlderThan removes the files under the table's location that no
	// snapshot references, once they are this old. Zero removes none, and
	// under 24 hours is refused.
	OrphansOlderThan time.Duration

	// KeepHistorySince, when set, is the time since which a batch may still
	// be replayed: expiry is skipped, and the report says why.
	KeepHistorySince time.Time

	// DryRun plans every step and reports it, and commits and deletes
	// nothing. Each step plans on the table as it is, so the steps after
	// compaction report on the files a real run would have compacted.
	DryRun bool
}

// DefaultMaintenance is Iceberg's own defaults: compact and merge the
// manifests, expire what is older than seven days beyond the last ten
// snapshots, and remove orphans older than three days.
func DefaultMaintenance() Maintenance {
	return Maintenance{
		Compact:          true,
		RewriteManifests: true,
		ExpireOlderThan:  7 * 24 * time.Hour,
		RetainLast:       10,
		OrphansOlderThan: 3 * 24 * time.Hour,
	}
}

// MaintenanceReport is what Maintain did, or in a dry run would do.
type MaintenanceReport struct {
	FilesRewritten     int   // data files compaction replaced
	FilesWritten       int   // data files it wrote in their place
	BytesRewritten     int64 // the size of the files replaced
	ManifestsRewritten int
	SnapshotsExpired   int
	OrphansRemoved     int

	// Skipped says, one line each, what was asked and not done, and why.
	Skipped []string
}

const (
	// maintenanceProperty names, in the snapshot summary, the maintenance
	// that made the snapshot. Only compaction can say: iceberg-go's manifest
	// rewrite takes no summary properties, and its snapshot is known by
	// its manifests-created and manifests-replaced instead.
	maintenanceProperty = "brevis.maintenance"

	minOrphanAge = 24 * time.Hour
)

// Maintain runs the steps m asks for against the table, in order, each on
// the table as the step before left it. It stops at the first step that
// fails; the report says what the steps before it did.
func (t Table) Maintain(ctx context.Context, m Maintenance) (MaintenanceReport, error) {
	var rep MaintenanceReport
	if err := t.check(); err != nil {
		return rep, err
	}
	if m.OrphansOlderThan != 0 && m.OrphansOlderThan < minOrphanAge {
		return rep, fmt.Errorf("iceberg: OrphansOlderThan is %s; under %s it could remove a file a writer has not committed yet",
			m.OrphansOlderThan, minOrphanAge)
	}
	if m.ExpireOlderThan != 0 && m.RetainLast < 1 {
		return rep, fmt.Errorf("iceberg: RetainLast is %d; expiry keeps at least the last snapshot", m.RetainLast)
	}
	cat, err := t.Catalog.Open(ctx)
	if err != nil {
		return rep, err
	}
	tbl, err := cat.LoadTable(ctx, t.identifier())
	if err != nil {
		return rep, fmt.Errorf("iceberg: loading %s: %w", t.Describe(), err)
	}

	if m.Compact {
		if tbl, err = t.compact(ctx, cat, tbl, m, &rep); err != nil {
			return rep, err
		}
	}
	if m.RewriteManifests {
		if tbl, err = t.rewriteManifests(ctx, cat, tbl, m, &rep); err != nil {
			return rep, err
		}
	}
	if m.ExpireOlderThan != 0 {
		if !m.KeepHistorySince.IsZero() {
			rep.Skipped = append(rep.Skipped, fmt.Sprintf("expiry: history is held since %s (KeepHistorySince)",
				m.KeepHistorySince.UTC().Format(time.RFC3339)))
		} else if tbl, err = t.expire(ctx, cat, tbl, m, &rep); err != nil {
			return rep, err
		}
	}
	if m.OrphansOlderThan != 0 {
		if err := t.removeOrphans(ctx, cat, tbl, m, &rep); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

// compact plans the groups, rewrites each once, and commits them together.
func (t Table) compact(ctx context.Context, cat catalog.Catalog, tbl *table.Table, m Maintenance, rep *MaintenanceReport) (*table.Table, error) {
	target := m.TargetFileSize
	if target <= 0 {
		target = int64(tbl.Properties().GetInt(table.WriteTargetFileSizeBytesKey, table.WriteTargetFileSizeBytesDefault))
	}
	cfg := compaction.DefaultConfig()
	cfg.TargetFileSizeBytes, cfg.MinFileSizeBytes, cfg.MaxFileSizeBytes = target, target*3/4, target*9/5

	tasks, err := tbl.Scan().PlanFiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("iceberg: planning the compaction of %s: %w", t.Describe(), err)
	}
	plan, err := cfg.PlanCompaction(tasks)
	if err != nil {
		return nil, fmt.Errorf("iceberg: planning the compaction of %s: %w", t.Describe(), err)
	}
	if len(plan.Groups) == 0 {
		return tbl, nil
	}
	var files int
	var bytes int64
	for _, g := range plan.Groups {
		files += len(g.Tasks)
		bytes += g.TotalSizeBytes
	}
	if m.DryRun {
		rep.FilesRewritten, rep.BytesRewritten, rep.FilesWritten = files, bytes, plan.EstOutputFiles
		return tbl, nil
	}

	results := make([]table.CompactionGroupResult, 0, len(plan.Groups))
	written := 0
	for _, g := range plan.Groups {
		gr, err := table.ExecuteCompactionGroup(ctx, tbl,
			table.CompactionTaskGroup{PartitionKey: g.PartitionKey, Tasks: g.Tasks, TotalSizeBytes: g.TotalSizeBytes},
			table.WithCompactionTargetFileSize(target))
		if err != nil {
			return nil, fmt.Errorf("iceberg: compacting %s: %w", t.Describe(), err)
		}
		results = append(results, gr)
		written += len(gr.NewDataFiles)
	}

	props := ice.Properties{writerProperty: writerName, maintenanceProperty: "compact"}
	next, err := t.retry(ctx, cat, tbl, "compacting", func(tbl *table.Table) (*table.Table, error) {
		txn := tbl.NewTransaction()
		rw := txn.NewRewrite(props)
		for _, gr := range results {
			rw.ApplyResult(gr)
		}
		if err := rw.Commit(ctx); err != nil {
			return nil, err
		}
		return txn.Commit(ctx)
	})
	if errors.Is(err, table.ErrCommitDiverged) {
		rep.Skipped = append(rep.Skipped, "compaction: another maintenance replaced the files first; "+
			"the files this run wrote are orphans for a later run to remove")
		return t.reload(ctx, cat)
	}
	if err != nil {
		return nil, err
	}
	rep.FilesRewritten, rep.BytesRewritten, rep.FilesWritten = files, bytes, written
	return next, nil
}

// rewriteManifests merges the current snapshot's manifests. A dry run
// counts them: more than one is what a real run would merge.
func (t Table) rewriteManifests(ctx context.Context, cat catalog.Catalog, tbl *table.Table, m Maintenance, rep *MaintenanceReport) (*table.Table, error) {
	if m.DryRun {
		snap := tbl.CurrentSnapshot()
		if snap == nil {
			return tbl, nil
		}
		fs, err := tbl.FS(ctx)
		if err != nil {
			return nil, fmt.Errorf("iceberg: reading the manifests of %s: %w", t.Describe(), err)
		}
		manifests, err := snap.Manifests(ctx, fs)
		if err != nil {
			return nil, fmt.Errorf("iceberg: reading the manifests of %s: %w", t.Describe(), err)
		}
		if len(manifests) > 1 {
			rep.ManifestsRewritten = len(manifests)
		}
		return tbl, nil
	}

	var rewritten int
	next, err := t.retry(ctx, cat, tbl, "rewriting the manifests of", func(tbl *table.Table) (*table.Table, error) {
		txn := tbl.NewTransaction()
		res, err := txn.RewriteManifests(ctx)
		if err != nil {
			return nil, err
		}
		if res.NoOpReason != table.NoOpNone {
			rewritten = 0
			return tbl, nil
		}
		rewritten = len(res.RewrittenManifests)
		return txn.Commit(ctx)
	})
	if err != nil {
		return nil, err
	}
	rep.ManifestsRewritten = rewritten
	return next, nil
}

// expire stages the expiry on a transaction and counts the snapshots it
// removed; a dry run counts and does not commit.
func (t Table) expire(ctx context.Context, cat catalog.Catalog, tbl *table.Table, m Maintenance, rep *MaintenanceReport) (*table.Table, error) {
	var expired int
	next, err := t.retry(ctx, cat, tbl, "expiring the snapshots of", func(tbl *table.Table) (*table.Table, error) {
		txn := tbl.NewTransaction()
		if err := txn.ExpireSnapshots(table.WithOlderThan(m.ExpireOlderThan), table.WithRetainLast(m.RetainLast)); err != nil {
			return nil, err
		}
		staged, err := txn.StagedTable()
		if err != nil {
			return nil, err
		}
		expired = len(tbl.Metadata().Snapshots()) - len(staged.Metadata().Snapshots())
		if m.DryRun || expired == 0 {
			return tbl, nil
		}
		return txn.Commit(ctx)
	})
	if err != nil {
		return nil, err
	}
	rep.SnapshotsExpired = expired
	return next, nil
}

// removeOrphans hands the table to iceberg-go's orphan cleanup, which
// refuses to delete on a plan the table moved under; that is retried like
// a conflicting commit.
func (t Table) removeOrphans(ctx context.Context, cat catalog.Catalog, tbl *table.Table, m Maintenance, rep *MaintenanceReport) error {
	var removed int
	_, err := t.retry(ctx, cat, tbl, "removing the orphan files of", func(tbl *table.Table) (*table.Table, error) {
		res, err := maintenance.DeleteOrphanFiles(ctx, tbl,
			maintenance.WithCleanupFilesOlderThan(m.OrphansOlderThan), maintenance.WithCleanupDryRun(m.DryRun))
		if err != nil {
			return nil, err
		}
		removed = len(res.DeletedFiles)
		if m.DryRun {
			removed = len(res.OrphanFiles)
		}
		return tbl, nil
	})
	rep.OrphansRemoved = removed
	return err
}

// retry runs try against the table and, while it conflicts with another
// writer, reloads the table and runs it again: the limits and the backoff
// are Write's (see commit.go).
func (t Table) retry(ctx context.Context, cat catalog.Catalog, tbl *table.Table, what string, try func(*table.Table) (*table.Table, error)) (*table.Table, error) {
	retries, within := t.CommitRetries, t.CommitWithin
	if retries <= 0 {
		retries = defaultCommitRetries
	}
	if within <= 0 {
		within = defaultCommitWithin
	}
	deadline := time.Now().Add(within)
	for attempt := 1; ; attempt++ {
		next, err := try(tbl)
		if err == nil {
			return next, nil
		}
		if !isConflict(err) && !errors.Is(err, maintenance.ErrStaleOrphanCleanupPlan) {
			return nil, fmt.Errorf("iceberg: %s %s: %w", what, t.Describe(), err)
		}
		if attempt >= retries || time.Until(deadline) <= 0 {
			return nil, fmt.Errorf("iceberg: %s %s: still conflicting with another writer after %d attempts (CommitRetries, CommitWithin); last: %w",
				what, t.Describe(), attempt, err)
		}
		if err := wait(ctx, attempt, deadline); err != nil {
			return nil, fmt.Errorf("iceberg: %s %s: %w", what, t.Describe(), err)
		}
		if tbl, err = t.reload(ctx, cat); err != nil {
			return nil, err
		}
	}
}

func (t Table) reload(ctx context.Context, cat catalog.Catalog) (*table.Table, error) {
	tbl, err := cat.LoadTable(ctx, t.identifier())
	if err != nil {
		return nil, fmt.Errorf("iceberg: reloading %s: %w", t.Describe(), err)
	}
	return tbl, nil
}
