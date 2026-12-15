package iceberg

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"brevis.sh/brevis/gateway"
	"brevis.sh/brevis/gateway/sink/files"
	"brevis.sh/brevis/sdk"
	toice "brevis.sh/brevis/sdk/iceberg"
	"github.com/apache/iceberg-go/catalog"
	iceio "github.com/apache/iceberg-go/io"
	_ "github.com/apache/iceberg-go/io/gocloud/s3" // the S3 backend; a gateway's main imports it, and here the test is the main
	"github.com/apache/iceberg-go/table"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// The integration test: the sink inside a real gateway, on the SQL catalog
// in Postgres with its files in S3, SKIPPED without its variables. CI's
// gateway integration step sets them and checks that it ran, because a skip
// prints green.
//
//	BREVIS_GATEWAY_TEST_PG_DSN=postgres://brevis:brevis@localhost:55432/brevis_it \
//	BREVIS_GATEWAY_TEST_S3_ENDPOINT=http://localhost:9000 \
//	AWS_REGION=us-east-1 AWS_ACCESS_KEY_ID=brevis AWS_SECRET_ACCESS_KEY=brevis-secret \
//	go test -race -run Integration ./... -count=1 -v

// A THOUSAND POSTS IN ONE FLUSH WINDOW ARE ONE SNAPSHOT, under the batch key
// the gateway gave the flush; the same key written again adds nothing, and
// Reconcile under it says the batch landed.
func TestIntegrationAThousandEventsAreOneSnapshotAndAReplayIsNone(t *testing.T) {
	owner, cfg := lakeIT(t, 50000)
	postAll(t, cfg, 1000)
	ctx := context.Background()

	snaps := snapshots(t, owner)
	if len(snaps) != 1 {
		t.Fatalf("%d snapshots after one flush window, want 1", len(snaps))
	}
	props := snaps[0].Summary.Properties
	if props["total-records"] != "1000" {
		t.Errorf("total-records = %q, want 1000", props["total-records"])
	}
	batchKey := props["brevis.batch-key"]
	if batchKey == "" {
		t.Fatalf("the snapshot carries no batch key: %v", props)
	}

	// The same batch again, as a dead-letter resend writes it: same key.
	st := cfg.Streams[0]
	sk, err := New(gateway.Build{Ctx: ctx, Sink: st.Sink, Flush: st.Buffer.Flush, Catalogs: cfg.Catalogs})
	if err != nil {
		t.Fatal(err)
	}
	keyed := gateway.WithBatchKey(ctx, batchKey)
	if _, err := sk.Write(keyed, []gateway.Envelope{{Provider: "web", Entity: "event", SourceKey: "e-0", RecordTS: "2026-12-14T10:00:00Z",
		Payload: map[string]any{"ingestion_id": "replayed", "event_id": "e-0", "occurred_at": "2026-12-14T10:00:00Z", "host": "edge-0"}}}); err != nil {
		t.Fatalf("the replay: %v", err)
	}
	if n := len(snapshots(t, owner)); n != 1 {
		t.Errorf("%d snapshots after a replay of the same key, want still 1", n)
	}
	rec, err := sk.(gateway.Reconciler).Reconcile(keyed, nil)
	if err != nil || !rec.Landed {
		t.Errorf("Reconcile under the flush's key = %+v, %v; want Landed", rec, err)
	}
}

func snapshots(t *testing.T, tbl toice.Table) []table.Snapshot {
	t.Helper()
	cat, err := tbl.Catalog.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got, err := cat.LoadTable(context.Background(), catalog.ToIdentifier(tbl.Namespace, tbl.Name))
	if err != nil {
		t.Fatal(err)
	}
	return got.Metadata().Snapshots()
}

func load(t *testing.T, yaml string) *gateway.Config {
	t.Helper()
	file := t.TempDir() + "/gateway.yaml"
	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := gateway.Load(file)
	if err != nil {
		t.Fatalf("loading the config: %v", err)
	}
	return cfg
}

// makeBucket creates the bucket: iceberg-go writes into one and never
// creates it.
func makeBucket(t *testing.T, endpoint, region, key, secret, bucket string) {
	t.Helper()
	ctx := context.Background()
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(key, secret, "")))
	if err != nil {
		t.Fatal(err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
	})
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("creating bucket %s at %s: %v", bucket, endpoint, err)
	}
}

func envOrSkip(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s is not set; see the comment at the top of integration_test.go", name)
	}
	return v
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// TEN FLUSHES ARE TEN FILES, AND THE SINK'S MAINTAIN MAKES THEM ONE, on S3
// and the SQL catalog: the 1,000 rows still there, by the read plan, and
// the defaults' orphan sweep listing the bucket without an error.
func TestIntegrationMaintainCompactsTenFlushesIntoOneFile(t *testing.T) {
	owner, cfg := lakeIT(t, 100)
	postAll(t, cfg, 1000)
	ctx := context.Background()

	before, err := owner.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Files) != 10 {
		t.Fatalf("%d files after ten flushes of 100, want 10", len(before.Files))
	}
	st := cfg.Streams[0]
	sk, err := New(gateway.Build{Ctx: ctx, Sink: st.Sink, Flush: st.Buffer.Flush, Catalogs: cfg.Catalogs})
	if err != nil {
		t.Fatal(err)
	}
	report, err := sk.(gateway.Maintainer).Maintain(ctx, gateway.MaintainRequest{Stream: st.Name})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(report, "10 files compacted into 1,") {
		t.Errorf("report %q", report)
	}
	after, err := owner.Plan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rows int64
	for _, f := range after.Files {
		rows += f.Records
	}
	if len(after.Files) != 1 || rows != 1000 {
		t.Errorf("after maintain: %d files, %d rows; want 1 file of 1000", len(after.Files), rows)
	}
}

// lakeIT is the integration's table, made by its owner with the SDK in a SQL
// catalog on Postgres with its files in S3, and a gateway config whose one
// stream lands in it, flushing every `records` events.
func lakeIT(t *testing.T, records int) (toice.Table, *gateway.Config) {
	t.Helper()
	dsn := envOrSkip(t, "BREVIS_GATEWAY_TEST_PG_DSN")
	endpoint := envOrSkip(t, "BREVIS_GATEWAY_TEST_S3_ENDPOINT")
	region, key, secret := envOr("AWS_REGION", "us-east-1"), envOr("AWS_ACCESS_KEY_ID", "brevis"), envOr("AWS_SECRET_ACCESS_KEY", "brevis-secret")
	bucket := fmt.Sprintf("gw-iceberg-%d", time.Now().UnixNano())
	makeBucket(t, endpoint, region, key, secret, bucket)
	// The SQL catalog's name is the catalog_name its rows carry in Postgres:
	// one per run, so a run never meets another's tables.
	name := fmt.Sprintf("gw_%d", time.Now().UnixNano())
	t.Setenv("BREVIS_ENV", "local") // no listen.auth: the test is the only client
	t.Setenv("LAKE_IT_DSN", dsn)
	t.Setenv("LAKE_IT_S3_KEY", key)
	t.Setenv("LAKE_IT_S3_SECRET", secret)
	ctx := context.Background()

	// The table, made by its owner with the SDK: the same catalog the gateway
	// will open, field for field, because one name is one catalog per process.
	yes := true
	owner := toice.Table{Namespace: "bronze", Name: "events", CreateTable: &yes, Catalog: toice.Catalog{
		Name: name, Type: toice.SQL, DSN: dsn, Warehouse: "s3://" + bucket + "/warehouse",
		IO: map[string]string{
			iceio.S3EndpointURL: endpoint, iceio.S3Region: region, iceio.S3ForceVirtualAddressing: "false",
			iceio.S3AccessKeyID: key, iceio.S3SecretAccessKey: secret,
		},
	}}
	// ingestion_id is the column every gateway-fed table has: the gateway
	// stamps it on each event, and a table without it refuses the batch.
	schema := sdk.Schema{
		{Name: "ingestion_id", Type: sdk.TypeString, Required: true},
		{Name: "event_id", Type: sdk.TypeString, Required: true},
		{Name: "occurred_at", Type: sdk.TypeString, Required: true},
		{Name: "host", Type: sdk.TypeString},
	}
	if _, err := owner.Write(ctx, nil, sdk.WriteOptions{Columns: schema.Names(), Schema: schema}); err != nil {
		t.Fatal(err)
	}

	cfg := load(t, fmt.Sprintf(`
name: iceberg_gateway
listen:
  addr: :0
catalogs:
  %[1]s:
    type: sql
    dsn_from: LAKE_IT_DSN
    warehouse: s3://%[2]s/warehouse
    io:
      s3.endpoint: %[3]s
      s3.region: %[4]s
      s3.force-virtual-addressing: "false"
      s3.access-key-id_from: LAKE_IT_S3_KEY
      s3.secret-access-key_from: LAKE_IT_S3_SECRET
streams:
  - name: events
    path: /v1/events
    format: json
    identity: {provider: web, entity: event, source_key: event_id, record_ts: occurred_at}
    buffer:
      flush: {records: %[6]d, every: 1m}
    retry: {attempts: 1}
    sink: {type: iceberg, catalog: %[1]s, table: bronze.events, write: append}
    dead_letter: {type: files, path: %[5]s}
`, name, bucket, endpoint, region, t.TempDir(), records))
	return owner, cfg
}

// postAll serves cfg, POSTs n events and closes the gateway, which flushes
// what the window had not.
func postAll(t *testing.T, cfg *gateway.Config, n int) {
	t.Helper()
	sinks := gateway.NewSinks()
	sinks.MustRegister(Sink, New)
	sinks.MustRegisterLocator(Sink, Locate)
	sinks.MustRegister(files.Sink, files.New)
	srv, err := gateway.New(cfg, nil, gateway.WithSinks(sinks))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	for i := range n {
		body := fmt.Sprintf(`{"event_id":"e-%d","occurred_at":"2026-12-14T10:00:00Z","host":"edge-%d"}`, i, i%3)
		resp, err := http.Post(ts.URL+"/v1/events", "application/json", strings.NewReader(body)) //nolint:noctx // a test against httptest
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("POST %d: %s", i, resp.Status)
		}
	}
	ts.Close()
	if err := srv.Close(context.Background()); err != nil { // the flush the window would have made
		t.Fatal(err)
	}
}
