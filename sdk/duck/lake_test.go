//go:build duckdb_arrow

package duck

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/hadoop"
	"github.com/apache/iceberg-go/table"

	"brevis.sh/brevis/sdk/iceberg"
)

// TestMain puts the process in a zone that is not UTC before DuckDB starts,
// so a session that forgot to set its own zone reads in this one.
func TestMain(m *testing.M) {
	if err := os.Setenv("TZ", "America/Sao_Paulo"); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

var orders = ice.NewSchema(0,
	ice.NestedField{ID: 1, Name: "id", Type: ice.PrimitiveTypes.Int64, Required: true},
	ice.NestedField{ID: 2, Name: "sku", Type: ice.PrimitiveTypes.String},
	ice.NestedField{ID: 3, Name: "quantity", Type: ice.PrimitiveTypes.Int64},
	ice.NestedField{ID: 4, Name: "placed_at", Type: ice.PrimitiveTypes.TimestampTz},
)

// base is the placed_at of row 0; row k is k seconds later.
var base = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

// lake is a warehouse in a temporary directory, its catalog the files.
type lake struct {
	t   testing.TB
	cat iceberg.Catalog
}

func newLake(t testing.TB) *lake {
	t.Helper()
	cat, err := hadoop.NewCatalog(t.Context(), "lake", "file://"+t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.CreateNamespace(t.Context(), catalog.ToIdentifier("bronze"), nil); err != nil {
		t.Fatal(err)
	}
	return &lake{t: t, cat: iceberg.Catalog{Name: "lake", Conn: cat}}
}

func (l *lake) create(name string, sch *ice.Schema) iceberg.Table {
	l.t.Helper()
	if _, err := l.cat.Conn.CreateTable(l.t.Context(), catalog.ToIdentifier("bronze", name), sch); err != nil {
		l.t.Fatal(err)
	}
	return iceberg.Table{Catalog: l.cat, Namespace: "bronze", Name: name}
}

func (l *lake) load(name string) *table.Table {
	l.t.Helper()
	tbl, err := l.cat.Conn.LoadTable(l.t.Context(), catalog.ToIdentifier("bronze", name))
	if err != nil {
		l.t.Fatal(err)
	}
	return tbl
}

// add appends rows from..from+n-1 in the table's current schema, a column
// filled by its name, and returns the snapshot it made.
func (l *lake) add(name string, from, n int) int64 {
	l.t.Helper()
	tbl := l.load(name)
	sch, err := table.SchemaToArrowSchema(tbl.Schema(), nil, true, false)
	if err != nil {
		l.t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, sch)
	defer b.Release()
	for k := from; k < from+n; k++ {
		for i, f := range sch.Fields() {
			switch f.Name {
			case "id":
				b.Field(i).(*array.Int64Builder).Append(int64(k))
			case "sku":
				b.Field(i).(*array.StringBuilder).Append(fmt.Sprintf("W-%d", k%7))
			case "quantity", "qty":
				b.Field(i).(*array.Int64Builder).Append(int64(k % 100))
			case "placed_at":
				b.Field(i).(*array.TimestampBuilder).Append(arrow.Timestamp(base.Add(time.Duration(k) * time.Second).UnixMicro()))
			case "note":
				b.Field(i).(*array.StringBuilder).Append(fmt.Sprintf("n-%d", k))
			default:
				l.t.Fatalf("no value for column %s", f.Name)
			}
		}
	}
	rec := b.NewRecordBatch()
	defer rec.Release()
	rdr, err := array.NewRecordReader(sch, []arrow.RecordBatch{rec})
	if err != nil {
		l.t.Fatal(err)
	}
	defer rdr.Release()
	got, err := tbl.Append(l.t.Context(), rdr, nil)
	if err != nil {
		l.t.Fatal(err)
	}
	return got.CurrentSnapshot().SnapshotID
}

func open(t *testing.T, sources ...Source) *Session {
	t.Helper()
	s, err := Open(t.Context(), Options{}, sources...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

// first is the first row of a query, each value as DuckDB's Arrow prints
// it, copied out of the batch before the batch is released.
func first(t *testing.T, s *Session, query string) []string {
	t.Helper()
	rdr, err := s.Query(context.Background(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rdr.Release()
	for rdr.Next() {
		rec := rdr.RecordBatch()
		if rec.NumRows() == 0 {
			continue
		}
		out := make([]string, rec.NumCols())
		for c := range out {
			out[c] = strings.Clone(rec.Column(c).ValueStr(0))
		}
		return out
	}
	if err := rdr.Err(); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return nil
}

// columns is a query's column names.
func columns(t *testing.T, s *Session, query string) []string {
	t.Helper()
	rdr, err := s.Query(context.Background(), query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rdr.Release()
	var out []string
	for _, f := range rdr.Schema().Fields() {
		out = append(out, f.Name)
	}
	return out
}
