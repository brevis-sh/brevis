package lake

import (
	"context"
	"fmt"
	"strings"

	"github.com/apache/arrow-go/v18/arrow/array"

	"brevis.sh/brevis/sdk/duck"
	"brevis.sh/brevis/sql/internal/check"
	"brevis.sh/brevis/sql/internal/dialect"
	"brevis.sh/brevis/sql/internal/dialect/postgres"
	"brevis.sh/brevis/sql/internal/project"
)

// Test runs the tests of every model in order, brevis-sql's check.Run
// with the Postgres dialect's queries, on one DuckDB session that reads
// those models and the models their `relationships` tests point to. No test
// query is rewritten.
func Test(ctx context.Context, c Connection, p *project.Project, order []string) (check.Result, error) {
	seen := map[string]bool{}
	var sources []duck.Source
	add := func(ref string) error {
		if seen[ref] {
			return nil
		}
		seen[ref] = true
		namespace, name, ok := strings.Cut(ref, ".")
		if !ok || strings.Contains(name, ".") {
			return fmt.Errorf("a test reads %q, and a lake table is read as namespace.table", ref)
		}
		sources = append(sources, duck.Source{Name: ref, Table: c.table(namespace, name)})
		return nil
	}
	for _, ref := range order {
		m, ok := p.Models[ref]
		if !ok {
			return check.Result{}, fmt.Errorf("%s is in the order and not in the project", ref)
		}
		if len(m.Tests) == 0 {
			continue
		}
		if err := add(ref); err != nil {
			return check.Result{}, err
		}
		for _, t := range m.Tests {
			if t.Kind == "relationships" {
				if err := add(t.To); err != nil {
					return check.Result{}, err
				}
			}
		}
	}
	if len(sources) == 0 {
		return check.Result{}, nil
	}

	s, err := duck.Open(ctx, duck.Options{ExtensionDirectory: c.Extensions}, sources...)
	if err != nil {
		return check.Result{}, err
	}
	conn := sessionConn{s: s, c: c}
	defer func() { _ = conn.Close(ctx) }()
	if err := functions(ctx, s, p); err != nil {
		return check.Result{}, err
	}
	return check.Run(ctx, postgres.Dialect{}, conn, p, order)
}

// functions runs the project's functions/ in a session, before anything
// reads it. On the lake a function is DuckDB's: `CREATE OR REPLACE MACRO`,
// which lives as long as the session does, so every session runs them all.
func functions(ctx context.Context, s *duck.Session, p *project.Project) error {
	made := map[string]bool{}
	for _, f := range p.Functions {
		if !made[f.Schema] {
			if err := s.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+f.Schema); err != nil {
				return fmt.Errorf("making the schema for %s: %w", f.Path, err)
			}
			made[f.Schema] = true
		}
		if err := s.Exec(ctx, f.SQL); err != nil {
			return fmt.Errorf("%s: DuckDB refused this function; on the lake a function is "+
				"DuckDB's `CREATE OR REPLACE MACRO %s(...) AS ...`:\n%s\n\n%w", f.Path, f.Ref(), f.SQL, err)
		}
	}
	return nil
}

// sessionConn is a DuckDB session as brevis-sql's dialect.Conn, which is
// what check.Run asks its queries of.
type sessionConn struct {
	s *duck.Session
	c Connection
}

var _ dialect.Conn = sessionConn{}

func (sc sessionConn) Exec(ctx context.Context, statement string) error {
	return sc.s.Exec(ctx, statement)
}

// Scalar is the first column of the first row, nil when there is none or it
// is NULL: an int64 for a count, a string for anything else, which is what
// check.Run prints a sample as.
func (sc sessionConn) Scalar(ctx context.Context, query string) (any, error) {
	rdr, err := sc.s.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rdr.Release()
	for rdr.Next() {
		rec := rdr.RecordBatch()
		if rec.NumRows() == 0 {
			continue
		}
		col := rec.Column(0)
		switch a := col.(type) {
		case *array.Null:
			return nil, nil
		case *array.Int64:
			if a.IsNull(0) {
				return nil, nil
			}
			return a.Value(0), nil
		}
		if col.IsNull(0) {
			return nil, nil
		}
		// Cloned: the record's buffer is DuckDB's again once it is released.
		return strings.Clone(col.ValueStr(0)), nil
	}
	return nil, rdr.Err()
}

func (sc sessionConn) Target(ref string) string {
	namespace, name, _ := strings.Cut(ref, ".")
	return sc.c.table(namespace, name).Locate()
}

func (sc sessionConn) Close(context.Context) error { return sc.s.Close() }
