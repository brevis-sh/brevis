package lake

import (
	"context"
	"errors"
	"fmt"

	"brevis.sh/brevis/sdk/iceberg"
	"brevis.sh/brevis/sql/internal/model"
	"brevis.sh/brevis/sql/internal/project"
)

// Maintained is one model's upkeep: the table and what was done to it, in
// one line, or why nothing was.
type Maintained struct {
	Ref    string
	Target string
	Report string
}

// Maintain does the upkeep of the tables the models in order build:
// compaction, the manifest rewrite, snapshot expiry and orphan removal, with
// the connection's Maintenance. Every `table` build leaves a snapshot and the
// files it replaced, and every incremental one adds small files, so without
// this a lake grows for as long as it is built.
//
// A model whose table is not built yet is reported and passed over. A table
// that fails does not stop the others; the error names every one that did.
func Maintain(ctx context.Context, c Connection, p *project.Project, order []string, dryRun bool) ([]Maintained, error) {
	var out []Maintained
	var errs []error
	for _, ref := range order {
		m, ok := p.Models[ref]
		if !ok {
			return out, fmt.Errorf("%s is in the order and not in the project", ref)
		}
		if m.Materialized != model.Table && m.Materialized != model.Incremental {
			continue
		}
		t := c.table(m.Schema, m.Name)
		done := Maintained{Ref: ref, Target: t.Locate()}
		exists, err := c.exists(ctx, t)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ref, err))
			continue
		}
		if !exists {
			done.Report = "not built yet, nothing to maintain"
			out = append(out, done)
			continue
		}
		mt := c.Maintenance
		mt.DryRun = dryRun
		rep, err := t.Maintain(ctx, mt)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ref, err))
			continue
		}
		done.Report = report(rep, dryRun)
		out = append(out, done)
	}
	return out, errors.Join(errs...)
}

// report is the gateway's maintenance line, so the two read the same.
func report(r iceberg.MaintenanceReport, dryRun bool) string {
	line := fmt.Sprintf("%d files compacted into %d, %d manifests merged, %d snapshots expired, %d orphan files removed",
		r.FilesRewritten, r.FilesWritten, r.ManifestsRewritten, r.SnapshotsExpired, r.OrphansRemoved)
	if dryRun {
		line = "dry run, nothing changed: " + line
	}
	for _, s := range r.Skipped {
		line += "; skipped " + s
	}
	return line
}
