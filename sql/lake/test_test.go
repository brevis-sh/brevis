package lake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"brevis.sh/brevis/sql/internal/check"
	"brevis.sh/brevis/sql/internal/model"
	"brevis.sh/brevis/sql/internal/project"
)

// checked is brevis-sql's check fixture, built on a lake.
func checked(t *testing.T) (Connection, *project.Project, []string) {
	t.Helper()
	c := lakeOf(t, 1)
	p, err := project.Load("testdata/checks", "postgres")
	if err != nil {
		t.Fatal(err)
	}
	order, err := p.Select("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(t.Context(), c, p, order, Options{}); err != nil {
		t.Fatal(err)
	}
	return c, p, order
}

// THE FOUR KINDS FIND WHAT THEY FIND ON POSTGRES: brevis-sql's
// TestEveryKindFindsItsViolation, its fixture and its answers, on the lake.
func TestEveryKindFindsItsViolationOnTheLake(t *testing.T) {
	c, p, order := checked(t)
	res, err := Test(t.Context(), c, p, order)
	if err != nil {
		t.Fatal(err)
	}
	if res.Ran != 4 || len(res.Failed) != 4 {
		t.Fatalf("ran %d, failed %d; the fixture declares 4 and plants one of each:\n%+v", res.Ran, len(res.Failed), res.Failed)
	}
	kinds := map[string]check.Failure{}
	for _, f := range res.Failed {
		kinds[f.Kind] = f
		if f.Rows != 1 || f.Model != "bvs_chk_it.orders" {
			t.Errorf("%s: %d rows on %s; one is planted on bvs_chk_it.orders", f.Kind, f.Rows, f.Model)
		}
	}
	for kind, want := range map[string]string{"unique": "A", "accepted_values": "lost", "relationships": "c9", "not_null": ""} {
		if got := kinds[kind].Value; got != want {
			t.Errorf("%s shows %q, and Postgres shows %q", kind, got, want)
		}
	}
	if col := kinds["not_null"].Column; col != "order_id" {
		t.Errorf("not_null names the column %q", col)
	}
}

// A CLEAN MODEL FAILS NOTHING, the half that makes the other half worth
// anything, as brevis-sql's TestACleanModelFailsNothing.
func TestACleanModelFailsNothingOnTheLake(t *testing.T) {
	c, p, _ := checked(t)
	clean := p.Models["bvs_chk_it.parents"]
	clean.Tests = []model.Test{
		{Kind: "unique", Columns: []string{"customer_id"}},
		{Kind: "accepted_values", Columns: []string{"customer_id"}, Values: []string{"c1", "c2"}},
	}
	p.Models["bvs_chk_it.parents"] = clean
	res, err := Test(t.Context(), c, p, []string{"bvs_chk_it.parents"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ran != 2 || len(res.Failed) != 0 {
		t.Errorf("ran %d, failed %+v", res.Ran, res.Failed)
	}
}

// FUNCTIONS ARE DUCKDB MACROS, run in every session before the model; one
// DuckDB refuses names its file and what a function is on the lake.
func TestFunctionsRunInEverySession(t *testing.T) {
	c := lakeOf(t, 1)
	root := t.TempDir()
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("functions/util/cents_to_dollars.sql", "CREATE OR REPLACE MACRO util.cents_to_dollars(cents) AS cents::DECIMAL(16, 2) / 100;\n")
	write("models/silver/prices.sql", "/* brevis\nmaterialized: table\n*/\nSELECT util.cents_to_dollars(1250) AS price\n")
	write("models/gold/total.sql", "/* brevis\nmaterialized: table\n*/\nSELECT util.cents_to_dollars(100) + sum(price) AS total FROM silver.prices\n")
	p, err := project.Load(root, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(t.Context(), c, p, []string{"silver.prices", "gold.total"}, Options{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, c, "SELECT total::VARCHAR FROM gold.total", "gold.total"); len(got) != 1 || got[0] != "13.5" {
		t.Errorf("gold.total %v, want 13.5", got)
	}

	write("functions/util/cents_to_dollars.sql", "create or replace function util.cents_to_dollars(cents numeric) returns numeric\n"+
		"language sql immutable as $$ select (cents::numeric(16, 2) / 100) $$;\n")
	p, err = project.Load(root, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	_, err = Build(t.Context(), c, p, []string{"silver.prices"}, Options{})
	if err == nil || !strings.Contains(err.Error(), "cents_to_dollars.sql") || !strings.Contains(err.Error(), "CREATE OR REPLACE MACRO") {
		t.Errorf("%v; want a refusal naming the file and what a function is on the lake", err)
	}
}
