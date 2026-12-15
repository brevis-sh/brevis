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

	// Rows is what the table holds after a table build.
	Rows *int64
}

// Result is the build.
type Result struct{ Built []Built }

// Build runs every model in order, which project.Select already put in
// dependency order, and stops at the first failure: a model built on top of
// one that failed would read what its SQL did not assume.
//
// ONE SESSION PER MODEL. The next model has to read the snapshot this one
// just landed, and a session plans its sources when it opens.
func Build(ctx context.Context, c Connection, p *project.Project, order []string) (Result, error) {
	var res Result
	for _, ref := range order {
		m, ok := p.Models[ref]
		if !ok {
			return res, fmt.Errorf("%s is in the order and not in the project", ref)
		}
		start := time.Now()
		b, err := buildOne(ctx, c, p, m)
		if err != nil {
			return res, fmt.Errorf("%s: %w", ref, err)
		}
		b.Took = time.Since(start)
		res.Built = append(res.Built, b)
	}
	return res, nil
}

func buildOne(ctx context.Context, c Connection, p *project.Project, m model.Model) (Built, error) {
	switch m.Materialized {
	case model.Table:
	case model.View:
		return Built{}, fmt.Errorf("a view is not built on the lake: only DuckDB could read it. Make it `materialized: table`")
	default:
		return Built{}, fmt.Errorf("`materialized: %s` is not built on the lake yet", m.Materialized)
	}

	target := c.table(m.Schema, m.Name)
	reads := append(append([]string{}, p.Edges[m.Ref()]...), p.Sources[m.Ref()]...)
	sources := make([]duck.Source, 0, len(reads))
	for _, r := range reads {
		namespace, name, ok := strings.Cut(r, ".")
		if !ok || strings.Contains(name, ".") {
			return Built{}, fmt.Errorf("it reads %q, and a lake table is read as namespace.table", r)
		}
		sources = append(sources, duck.Source{Name: r, Table: c.table(namespace, name)})
	}

	s, err := duck.Open(ctx, duck.Options{ExtensionDirectory: c.Extensions}, sources...)
	if err != nil {
		return Built{}, err
	}
	defer func() { _ = s.Close() }()

	create := true
	target.CreateTable = &create
	res, err := s.Land(ctx, body(m.SQL), target, nil, sdk.WriteOptions{BatchKey: batchKey(m.Ref())})
	if err != nil {
		return Built{}, err
	}
	b := Built{Ref: m.Ref(), Kind: m.Materialized, Target: target.Locate()}
	// A replay of this run's write landed nothing and counted nothing: no
	// rows rather than zero, which would read as a table that emptied.
	if res.Strategy != "already-committed" {
		rows := res.RowsLoaded
		b.Rows = &rows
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
