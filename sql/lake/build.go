// Package lake builds a brevis-sql project on an Iceberg lake: DuckDB reads,
// sdk/duck's Land writes.
//
// THE SQL IS THE POSTGRES DIALECT'S. DuckDB's parser came from Postgres's,
// so the models, the incremental filter and the tests' queries brevis-sql
// writes for Postgres run here as they are. What differs is who writes: not
// the warehouse, which here is a DuckDB in memory, but Land, which commits
// the result to the Iceberg table through iceberg-go.
package lake

import (
	"context"
	"fmt"
	"strings"
	"time"

	ice "github.com/apache/iceberg-go"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/duck"
	"brevis.sh/brevis/sdk/iceberg"
	"brevis.sh/brevis/sql/internal/model"
	"brevis.sh/brevis/sql/internal/project"
)

// Built is one model, after.
type Built struct {
	Ref  string
	Kind model.Materialization
	Took time.Duration

	// Target is iceberg://{catalog}/{namespace}/{table}, what the landed
	// line carries.
	Target string

	// Rows is what the table holds after the build; nil for a table build
	// that a retry in the same run found already landed.
	Rows *int64

	// Watermark is an incremental model's greatest watermark after the build,
	// for the run context. Empty for a table.
	Watermark string
}

// Options are the build's.
type Options struct {
	// FullRefresh rebuilds every incremental model from scratch.
	FullRefresh bool
}

// Result is the build.
type Result struct{ Built []Built }

// Build runs every model in order, which project.Select already put in
// dependency order, and stops at the first failure: a model built on top of
// one that failed would read what its SQL did not assume.
//
// ONE SESSION PER MODEL. The next model has to read the snapshot this one
// just landed, and a session plans its sources when it opens.
func Build(ctx context.Context, c Connection, p *project.Project, order []string, opt Options) (Result, error) {
	var res Result
	for _, ref := range order {
		m, ok := p.Models[ref]
		if !ok {
			return res, fmt.Errorf("%s is in the order and not in the project", ref)
		}
		start := time.Now()
		b, err := buildOne(ctx, c, p, m, opt)
		if err != nil {
			return res, fmt.Errorf("%s: %w", ref, err)
		}
		b.Took = time.Since(start)
		res.Built = append(res.Built, b)
	}
	return res, nil
}

func buildOne(ctx context.Context, c Connection, p *project.Project, m model.Model, opt Options) (Built, error) {
	target := c.table(m.Schema, m.Name)
	add := false
	switch m.Materialized {
	case model.Table:
	case model.Incremental:
		// A REBUILD IS A TABLE BUILD, as on Postgres: the first one, or
		// --full-refresh. From the next, the table is what the keys land in.
		exists, err := c.exists(ctx, target)
		if err != nil {
			return Built{}, err
		}
		add = exists && !opt.FullRefresh
	case model.View:
		return Built{}, fmt.Errorf("a view is not built on the lake: only DuckDB could read it. Make it `materialized: table`")
	default:
		return Built{}, fmt.Errorf("`materialized: %s` is not built on the lake yet", m.Materialized)
	}

	reads := append(append([]string{}, p.Edges[m.Ref()]...), p.Sources[m.Ref()]...)
	sources := make([]duck.Source, 0, len(reads))
	for _, r := range reads {
		namespace, name, ok := strings.Cut(r, ".")
		if !ok || strings.Contains(name, ".") {
			return Built{}, fmt.Errorf("it reads %q, and a lake table is read as namespace.table", r)
		}
		sources = append(sources, duck.Source{Name: r, Table: c.table(namespace, name)})
	}
	if add {
		// The watermark filter reads the target by the model's own name.
		sources = append(sources, duck.Source{Name: m.Ref(), Table: target})
	}

	s, err := duck.Open(ctx, duck.Options{ExtensionDirectory: c.Extensions}, sources...)
	if err != nil {
		return Built{}, err
	}
	defer func() { _ = s.Close() }()
	if err := functions(ctx, s, p); err != nil {
		return Built{}, err
	}

	create := true
	target.CreateTable = &create
	b := Built{Ref: m.Ref(), Kind: m.Materialized, Target: target.Locate()}
	query, filter := body(m.SQL), ice.BooleanExpression(nil)
	if add {
		// AN INCREMENTAL MODEL REPLACES THE KEYS THAT ARRIVED. The new rows
		// are the Postgres dialect's, and Land swaps them in for the rows
		// those keys had: copy-on-write, one commit.
		if err := s.Exec(ctx, "CREATE TEMP TABLE "+arrivedTable+" AS\n"+arrived(m)); err != nil {
			return Built{}, err
		}
		if err := sameColumns(ctx, c, s, target); err != nil {
			return Built{}, err
		}
		if filter, err = keysFilter(ctx, s, m.UniqueKey); err != nil {
			return Built{}, err
		}
		query = "SELECT * FROM " + arrivedTable
	}
	if !add || filter != nil {
		// A BUILD OF THE WHOLE TABLE TAKES THE QUERY'S COLUMNS: a model whose
		// query changed is rebuilt as it now is, in the same commit as its
		// rows, and the earlier snapshots keep the columns they had.
		var how []iceberg.OverwriteOption
		if !add {
			how = append(how, iceberg.EvolveSchema)
		}
		res, err := s.Land(ctx, query, target, filter, sdk.WriteOptions{BatchKey: batchKey(m.Ref())}, how...)
		if err != nil {
			return Built{}, err
		}
		// A replay of this run's write landed nothing and counted nothing: no
		// rows rather than zero, which would read as a table that emptied.
		if res.Strategy != "already-committed" {
			rows := res.RowsLoaded
			b.Rows = &rows
		}
	}
	if m.Materialized == model.Incremental {
		// READ AFTER THE BUILD, as brevis-sql reads it: what the table
		// holds now, and where this run got to.
		rows, w, err := after(ctx, c, m)
		if err != nil {
			return Built{}, fmt.Errorf("reading what it holds: %w", err)
		}
		b.Rows, b.Watermark = &rows, w
	}
	return b, nil
}

func (c Connection) table(namespace, name string) iceberg.Table {
	return iceberg.Table{Catalog: c.Catalog, Namespace: namespace, Name: name}
}

// body is the model's query as a subquery takes it: Postgres runs
// `CREATE TABLE ... AS <sql>;` with the semicolon, and Land wraps the query
// in parentheses, where one does not parse.
//
// shortcut: a comment after the last semicolon stays and breaks the parse;
// strip it with sqltok if a project writes one.
func body(sql string) string { return strings.TrimRight(sql, " \t\r\n;") }

// batchKey names this model's write in this run, so a step retried after a
// crash lands nothing twice. Run by hand, outside the engine, there is no run
// and no key.
func batchKey(ref string) string {
	if id := sdk.RunContextFromEnv().ID; id != "" {
		return id + "/" + ref
	}
	return ""
}
