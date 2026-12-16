//go:build duckdb_arrow

package duck

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/iceberg"
)

// Land runs query and writes its rows to into with iceberg.Table.Overwrite:
// in place of the rows filter matches, or of every row when filter is nil.
// opt carries the BatchKey, and a replay of a key writes nothing.
//
// The TABLE decides the types, not DuckDB. When into exists, each of its
// columns comes out of the query CAST to the table's type: DuckDB returns a
// sum of integers as decimal(38,0) and every column as nullable, and the
// table may say long and required. A required column that gets a NULL fails
// the write, naming the column. A column the query has and the table does
// not, or the reverse, is refused by Overwrite, naming them: Land never
// alters a table. When into does not exist, it is created from the query's
// own types if CreateTable says so.
//
// how goes to Overwrite. With iceberg.EvolveSchema the QUERY decides the
// types instead, as when the table is created: nothing is CAST, and the
// table becomes the query's columns in the same commit, for a rebuilt model
// whose query changed.
//
// query is one SELECT, without a trailing semicolon: Land wraps it.
func (s *Session) Land(ctx context.Context, query string, into iceberg.Table, filter ice.BooleanExpression, opt sdk.WriteOptions, how ...iceberg.OverwriteOption) (*sdk.LoadResult, error) {
	var target *ice.Schema
	if !slices.Contains(how, iceberg.EvolveSchema) {
		switch plan, err := into.Plan(ctx); {
		case err == nil:
			target = plan.Schema
		case errors.Is(err, catalog.ErrNoSuchTable):
			// Overwrite creates it from the rows' schema, or refuses.
		default:
			return nil, fmt.Errorf("duck: Land in %s: %w", into.Describe(), err)
		}
	}

	if target != nil {
		var err error
		if query, err = s.inTypesOf(ctx, query, target); err != nil {
			return nil, err
		}
	}
	rdr, err := s.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("duck: Land in %s: %w", into.Describe(), err)
	}
	defer rdr.Release()

	rows := ownRows(rdr, target)
	defer rows.Release()
	return into.Overwrite(ctx, rows, filter, opt, how...)
}

// inTypesOf wraps query so that each column the table has comes out CAST to
// the table's type, in the table's order. A column the table lacks passes
// through as it is, for Overwrite to refuse by name.
func (s *Session) inTypesOf(ctx context.Context, query string, target *ice.Schema) (string, error) {
	rdr, err := s.Query(ctx, "SELECT * FROM ("+query+") LIMIT 0")
	if err != nil {
		return "", fmt.Errorf("duck: reading the query's columns: %w", err)
	}
	got := rdr.Schema().Fields()
	rdr.Release()

	have := make(map[string]bool, len(got))
	for _, f := range got {
		have[f.Name] = true
	}
	var cols []string
	for _, f := range target.Fields() {
		if !have[f.Name] {
			continue
		}
		t, err := duckType(f.Type)
		if err != nil {
			return "", fmt.Errorf("duck: column %s: %w", f.Name, err)
		}
		cols = append(cols, "CAST("+ident(f.Name)+" AS "+t+") AS "+ident(f.Name))
	}
	for _, f := range got {
		if _, ok := target.FindFieldByName(f.Name); !ok {
			cols = append(cols, ident(f.Name))
		}
	}
	return "SELECT " + strings.Join(cols, ", ") + " FROM (" + query + ")", nil
}

// owned is DuckDB's rows copied into Go memory one batch at a time, with
// the table's required columns marked not null.
//
// A COPY, because a batch from DuckDB is C memory freed with the batch, and
// what reads it may keep a value past that. iceberg-go does: on a table
// partitioned by a string column, the partition value it puts in each data
// file is (*array.String).Value, a string over the batch's buffer, and it
// reaches the manifest at commit, after the batch is released. Copying a
// batch costs one memcpy of it; a value read from freed memory costs a
// manifest with a wrong partition and no error, which no test can be
// trusted to see, since freed memory usually still holds the old bytes.
type owned struct {
	in       array.RecordReader
	schema   *arrow.Schema
	required map[int]bool
	cur      arrow.RecordBatch
	err      error
	refs     atomic.Int64
}

func ownRows(in array.RecordReader, target *ice.Schema) *owned {
	fields := in.Schema().Fields()
	required := map[int]bool{}
	for i, f := range fields {
		if target == nil {
			continue
		}
		if tf, ok := target.FindFieldByName(f.Name); ok && tf.Required {
			fields[i].Nullable = false
			required[i] = true
		}
	}
	md := in.Schema().Metadata()
	o := &owned{in: in, schema: arrow.NewSchema(fields, &md), required: required}
	o.refs.Store(1)
	return o
}

func (o *owned) Schema() *arrow.Schema { return o.schema }

func (o *owned) Next() bool {
	if o.cur != nil {
		o.cur.Release()
		o.cur = nil
	}
	if o.err != nil || !o.in.Next() {
		return false
	}
	rec := o.in.RecordBatch()
	cols := make([]arrow.Array, rec.NumCols())
	release := func() {
		for _, c := range cols {
			if c != nil {
				c.Release()
			}
		}
	}
	for i := range cols {
		col := rec.Column(i)
		if o.required[i] && col.NullN() > 0 {
			release()
			o.err = fmt.Errorf("duck: column %s is required in the table, and the query returned NULL in it", o.schema.Field(i).Name)
			return false
		}
		c, err := array.Concatenate([]arrow.Array{col}, memory.DefaultAllocator)
		if err != nil {
			release()
			o.err = fmt.Errorf("duck: copying column %s out of DuckDB: %w", o.schema.Field(i).Name, err)
			return false
		}
		cols[i] = c
	}
	o.cur = array.NewRecordBatch(o.schema, cols, rec.NumRows())
	release()
	return true
}

func (o *owned) RecordBatch() arrow.RecordBatch { return o.cur }

// Record is RecordBatch, for the interface's deprecated name.
func (o *owned) Record() arrow.RecordBatch { return o.cur }

func (o *owned) Err() error {
	if o.err != nil {
		return o.err
	}
	return o.in.Err()
}

func (o *owned) Retain() { o.refs.Add(1) }

func (o *owned) Release() {
	if o.refs.Add(-1) == 0 && o.cur != nil {
		o.cur.Release()
		o.cur = nil
	}
}
