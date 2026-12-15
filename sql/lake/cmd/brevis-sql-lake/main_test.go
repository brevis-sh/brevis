package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/duck"
	"brevis.sh/brevis/sdk/iceberg"
	"brevis.sh/brevis/sql/lake"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A PROJECT ON A LAKE IN A FILE: brevis.yaml names a SQLite catalog, the
// build lands both models and tells the engine so, one landed line each.
func TestBuildLandsAProjectOnASQLiteLake(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LAKE_DSN", "file:"+filepath.Join(root, "catalog.db"))
	write(t, filepath.Join(root, "brevis.yaml"), `connections:
  - name: lake
    dialect: lake
    catalog:
      type: sqlite
      dsn_from: LAKE_DSN
      warehouse: file://`+filepath.Join(root, "warehouse")+"\n")
	write(t, filepath.Join(root, "models/silver/by_sku.sql"), "/* brevis\nmaterialized: table\n*/\n"+
		"SELECT sku, count(*) AS n FROM bronze.orders GROUP BY sku;\n")
	write(t, filepath.Join(root, "models/gold/skus.sql"), "/* brevis\nmaterialized: table\n*/\n"+
		"SELECT count(*) AS skus FROM silver.by_sku\n")

	c, err := lake.LoadConnection(filepath.Join(root, "brevis.yaml"), "lake")
	if err != nil {
		t.Fatal(err)
	}
	s, err := duck.Open(t.Context(), duck.Options{})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	orders := iceberg.Table{Catalog: c.Catalog, Namespace: "bronze", Name: "orders", CreateTable: &yes}
	_, err = s.Land(t.Context(), "SELECT 'W-' || (i % 7)::VARCHAR AS sku FROM range(700) t(i)", orders, nil, sdk.WriteOptions{})
	_ = s.Close()
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := run([]string{"build", "--project", root, "--connection", "lake"}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{
		`@brevis:{"type":"landed","target":"iceberg://lake/silver/by_sku","rows":7}`,
		`@brevis:{"type":"landed","target":"iceberg://lake/gold/skus","rows":1}`,
		"2 models built on the lake lake",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output has no %s:\n%s", want, out.String())
		}
	}
}

func TestBuildWithoutAConnectionIsRefused(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "models/silver/x.sql"), "/* brevis\nmaterialized: table\n*/\nSELECT 1 AS x\n")
	err := run([]string{"build", "--project", root}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--connection") {
		t.Errorf("%v; want a refusal naming --connection", err)
	}
}

// AN INCREMENTAL MODEL PUBLISHES ITS WATERMARK on brevis-sql's context line,
// keyed by model, after the landed lines; --full-refresh is a flag of build.
func TestBuildPublishesTheWatermark(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LAKE_DSN", "file:"+filepath.Join(root, "catalog.db"))
	write(t, filepath.Join(root, "brevis.yaml"), `connections:
  - name: marks
    dialect: lake
    catalog:
      type: sqlite
      dsn_from: LAKE_DSN
      warehouse: file://`+filepath.Join(root, "warehouse")+"\n")
	write(t, filepath.Join(root, "models/silver/events.sql"), "/* brevis\nmaterialized: incremental\n"+
		"unique_key: [id]\nwatermark: updated_at\n*/\nSELECT id, updated_at FROM bronze.events\n")

	c, err := lake.LoadConnection(filepath.Join(root, "brevis.yaml"), "marks")
	if err != nil {
		t.Fatal(err)
	}
	s, err := duck.Open(t.Context(), duck.Options{})
	if err != nil {
		t.Fatal(err)
	}
	yes := true
	events := iceberg.Table{Catalog: c.Catalog, Namespace: "bronze", Name: "events", CreateTable: &yes}
	_, err = s.Land(t.Context(), "SELECT i AS id, TIMESTAMP '2026-03-11 00:00:00' + to_hours(i) AS updated_at FROM range(5) t(i)",
		events, nil, sdk.WriteOptions{})
	_ = s.Close()
	if err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{}, {"--full-refresh"}} {
		var out bytes.Buffer
		if err := run(append([]string{"build", "--project", root, "--connection", "marks"}, args...), &out); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out.String())
		}
		want := `@brevis:{"type":"context","value":{"silver.events":"2026-03-11T04:00:00Z"}}`
		if !strings.Contains(out.String(), `"rows":5}`+"\n"+want+"\n") {
			t.Errorf("%v: the output has no %s after the landed line:\n%s", args, want, out.String())
		}
	}
}
