package iceberg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/gateway"
	"brevis.sh/brevis/sdk"
	toice "brevis.sh/brevis/sdk/iceberg"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/catalog/hadoop"
)

var events = sdk.Schema{
	{Name: "event_id", Type: sdk.TypeString, Required: true},
	{Name: "host", Type: sdk.TypeString},
}

// lake puts a filesystem catalog behind every catalog New opens in this
// test, the way sdk/iceberg's own tests do, so nothing here needs a service.
func lake(t *testing.T) catalog.Catalog {
	t.Helper()
	cat, err := hadoop.NewCatalog(t.Context(), "lake", "file://"+t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn = cat
	t.Cleanup(func() { conn = nil })
	return cat
}

// created makes bronze.events the way its owner would, with the SDK.
func created(t *testing.T, cat catalog.Catalog) {
	t.Helper()
	yes := true
	tbl := toice.Table{Catalog: toice.Catalog{Name: "lake", Conn: cat}, Namespace: "bronze", Name: "events", CreateTable: &yes}
	if _, err := tbl.Write(context.Background(), nil, sdk.WriteOptions{Columns: events.Names(), Schema: events}); err != nil {
		t.Fatal(err)
	}
}

func block() gateway.Sink {
	return gateway.Sink{Type: Sink, Catalog: "lake", Table: "bronze.events", Write: gateway.WriteAppend}
}

func build(s gateway.Sink) gateway.Build {
	return gateway.Build{
		Ctx:      context.Background(),
		Sink:     s,
		Flush:    gateway.Flush{Every: 5 * time.Minute, Records: 50000},
		Catalogs: map[string]gateway.Catalog{"lake": {Type: gateway.CatalogSQL, DSNFrom: "LAKE_TEST_DSN"}},
	}
}

func envelopes(n int) []gateway.Envelope {
	out := make([]gateway.Envelope, n)
	for i := range out {
		id := fmt.Sprintf("e-%d", i)
		out[i] = sdk.Envelope{Provider: "gateway", Entity: "events", SourceKey: id, RecordTS: "2026-12-14T10:00:00Z",
			Payload: map[string]any{"event_id": id, "host": "edge-1"}}
	}
	return out
}

// EACH REFUSAL NAMES THE FIELD, before anything is opened: what the driver
// cannot honor is said at startup, not discovered in the first batch.
func TestNewRefusesWhatTheDriverCannotHonor(t *testing.T) {
	t.Setenv("LAKE_TEST_DSN", "postgres://unused")
	cases := map[string]struct {
		edit func(*gateway.Build)
		want string
	}{
		"merge":           {func(b *gateway.Build) { b.Sink.Write = gateway.WriteMerge }, "`write`"},
		"a short flush":   {func(b *gateway.Build) { b.Flush.Every = 30 * time.Second }, "`buffer.flush.every` is 30s"},
		"no catalog":      {func(b *gateway.Build) { b.Sink.Catalog = "" }, "`catalog` is empty"},
		"an undeclared":   {func(b *gateway.Build) { b.Sink.Catalog = "warehouse" }, `"warehouse", and `},
		"no namespace":    {func(b *gateway.Build) { b.Sink.Table = "events" }, "namespace.table"},
		"an empty name":   {func(b *gateway.Build) { b.Sink.Table = "bronze." }, "namespace.table"},
		"another sink's":  {func(b *gateway.Build) { b.Sink.Dataset = "analytics" }, "`dataset` is set"},
		"a dsn on a sink": {func(b *gateway.Build) { b.Sink.DSNFrom = "PG_DSN" }, "`dsn_from` is set"},
		"an auto_table":   {func(b *gateway.Build) { b.Target = &gateway.Target{Create: true} }, "does not create tables"},
		"an unset secret": {func(b *gateway.Build) {
			b.Catalogs["lake"] = gateway.Catalog{Type: gateway.CatalogSQL, DSNFrom: "LAKE_NOT_SET"}
		}, "LAKE_NOT_SET"},
		"an unset io secret": {func(b *gateway.Build) {
			b.Catalogs["lake"] = gateway.Catalog{Type: gateway.CatalogSQL, DSNFrom: "LAKE_TEST_DSN", IO: map[string]string{"s3.secret-access-key_from": "LAKE_NOT_SET"}}
		}, "catalogs.lake.io.s3.secret-access-key_from"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			b := build(block())
			c.edit(&b)
			_, err := New(b)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("New: %v; want an error containing %q", err, c.want)
			}
		})
	}
}

// LOCATE OPENS NOTHING: no catalog, no variable, so `describe` runs where
// the credentials are not.
func TestLocateNeedsNoCatalogAndNoEnvironment(t *testing.T) {
	got, err := Locate(block(), nil)
	if err != nil || got != "iceberg://lake/bronze/events" {
		t.Errorf("Locate = %q, %v; want iceberg://lake/bronze/events", got, err)
	}
	s := block()
	s.Table = "lake.raw.events"
	if got, _ := Locate(s, nil); got != "iceberg://lake/lake.raw/events" {
		t.Errorf("a dotted namespace: Locate = %q", got)
	}
}

// THE *_from FIELDS ARE READ FROM THE ENVIRONMENT, and an io key written
// with _from reaches the driver without it.
func TestTheCatalogComesFromTheBlockAndTheEnvironment(t *testing.T) {
	t.Setenv("LAKE_TEST_DSN", "postgres://catalog")
	t.Setenv("LAKE_TEST_S3_SECRET", "s3cr3t")
	got, err := catalogOf("lake", map[string]gateway.Catalog{"lake": {
		Type: gateway.CatalogSQL, DSNFrom: "LAKE_TEST_DSN", Warehouse: "s3://lake/wh",
		IO: map[string]string{"s3.region": "us-east-1", "s3.secret-access-key_from": "LAKE_TEST_S3_SECRET"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "lake" || got.Type != toice.SQL || got.DSN != "postgres://catalog" || got.Warehouse != "s3://lake/wh" {
		t.Errorf("catalog %+v", got)
	}
	if got.IO["s3.region"] != "us-east-1" || got.IO["s3.secret-access-key"] != "s3cr3t" || len(got.IO) != 2 {
		t.Errorf("io %v", got.IO)
	}
}

// A TABLE NOBODY CREATED STOPS THE STARTUP, naming the table, and is not
// created by the gateway.
func TestNewFailsWhenTheTableIsNotThere(t *testing.T) {
	t.Setenv("LAKE_TEST_DSN", "postgres://unused")
	lake(t)
	_, err := New(build(block()))
	if err == nil || !strings.Contains(err.Error(), "bronze.events") || !errors.Is(err, catalog.ErrNoSuchTable) {
		t.Errorf("New on a missing table: %v; want an error naming bronze.events and wrapping ErrNoSuchTable", err)
	}
}

// A BATCH LANDS UNDER ITS KEY, AND RECONCILE FINDS IT BY THAT KEY: the
// gateway asks after giving up on a commit, and "landed" keeps the batch
// out of the dead letter.
func TestWriteLandsUnderTheBatchKeyAndReconcileFindsIt(t *testing.T) {
	t.Setenv("LAKE_TEST_DSN", "postgres://unused")
	cat := lake(t)
	created(t, cat)
	sk, err := New(build(block()))
	if err != nil {
		t.Fatal(err)
	}
	if got := sk.Describe(); got != "iceberg:lake.bronze.events (append)" {
		t.Errorf("Describe = %q", got)
	}

	ctx := gateway.WithBatchKey(context.Background(), "2026-12-14T10:05:00Z/1")
	n, err := sk.Write(ctx, envelopes(3))
	if err != nil || n != 3 {
		t.Fatalf("Write = %d, %v; want 3, nil", n, err)
	}
	if _, err := sk.Write(context.Background(), envelopes(1)); err == nil {
		t.Error("a Write with no batch key was accepted")
	}

	rec := sk.(gateway.Reconciler)
	cause := errors.New("commit answer lost")
	for key, want := range map[string]bool{"2026-12-14T10:05:00Z/1": true, "2026-12-14T10:05:00Z/2": false} {
		got, err := rec.Reconcile(gateway.WithBatchKey(context.Background(), key), cause)
		if err != nil || got.Landed != want || got.Cause != cause {
			t.Errorf("Reconcile under %q = %+v, %v; want Landed %v with the cause", key, got, err, want)
		}
	}
}

// THE SINK MAINTAINS ITS TABLE FOR `gateway maintain`: six flushes, six
// files, compacted into one; a dry run says so and changes nothing; a held
// history is passed on and the line says expiry was skipped.
func TestMaintainCompactsAndPassesTheHoldOn(t *testing.T) {
	t.Setenv("LAKE_TEST_DSN", "postgres://unused")
	cat := lake(t)
	created(t, cat)
	sk, err := New(build(block()))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		ctx := gateway.WithBatchKey(context.Background(), fmt.Sprintf("2026-12-14T10:0%d:00Z/1", i))
		if _, err := sk.Write(ctx, envelopes(2)); err != nil {
			t.Fatal(err)
		}
	}
	m, ok := sk.(gateway.Maintainer)
	if !ok {
		t.Fatal("the iceberg sink is not a gateway.Maintainer")
	}
	ctx := context.Background()

	dry, err := m.Maintain(ctx, gateway.MaintainRequest{Stream: "events", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dry, "dry run, nothing changed: 6 files compacted into 1") {
		t.Errorf("dry run: %q", dry)
	}
	tbl := toice.Table{Catalog: toice.Catalog{Name: "lake", Conn: cat}, Namespace: "bronze", Name: "events"}
	if plan, err := tbl.Plan(ctx); err != nil || len(plan.Files) != 6 {
		t.Fatalf("after the dry run: %d files, %v; want the 6 untouched", len(plan.Files), err)
	}

	held := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	got, err := m.Maintain(ctx, gateway.MaintainRequest{Stream: "events", KeepHistorySince: held})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "6 files compacted into 1") || !strings.Contains(got, "skipped expiry: history is held since 2026-12-14T09:00:00Z") {
		t.Errorf("maintain: %q", got)
	}
	if plan, err := tbl.Plan(ctx); err != nil || len(plan.Files) != 1 {
		t.Errorf("after maintain: %d files, %v; want 1", len(plan.Files), err)
	}
}
