//go:build duckdb_arrow

package duck

import (
	"fmt"
	"regexp"
	"strings"

	ice "github.com/apache/iceberg-go"

	"brevis.sh/brevis/sdk/iceberg"
)

// A Source is an Iceberg table the SQL reads by name.
type Source struct {
	// Name is how the SQL names the table: "events", or "bronze.events" for
	// the view events in the schema bronze. Lower case letters, digits and
	// underscores, because the SQL names it without quotes.
	Name string

	// Table is the table read.
	Table iceberg.Table

	// At picks the snapshot read: iceberg.AtSnapshot, iceberg.AsOf. None is
	// the current snapshot.
	At []iceberg.PlanOption
}

var sourceName = regexp.MustCompile(`^[a-z_][a-z0-9_]*(\.[a-z_][a-z0-9_]*)?$`)

func checkNames(sources []Source) error {
	seen := make(map[string]bool, len(sources))
	for _, src := range sources {
		if !sourceName.MatchString(src.Name) {
			return fmt.Errorf("duck: Source %q: a name is table or schema.table, in lower case letters, digits "+
				"and underscores, because the SQL names it without quotes", src.Name)
		}
		if seen[src.Name] {
			return fmt.Errorf("duck: Source %q is named twice; one name is one view", src.Name)
		}
		seen[src.Name] = true
	}
	return nil
}

// viewOf is the statements that make a planned table readable under name.
//
// The files are read by FIELD ID, through read_parquet's schema map: by name,
// a column renamed after a file was written reads as two columns, half NULL
// each (measured 2026-12-14). The map holds the top-level columns; a struct
// is read by the structure in the file.
func viewOf(name string, plan iceberg.ReadPlan) ([]string, error) {
	var out []string
	if schema, _, ok := strings.Cut(name, "."); ok {
		out = append(out, "CREATE SCHEMA IF NOT EXISTS "+schema)
	}

	fields := plan.Schema.Fields()
	types := make([]string, len(fields))
	for i, f := range fields {
		t, err := duckType(f.Type)
		if err != nil {
			return nil, fmt.Errorf("duck: %s, column %s: %w", plan.Table, f.Name, err)
		}
		types[i] = t
	}

	// A table with no snapshot, or none of its files left, has no file for
	// read_parquet to read, and still has its columns.
	if len(plan.Files) == 0 {
		cols := make([]string, len(fields))
		for i, f := range fields {
			cols[i] = "CAST(NULL AS " + types[i] + ") AS " + ident(f.Name)
		}
		return append(out, "CREATE VIEW "+name+" AS SELECT "+strings.Join(cols, ", ")+" LIMIT 0"), nil
	}

	paths := make([]string, len(plan.Files))
	for i, f := range plan.Files {
		p, err := localPath(plan.Table, f.Path)
		if err != nil {
			return nil, err
		}
		paths[i] = literal(p)
	}
	columns := make([]string, len(fields))
	for i, f := range fields {
		columns[i] = fmt.Sprintf("%d: {name: %s, type: %s, default_value: NULL}", f.ID, literal(f.Name), literal(types[i]))
	}
	return append(out, fmt.Sprintf("CREATE VIEW %s AS SELECT * FROM read_parquet([%s], schema = MAP {%s})",
		name, strings.Join(paths, ", "), strings.Join(columns, ", "))), nil
}

// localPath is a file:// path as DuckDB opens it.
func localPath(table, path string) (string, error) {
	if p, ok := strings.CutPrefix(path, "file://"); ok {
		return p, nil
	}
	if strings.Contains(path, "://") {
		return "", fmt.Errorf("duck: %s has %s; this version reads local warehouses only, S3 and GCS come with httpfs", table, path)
	}
	return path, nil
}

// duckType is an Iceberg type as DuckDB spells it.
func duckType(t ice.Type) (string, error) {
	switch t := t.(type) {
	case ice.BooleanType:
		return "BOOLEAN", nil
	case ice.Int32Type:
		return "INTEGER", nil
	case ice.Int64Type:
		return "BIGINT", nil
	case ice.Float32Type:
		return "FLOAT", nil
	case ice.Float64Type:
		return "DOUBLE", nil
	case ice.DecimalType:
		return fmt.Sprintf("DECIMAL(%d,%d)", t.Precision(), t.Scale()), nil
	case ice.DateType:
		return "DATE", nil
	case ice.TimeType:
		return "TIME", nil
	case ice.TimestampType:
		return "TIMESTAMP", nil
	case ice.TimestampTzType:
		return "TIMESTAMPTZ", nil
	case ice.TimestampNsType:
		return "TIMESTAMP_NS", nil
	case ice.StringType:
		return "VARCHAR", nil
	case ice.UUIDType:
		return "UUID", nil
	case ice.BinaryType, ice.FixedType:
		return "BLOB", nil
	case *ice.ListType:
		e, err := duckType(t.Element)
		return e + "[]", err
	case *ice.MapType:
		k, err := duckType(t.KeyType)
		if err != nil {
			return "", err
		}
		v, err := duckType(t.ValueType)
		return "MAP(" + k + ", " + v + ")", err
	case *ice.StructType:
		parts := make([]string, len(t.FieldList))
		for i, f := range t.FieldList {
			ft, err := duckType(f.Type)
			if err != nil {
				return "", err
			}
			parts[i] = ident(f.Name) + " " + ft
		}
		return "STRUCT(" + strings.Join(parts, ", ") + ")", nil
	}
	return "", fmt.Errorf("DuckDB has no type for Iceberg's %s", t)
}

// literal is s as a SQL string literal.
func literal(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// ident is s as a quoted SQL identifier.
func ident(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
