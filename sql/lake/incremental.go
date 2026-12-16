package lake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"

	"brevis.sh/brevis/sdk/duck"
	"brevis.sh/brevis/sdk/iceberg"
	"brevis.sh/brevis/sql/internal/dialect"
	"brevis.sh/brevis/sql/internal/model"
)

// arrivedTable holds, inside the session, the rows an incremental build
// lands: computed once, read for its keys and then landed.
const arrivedTable = "brevis_arrived"

// arrived is the Postgres dialect's incremental source, word for word: the
// rows past the target's watermark (dialect.NewRows, with the lookback),
// one per key, the latest by watermark. DuckDB has DISTINCT ON.
func arrived(m model.Model) string {
	keys := strings.Join(m.UniqueKey, ", ")
	return "SELECT DISTINCT ON (" + keys + ") * FROM (\n" + dialect.NewRows(m, body(m.SQL), minus) +
		"\n) AS brevis_src\nORDER BY " + keys + ", " + m.Watermark + " DESC"
}

// minus is the Postgres dialect's, which DuckDB parses the same way.
func minus(e string, secs int64) string { return fmt.Sprintf("%s - INTERVAL '%d seconds'", e, secs) }

// exists says whether an incremental model has a table to add to yet.
func (c Connection) exists(ctx context.Context, t iceberg.Table) (bool, error) {
	cat, err := c.Catalog.Open(ctx)
	if err != nil {
		return false, err
	}
	ok, err := cat.CheckTableExists(ctx, catalog.ToIdentifier(t.Namespace, t.Name))
	if errors.Is(err, catalog.ErrNoSuchNamespace) {
		return false, nil
	}
	return ok, err
}

// sameColumns refuses an incremental build whose rows no longer have the
// table's columns: one added, dropped or of another type.
//
// AN INCREMENTAL BUILD ONLY ADDS ROWS, as dbt's `on_schema_change: fail`:
// evolving the table under the rows it already holds would leave them NULL
// in a new column, or cast them, and Land would quietly cast the new rows to
// the old types. A rebuild, `--full-refresh`, is what changes the columns.
// The rows' types are read the way the table was created from them, so an
// unchanged model always matches.
func sameColumns(ctx context.Context, c Connection, s *duck.Session, t iceberg.Table) error {
	rdr, err := s.Query(ctx, "SELECT * FROM "+arrivedTable+" LIMIT 0")
	if err != nil {
		return err
	}
	as := rdr.Schema()
	rdr.Release()
	got, err := table.ArrowSchemaToIcebergWithFreshIDs(as, true)
	if err != nil {
		return fmt.Errorf("reading the rows' columns: %w", err)
	}
	cat, err := c.Catalog.Open(ctx)
	if err != nil {
		return err
	}
	tbl, err := cat.LoadTable(ctx, catalog.ToIdentifier(t.Namespace, t.Name))
	if err != nil {
		return err
	}
	have := tbl.Schema()

	var changed []string
	for _, f := range have.Fields() {
		if _, ok := got.FindFieldByName(f.Name); !ok {
			changed = append(changed, "drops "+f.Name)
		}
	}
	for _, f := range got.Fields() {
		old, ok := have.FindFieldByName(f.Name)
		switch {
		case !ok:
			changed = append(changed, "adds "+f.Name)
		case !old.Type.Equals(f.Type):
			changed = append(changed, fmt.Sprintf("turns %s from %s into %s", f.Name, old.Type, f.Type))
		}
	}
	if len(changed) > 0 {
		return fmt.Errorf("its columns changed since the table was built (it %s), and an incremental build only adds rows. "+
			"Run it with --full-refresh to rebuild the table with the new columns", strings.Join(changed, ", "))
	}
	return nil
}

// keysFilter is the Iceberg filter matching the rows whose keys arrived:
// IsIn on one key, an Or of Ands on several. It returns nil when no row
// arrived, which is a build that writes nothing.
//
// A NULL KEY IS LEFT OUT, as Postgres's MERGE leaves it: `t.k = s.k` is
// never true for NULL, so the row is added and replaces nothing.
func keysFilter(ctx context.Context, s *duck.Session, keys []string) (ice.BooleanExpression, error) {
	rdr, err := s.Query(ctx, "SELECT DISTINCT "+strings.Join(keys, ", ")+" FROM "+arrivedTable)
	if err != nil {
		return nil, err
	}
	defer rdr.Release()

	var one []ice.Literal
	var rows []ice.BooleanExpression
	for rdr.Next() {
		rec := rdr.RecordBatch()
	row:
		for i := 0; i < int(rec.NumRows()); i++ {
			var eq []ice.BooleanExpression
			for k, name := range keys {
				lit, err := literalAt(rec.Column(k), i, name)
				if err != nil {
					return nil, err
				}
				if lit == nil {
					continue row
				}
				if len(keys) == 1 {
					one = append(one, lit)
					continue row
				}
				eq = append(eq, ice.LiteralPredicate(ice.OpEQ, ice.Reference(name), lit))
			}
			rows = append(rows, and(eq))
		}
	}
	if err := rdr.Err(); err != nil {
		return nil, err
	}
	switch {
	case len(keys) == 1 && len(one) > 0:
		return ice.SetPredicate(ice.OpIn, ice.Reference(keys[0]), one), nil
	case len(rows) == 1:
		return rows[0], nil
	case len(rows) > 1:
		return ice.NewOr(rows[0], rows[1], rows[2:]...), nil
	}
	return nil, nil
}

func and(eq []ice.BooleanExpression) ice.BooleanExpression {
	if len(eq) == 1 {
		return eq[0]
	}
	return ice.NewAnd(eq[0], eq[1], eq[2:]...)
}

// literalAt is row i of a key column as an Iceberg literal, nil for NULL. The
// key types a unique_key is made of; any other is refused by the column's
// name rather than matched by its text.
func literalAt(col arrow.Array, i int, name string) (ice.Literal, error) {
	if col.IsNull(i) {
		return nil, nil
	}
	switch a := col.(type) {
	case *array.Int8:
		return ice.NewLiteral(int32(a.Value(i))), nil
	case *array.Int16:
		return ice.NewLiteral(int32(a.Value(i))), nil
	case *array.Int32:
		return ice.NewLiteral(a.Value(i)), nil
	case *array.Int64:
		return ice.NewLiteral(a.Value(i)), nil
	// CLONED: Value points into the record's buffer, which DuckDB reuses
	// once the record is released, and the filter outlives it.
	case *array.String:
		return ice.NewLiteral(strings.Clone(a.Value(i))), nil
	case *array.LargeString:
		return ice.NewLiteral(strings.Clone(a.Value(i))), nil
	case *array.Date32:
		return ice.NewLiteral(ice.Date(a.Value(i))), nil
	case *array.Timestamp:
		unit := a.DataType().(*arrow.TimestampType).Unit
		return ice.NewLiteral(ice.Timestamp(a.Value(i).ToTime(unit).UnixMicro())), nil
	}
	return nil, fmt.Errorf("unique_key %s is %s, and the lake matches a key of an integer, text, date or timestamp type", name, col.DataType())
}

// after reads the table as the build left it: how many rows it holds and its
// greatest watermark, printed the way brevis-sql prints a time.
func after(ctx context.Context, c Connection, m model.Model) (int64, string, error) {
	s, err := duck.Open(ctx, duck.Options{ExtensionDirectory: c.Extensions},
		duck.Source{Name: m.Ref(), Table: c.table(m.Schema, m.Name)})
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = s.Close() }()
	rdr, err := s.Query(ctx, "SELECT COUNT(*), MAX("+m.Watermark+") FROM "+m.Ref())
	if err != nil {
		return 0, "", err
	}
	defer rdr.Release()
	if !rdr.Next() {
		return 0, "", fmt.Errorf("counting what it wrote returned no row: %v", rdr.Err())
	}
	rec := rdr.RecordBatch()
	n := rec.Column(0).(*array.Int64).Value(0)
	w := rec.Column(1)
	switch {
	case w.IsNull(0):
		return n, "", nil
	case w.DataType().ID() == arrow.TIMESTAMP:
		unit := w.DataType().(*arrow.TimestampType).Unit
		return n, w.(*array.Timestamp).Value(0).ToTime(unit).UTC().Format(time.RFC3339Nano), nil
	}
	return n, strings.Clone(w.ValueStr(0)), nil
}
