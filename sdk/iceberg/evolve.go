package iceberg

import (
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// OverwriteOption changes what an Overwrite may do to the table. One is
// defined, EvolveSchema; any other value is refused, not ignored.
type OverwriteOption string

// EvolveSchema lets an overwrite of the whole table (a nil filter, or
// iceberg.AlwaysTrue{}) make the table's columns the rows', in the same
// commit as the rows: a rebuilt model whose query changed. A column the rows
// lack is dropped; a column only the rows have is added, nullable, after the
// table's columns; a column whose type changed is dropped and added again
// with the rows' type; a required column the rows may leave NULL becomes
// nullable. A column that is the same keeps its field id.
//
// It is the table's schema history that changes, not its history: every
// snapshot before keeps its schema, and Plan at one of them reads the
// columns it had. An overwrite by a filter refuses it, because the rows that
// stay were written for the old columns.
const EvolveSchema OverwriteOption = "evolve-schema"

// evolution is the schema change one overwrite commits: to is the rows'
// columns as Iceberg types, their field ids meaningless, and table is the
// table as the change leaves it, which the rows' files are written for.
type evolution struct {
	to    *ice.Schema
	table *table.Table
}

// evolveWanted reads how, refusing what it does not know and EvolveSchema on
// an overwrite by a filter.
func (t Table) evolveWanted(filter ice.BooleanExpression, how []OverwriteOption) (bool, error) {
	evolve := false
	for _, h := range how {
		switch h {
		case EvolveSchema:
			evolve = true
		default:
			return false, fmt.Errorf("iceberg: Overwrite on %s: unknown option %q", t.Describe(), string(h))
		}
	}
	if _, whole := filter.(ice.AlwaysTrue); evolve && filter != nil && !whole {
		return false, fmt.Errorf("iceberg: Overwrite on %s: EvolveSchema needs an overwrite of the whole table, a nil filter; "+
			"the rows a filter keeps were written for the old columns", t.Describe())
	}
	return evolve, nil
}

// evolution stages the change on a transaction that is never committed, to
// get the table the rows' files have to be written for.
func (t Table) evolution(tbl *table.Table, as *arrow.Schema) (*evolution, error) {
	to, err := table.ArrowSchemaToIcebergWithFreshIDs(as, true)
	if err != nil {
		return nil, fmt.Errorf("iceberg: Overwrite on %s: the rows' Arrow schema: %w", t.Describe(), err)
	}
	staged, err := evolveSchema(tbl, tbl.NewTransaction(), to)
	if err != nil {
		return nil, fmt.Errorf("iceberg: Overwrite on %s: evolving the schema: %w", t.Describe(), err)
	}
	return &evolution{to: to, table: staged}, nil
}

// evolveSchema stages on txn the change that makes tbl's columns to's, and
// returns the table as txn now has it. Nothing to change stages nothing.
func evolveSchema(tbl *table.Table, txn *table.Transaction, to *ice.Schema) (*table.Table, error) {
	have := tbl.Schema()
	us := txn.UpdateSchema(true, false)
	for _, f := range have.Fields() {
		if _, ok := to.FindFieldByName(f.Name); !ok {
			us.DeleteColumn([]string{f.Name})
		}
	}
	for _, f := range to.Fields() {
		old, ok := have.FindFieldByName(f.Name)
		switch {
		case !ok:
			us.AddColumn([]string{f.Name}, f.Type, "", false, nil)
		case !old.Type.Equals(f.Type):
			us.DeleteColumn([]string{f.Name}).AddColumn([]string{f.Name}, f.Type, "", false, nil)
		case old.Required && !f.Required:
			us.UpdateColumn([]string{f.Name}, table.ColumnUpdate{Required: ice.Optional[bool]{Valid: true, Val: false}})
		}
	}
	if err := us.Commit(); err != nil {
		return nil, err
	}
	staged, err := txn.StagedTable()
	if err != nil {
		return nil, err
	}
	return staged.Table, nil
}
