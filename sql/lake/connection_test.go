package lake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"brevis.sh/brevis/sdk/iceberg"
)

func registry(t *testing.T, yaml string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "brevis.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const lakeOnS3 = `connections:
  - name: warehouse
    dialect: postgres
  - name: lake
    dialect: lake
    extensions: /opt/duckdb/extensions
    catalog:
      type: sql
      dsn_from: LAKE_CATALOG_DSN
      warehouse: s3://lake/warehouse
      io:
        s3.region: us-east-1
        s3.secret-access-key_from: LAKE_S3_SECRET
`

// THE FILE NAMES VARIABLES, THE CONNECTION HOLDS THEIR VALUES, and the
// connection's name is the catalog's.
func TestALakeConnectionReadsItsSecretsFromTheEnvironment(t *testing.T) {
	t.Setenv("LAKE_CATALOG_DSN", "postgres://catalog")
	t.Setenv("LAKE_S3_SECRET", "s3cr3t")
	c, err := LoadConnection(registry(t, lakeOnS3), "lake")
	if err != nil {
		t.Fatal(err)
	}
	want := iceberg.Catalog{
		Name: "lake", Type: iceberg.SQL, DSN: "postgres://catalog", Warehouse: "s3://lake/warehouse",
		IO: map[string]string{"s3.region": "us-east-1", "s3.secret-access-key": "s3cr3t"},
	}
	if c.Catalog.Name != want.Name || c.Catalog.Type != want.Type || c.Catalog.DSN != want.DSN ||
		c.Catalog.Warehouse != want.Warehouse || len(c.Catalog.IO) != 2 ||
		c.Catalog.IO["s3.region"] != "us-east-1" || c.Catalog.IO["s3.secret-access-key"] != "s3cr3t" {
		t.Errorf("catalog %+v, want %+v", c.Catalog, want)
	}
	if c.Extensions != "/opt/duckdb/extensions" {
		t.Errorf("extensions %q", c.Extensions)
	}
}

func TestAConnectionThatCannotBeBuiltIsRefusedByName(t *testing.T) {
	t.Setenv("LAKE_CATALOG_DSN", "postgres://catalog")
	for _, tc := range []struct {
		name, yaml, conn string
		want             []string
	}{
		{"missing", lakeOnS3, "nope", []string{"nope", "warehouse, lake"}},
		{"not a lake", lakeOnS3, "warehouse", []string{`"warehouse"`, "dialect: lake"}},
		{"unset variable", lakeOnS3, "lake", []string{"io.s3.secret-access-key_from", "LAKE_S3_SECRET"}},
		{"plain secret", strings.Replace(lakeOnS3, "s3.secret-access-key_from: LAKE_S3_SECRET", "s3.secret-access-key: s3cr3t", 1),
			"lake", []string{"io.s3.secret-access-key", "_from"}},
		{"unknown type", strings.Replace(lakeOnS3, "type: sql", "type: glue", 1), "lake", []string{`"glue"`, "sqlite"}},
		{"no dsn", strings.Replace(lakeOnS3, "dsn_from: LAKE_CATALOG_DSN", "uri: x", 1), "lake", []string{"dsn_from"}},
		{"no yaml", "connections: [", "lake", []string{"does not parse"}},
	} {
		_, err := LoadConnection(registry(t, tc.yaml), tc.conn)
		for _, w := range tc.want {
			if err == nil || !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %v; want it to name %s", tc.name, err, w)
			}
		}
		if err != nil && strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: the error quotes the secret: %v", tc.name, err)
		}
	}
}
