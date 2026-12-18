package lake

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apache/iceberg-go/catalog"

	"brevis.sh/brevis/sdk/iceberg"
)

func snapshotsOf(t *testing.T, c Connection, namespace, name string) int {
	t.Helper()
	cat, err := c.Catalog.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := cat.LoadTable(t.Context(), catalog.ToIdentifier(namespace, name))
	if err != nil {
		t.Fatal(err)
	}
	return len(tbl.Metadata().Snapshots())
}

// EVERY TABLE BUILD LEAVES A SNAPSHOT, and maintain is what lets them go:
// a dry run says so and keeps them, a run expires all but the last, and
// the table still reads what the last build landed.
func TestMaintainExpiresTheSnapshotsTheBuildsLeft(t *testing.T) {
	c := lakeOf(t, 700)
	p := projectOf(t, map[string]string{"silver.by_sku": bySku})
	order := []string{"silver.by_sku"}
	for range 3 {
		if _, err := Build(t.Context(), c, p, order, Options{}); err != nil {
			t.Fatal(err)
		}
	}
	// An overwrite is two snapshots, the delete and the append.
	built := snapshotsOf(t, c, "silver", "by_sku")
	if built < 3 {
		t.Fatalf("%d snapshots after three builds; want at least 3", built)
	}
	expired := strconv.Itoa(built-1) + " snapshots expired"
	c.Maintenance = iceberg.Maintenance{ExpireOlderThan: time.Nanosecond, RetainLast: 1}

	done, err := Maintain(t.Context(), c, p, order, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 1 || !strings.HasPrefix(done[0].Report, "dry run") || !strings.Contains(done[0].Report, expired) {
		t.Errorf("dry run reported %+v; want one line saying %s", done, expired)
	}
	if n := snapshotsOf(t, c, "silver", "by_sku"); n != built {
		t.Errorf("%d snapshots after a dry run; it changed the table", n)
	}

	done, err = Maintain(t.Context(), c, p, order, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 1 || done[0].Target != "iceberg://lake/silver/by_sku" || !strings.Contains(done[0].Report, expired) {
		t.Errorf("reported %+v; want silver.by_sku with %s", done, expired)
	}
	if n := snapshotsOf(t, c, "silver", "by_sku"); n != 1 {
		t.Errorf("%d snapshots after maintain; want the last one", n)
	}
	if got := read(t, c, "SELECT sum(n)::BIGINT FROM silver.by_sku", "silver.by_sku"); !slices.Equal(got, []string{"700"}) {
		t.Errorf("read back %v; want [700]", got)
	}
}

// A model not built yet is said and passed over, and a view, which the lake
// never builds, is not a table to maintain.
func TestMaintainPassesOverWhatIsNotATableYet(t *testing.T) {
	c := lakeOf(t, 10)
	view := "/* brevis\nmaterialized: view\n*/\nSELECT * FROM bronze.orders\n"
	p := projectOf(t, map[string]string{"silver.by_sku": bySku, "silver.recent": view})
	done, err := Maintain(t.Context(), c, p, []string{"silver.by_sku", "silver.recent"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(done) != 1 || done[0].Ref != "silver.by_sku" || done[0].Report != "not built yet, nothing to maintain" {
		t.Errorf("reported %+v; want silver.by_sku not built yet, and the view left out", done)
	}
}

// One table that fails does not stop the next, and the error names it.
func TestMaintainGoesOnPastAFailureAndNamesIt(t *testing.T) {
	c := lakeOf(t, 10)
	p := projectOf(t, map[string]string{"silver.by_sku": bySku, "silver.again": bySku})
	order := []string{"silver.again", "silver.by_sku"}
	if _, err := Build(t.Context(), c, p, order, Options{}); err != nil {
		t.Fatal(err)
	}
	// Under a day, orphan removal could take a file a writer has not committed.
	c.Maintenance = iceberg.Maintenance{OrphansOlderThan: time.Hour}
	done, err := Maintain(t.Context(), c, p, order, false)
	if err == nil || !strings.Contains(err.Error(), "silver.again") || !strings.Contains(err.Error(), "silver.by_sku") {
		t.Errorf("error %v; want both tables named", err)
	}
	if len(done) != 0 {
		t.Errorf("reported %+v for tables that failed", done)
	}
}

func TestTheMaintainBlockChangesTheDefaults(t *testing.T) {
	t.Setenv("LAKE_CATALOG_DSN", "postgres://catalog")
	t.Setenv("LAKE_S3_SECRET", "s3cr3t")
	c, err := LoadConnection(registry(t, lakeOnS3), "lake")
	if err != nil {
		t.Fatal(err)
	}
	if c.Maintenance != iceberg.DefaultMaintenance() {
		t.Errorf("no block gave %+v; want the defaults, the gateway's", c.Maintenance)
	}

	block := lakeOnS3 + "    maintain:\n      expire_older_than: 72h\n      retain_last: 3\n      orphans_older_than: 0s\n"
	c, err = LoadConnection(registry(t, block), "lake")
	if err != nil {
		t.Fatal(err)
	}
	want := iceberg.DefaultMaintenance()
	want.ExpireOlderThan, want.RetainLast, want.OrphansOlderThan = 72*time.Hour, 3, 0
	if c.Maintenance != want {
		t.Errorf("maintenance %+v; want %+v", c.Maintenance, want)
	}

	for _, bad := range []string{"7d", "-1h"} {
		_, err = LoadConnection(registry(t, lakeOnS3+"    maintain:\n      expire_older_than: "+bad+"\n"), "lake")
		if err == nil || !strings.Contains(err.Error(), "connections.lake.maintain.expire_older_than") || !strings.Contains(err.Error(), "168h") {
			t.Errorf("%s: %v; want the field named and an example", bad, err)
		}
	}
}
