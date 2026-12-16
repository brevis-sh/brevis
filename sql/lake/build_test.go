package lake

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/hadoop"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/duck"
	"brevis.sh/brevis/sdk/iceberg"
	"brevis.sh/brevis/sql/internal/project"
)

// lakeOf is a catalog in a temporary directory with the namespaces the
// tests use, and bronze.orders landed from DuckDB: n rows, sku W-(k%7),
// quantity k%100.
func lakeOf(t *testing.T, n int) Connection {
	t.Helper()
	cat, err := hadoop.NewCatalog(t.Context(), "lake", "file://"+t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"bronze", "silver", "gold"} {
		if err := cat.CreateNamespace(t.Context(), catalog.ToIdentifier(ns), nil); err != nil {
			t.Fatal(err)
		}
	}
	c := Connection{Catalog: iceberg.Catalog{Name: "lake", Conn: cat}}
	seed(t, c, n)
	return c
}

// seed replaces bronze.orders with n rows.
func seed(t *testing.T, c Connection, n int) {
	t.Helper()
	s, err := duck.Open(t.Context(), duck.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	yes := true
	orders := iceberg.Table{Catalog: c.Catalog, Namespace: "bronze", Name: "orders", CreateTable: &yes}
	q := "SELECT i AS id, 'W-' || (i % 7)::VARCHAR AS sku, i % 100 AS quantity FROM range(" + strconv.Itoa(n) + ") t(i)"
	if _, err := s.Land(t.Context(), q, orders, nil, sdk.WriteOptions{}); err != nil {
		t.Fatal(err)
	}
}

// projectOf writes models/<schema>/<name>.sql for each "schema.name" and loads it.
func projectOf(t *testing.T, models map[string]string) *project.Project {
	t.Helper()
	root := t.TempDir()
	for ref, sql := range models {
		schema, name, _ := strings.Cut(ref, ".")
		dir := filepath.Join(root, "models", schema)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".sql"), []byte(sql), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p, err := project.Load(root, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// read is the first row of a query over the given lake tables.
func read(t *testing.T, c Connection, query string, tables ...string) []string {
	t.Helper()
	var sources []duck.Source
	for _, r := range tables {
		ns, name, _ := strings.Cut(r, ".")
		sources = append(sources, duck.Source{Name: r, Table: c.table(ns, name)})
	}
	s, err := duck.Open(t.Context(), duck.Options{}, sources...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	rdr, err := s.Query(t.Context(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Release()
	for rdr.Next() {
		rec := rdr.RecordBatch()
		if rec.NumRows() == 0 {
			continue
		}
		out := make([]string, rec.NumCols())
		for i := range out {
			out[i] = strings.Clone(rec.Column(i).ValueStr(0))
		}
		return out
	}
	return nil
}

const bySku = `/* brevis
materialized: table
*/
SELECT sku, count(*) AS n, sum(quantity) AS quantity
  FROM bronze.orders
 GROUP BY sku;
`

const top = `/* brevis
materialized: table
*/
SELECT sku, n FROM silver.by_sku ORDER BY quantity DESC LIMIT 3
`

// A PROJECT BUILDS IN ORDER, each model reading the snapshot the one before
// it landed, and each lands as iceberg://{catalog}/{namespace}/{table}.
func TestAProjectBuildsInOrderOnTheLake(t *testing.T) {
	c := lakeOf(t, 7000)
	p := projectOf(t, map[string]string{"silver.by_sku": bySku, "gold.top": top})
	order, err := p.Select("")
	if err != nil {
		t.Fatal(err)
	}
	res, err := Build(t.Context(), c, p, order, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range res.Built {
		got = append(got, b.Target+" "+strconv.FormatInt(*b.Rows, 10))
	}
	if want := []string{"iceberg://lake/silver/by_sku 7", "iceberg://lake/gold/top 3"}; !slices.Equal(got, want) {
		t.Errorf("built %v, want %v", got, want)
	}
	if got := read(t, c, "SELECT sum(n)::BIGINT FROM silver.by_sku", "silver.by_sku"); !slices.Equal(got, []string{"7000"}) {
		t.Errorf("sum(n) %v, want 7000", got)
	}
}

// A TABLE IS REPLACED, NOT ADDED TO: built again over a source that changed,
// it holds the new answer only.
func TestATableIsReplacedOnEveryBuild(t *testing.T) {
	c := lakeOf(t, 7000)
	p := projectOf(t, map[string]string{"silver.by_sku": bySku})
	for _, n := range []int{7000, 70} {
		seed(t, c, n)
		if _, err := Build(t.Context(), c, p, []string{"silver.by_sku"}, Options{}); err != nil {
			t.Fatal(err)
		}
		if got := read(t, c, "SELECT count(*), sum(n)::BIGINT FROM silver.by_sku", "silver.by_sku"); !slices.Equal(got, []string{"7", strconv.Itoa(n)}) {
			t.Errorf("after a build over %d rows: %v", n, got)
		}
	}
}

// A STEP RETRIED IN THE SAME RUN LANDS NOTHING TWICE, and says no rows rather
// than zero.
func TestARetryInTheSameRunLandsNothing(t *testing.T) {
	t.Setenv(sdk.EnvRunID, "run-42")
	c := lakeOf(t, 70)
	p := projectOf(t, map[string]string{"silver.by_sku": bySku})
	if _, err := Build(t.Context(), c, p, []string{"silver.by_sku"}, Options{}); err != nil {
		t.Fatal(err)
	}
	seed(t, c, 7000) // what a retry would land if it wrote
	res, err := Build(t.Context(), c, p, []string{"silver.by_sku"}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Built[0].Rows != nil {
		t.Errorf("the retry reported %d rows; a replay counts nothing", *res.Built[0].Rows)
	}
	if got := read(t, c, "SELECT sum(n)::BIGINT FROM silver.by_sku", "silver.by_sku"); !slices.Equal(got, []string{"70"}) {
		t.Errorf("sum(n) %v after the retry, want the first build's 70", got)
	}
}

func TestWhatTheLakeDoesNotBuildIsRefusedByName(t *testing.T) {
	c := lakeOf(t, 7)
	for _, tc := range []struct{ name, sql, want string }{
		{"silver.v", "/* brevis\nmaterialized: view\n*/\nSELECT 1 AS x", "view"},
		{"silver.loose", "/* brevis\nmaterialized: table\n*/\nSELECT * FROM orders", `"orders"`},
	} {
		p := projectOf(t, map[string]string{tc.name: tc.sql})
		_, err := Build(t.Context(), c, p, []string{tc.name}, Options{})
		if err == nil || !strings.Contains(err.Error(), tc.name) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v; want a refusal naming the model and %s", tc.name, err, tc.want)
		}
	}
}

// columnsOf is the table's columns, in order.
func columnsOf(t *testing.T, c Connection, ns, name string) []string {
	t.Helper()
	tbl, err := c.Catalog.Conn.LoadTable(t.Context(), catalog.ToIdentifier(ns, name))
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for _, f := range tbl.Schema().Fields() {
		cols = append(cols, f.Name)
	}
	return cols
}

// A MODEL WHOSE QUERY CHANGED IS REBUILT AS IT NOW IS: a column dropped, one
// retyped and one added, in one build, with the query's own types.
func TestATableModelWhoseQueryChangedIsRebuiltAsItNowIs(t *testing.T) {
	c := lakeOf(t, 700)
	if _, err := Build(t.Context(), c, projectOf(t, map[string]string{"silver.by_sku": bySku}), []string{"silver.by_sku"}, Options{}); err != nil {
		t.Fatal(err)
	}
	changed := "/* brevis\nmaterialized: table\n*/\n" +
		"SELECT sku, sum(quantity)::VARCHAR AS quantity, count(*) AS orders FROM bronze.orders GROUP BY sku\n"
	if _, err := Build(t.Context(), c, projectOf(t, map[string]string{"silver.by_sku": changed}), []string{"silver.by_sku"}, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := columnsOf(t, c, "silver", "by_sku"); !slices.Equal(got, []string{"sku", "quantity", "orders"}) {
		t.Errorf("columns %v; want [sku quantity orders]", got)
	}
	got := read(t, c, "SELECT typeof(quantity), typeof(orders), sum(orders)::BIGINT FROM silver.by_sku GROUP BY ALL", "silver.by_sku")
	if !slices.Equal(got, []string{"VARCHAR", "BIGINT", "700"}) {
		t.Errorf("read back %v; want [VARCHAR BIGINT 700]", got)
	}
}
