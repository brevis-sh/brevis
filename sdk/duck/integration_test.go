//go:build duckdb_arrow

package duck

// The integration tests read a lake on S3 through httpfs. They need:
//
//	BREVIS_DUCK_TEST_S3_ENDPOINT   an S3 endpoint, http://localhost:9000
//	BREVIS_DUCK_TEST_EXTENSIONS    a directory with httpfs for this DuckDB, as
//	                               Options.ExtensionDirectory documents
//
// and the AWS variables for the key, brevis/brevis-secret on the test S3.
// Without the endpoint they skip.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	iceio "github.com/apache/iceberg-go/io"
	_ "github.com/apache/iceberg-go/io/gocloud/s3" // the S3 backend, a consumer's blank import -- here the tests are the consumer
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	_ "modernc.org/sqlite" // the "sqlite" driver the SQLite catalog opens

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/iceberg"
)

// s3Lake is a lake whose files are on the test S3, its catalog a SQLite
// file: the Catalog.IO it is written with is the one DuckDB reads with.
func s3Lake(t *testing.T) (*lake, string) {
	t.Helper()
	endpoint := os.Getenv("BREVIS_DUCK_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("BREVIS_DUCK_TEST_S3_ENDPOINT is not set; see the comment at the top of integration_test.go")
	}
	extensions := os.Getenv("BREVIS_DUCK_TEST_EXTENSIONS")
	if extensions == "" {
		t.Fatal("BREVIS_DUCK_TEST_S3_ENDPOINT is set and BREVIS_DUCK_TEST_EXTENSIONS is not: S3 is read through httpfs")
	}
	key, secret, region := envOr("AWS_ACCESS_KEY_ID", "brevis"), envOr("AWS_SECRET_ACCESS_KEY", "brevis-secret"), envOr("AWS_REGION", "us-east-1")
	bucket := envOr("BREVIS_DUCK_TEST_S3_BUCKET", "duck")

	cfg, err := awsconfig.LoadDefaultConfig(t.Context(), awsconfig.WithRegion(region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(key, secret, "")))
	if err != nil {
		t.Fatal(err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
	})
	_, err = client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	if err != nil && !strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") && !strings.Contains(err.Error(), "BucketAlreadyExists") {
		t.Fatalf("creating bucket %s at %s: %v", bucket, endpoint, err)
	}

	name := fmt.Sprintf("duck-%d", time.Now().UnixNano())
	c := iceberg.Catalog{
		Name:      name,
		Type:      iceberg.SQLite,
		DSN:       "file:" + filepath.Join(t.TempDir(), "catalog.db"),
		Warehouse: "s3://" + bucket + "/" + name,
		IO: map[string]string{
			iceio.S3EndpointURL:            endpoint,
			iceio.S3Region:                 region,
			iceio.S3AccessKeyID:            key,
			iceio.S3SecretAccessKey:        secret,
			iceio.S3ForceVirtualAddressing: "false",
		},
	}
	conn, err := c.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.CreateNamespace(t.Context(), catalog.ToIdentifier("bronze"), nil); err != nil {
		t.Fatal(err)
	}
	c.Conn = conn
	return &lake{t: t, cat: c}, extensions
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// A TABLE ON S3 READS AS EXACTLY AS ONE ON DISK, with the key from its
// Catalog.IO and httpfs from Options.ExtensionDirectory; without that
// directory it is refused by the field's name, before DuckDB opens.
func TestIntegrationATableOnS3ReadsExactly(t *testing.T) {
	l, extensions := s3Lake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 5_000)
	l.add("orders", 5_000, 5_000)
	source := Source{Name: "bronze.orders", Table: src}

	_, err := Open(t.Context(), Options{}, source)
	if err == nil || !strings.Contains(err.Error(), "Options.ExtensionDirectory") || !strings.Contains(err.Error(), "httpfs.duckdb_extension") {
		t.Errorf("Open without an extension directory: %v; want a refusal naming Options.ExtensionDirectory and httpfs", err)
	}

	s, err := Open(t.Context(), Options{ExtensionDirectory: extensions}, source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	got := first(t, s, "SELECT count(*), sum(quantity)::BIGINT FROM bronze.orders WHERE quantity >= 90")
	// quantity is k % 100 for k < 10,000: a hundred rows of each of 90..99.
	if want := []string{"1000", "94500"}; !slices.Equal(got, want) {
		t.Errorf("count and sum = %v, want %v", got, want)
	}
	if got := first(t, s, "SELECT current_setting('autoinstall_known_extensions'), current_setting('allow_unsigned_extensions')"); !slices.Equal(got, []string{"false", "false"}) {
		t.Errorf("autoinstall and unsigned extensions %v; nothing is installed behind a query, and httpfs loads only signed", got)
	}
}

// A WRONG DIRECTORY IS NAMED, with where httpfs has to be.
func TestIntegrationAnExtensionDirectoryWithoutHttpfsIsNamed(t *testing.T) {
	l, _ := s3Lake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 10)
	empty := t.TempDir()
	_, err := Open(context.Background(), Options{ExtensionDirectory: empty}, Source{Name: "orders", Table: src})
	if err == nil || !strings.Contains(err.Error(), filepath.Join(empty, duckVersion, platform(), "httpfs.duckdb_extension")) {
		t.Errorf("Open with an empty extension directory: %v; want the path httpfs is looked for at", err)
	}
}

// A MODEL RUNS ON S3 END TO END: a session reads a source on S3, lands an
// aggregate into a new table on S3, replaces one key of it with a BatchKey,
// and a second session reads the result back through httpfs.
func TestIntegrationALandOnS3ReadsBack(t *testing.T) {
	l, extensions := s3Lake(t)
	src := l.create("orders", orders)
	l.add("orders", 0, 7_000)
	opt := Options{ExtensionDirectory: extensions}

	s, err := Open(t.Context(), opt, Source{Name: "bronze.orders", Table: src})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	into := iceberg.Table{Catalog: l.cat, Namespace: "bronze", Name: "by_sku", CreateTable: yes()}
	const agg = "SELECT sku, count(*) AS n, sum(quantity) AS quantity FROM bronze.orders GROUP BY sku"
	res, err := s.Land(t.Context(), agg, into, nil, sdk.WriteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.RowsLoaded != 7 || !res.TableCreated {
		t.Errorf("RowsLoaded %d, TableCreated %v; want 7 rows in a new table", res.RowsLoaded, res.TableCreated)
	}

	fresh := "SELECT 'W-0' AS sku, 0::BIGINT AS n, 0::BIGINT AS quantity"
	filter := ice.EqualTo(ice.Reference("sku"), "W-0")
	if _, err := s.Land(t.Context(), fresh, into, filter, sdk.WriteOptions{BatchKey: "by_sku/W-0"}); err != nil {
		t.Fatal(err)
	}
	if res, err := s.Land(t.Context(), fresh, into, filter, sdk.WriteOptions{BatchKey: "by_sku/W-0"}); err != nil || res.Strategy != "already-committed" {
		t.Errorf("the replay: %+v, %v; want already-committed", res, err)
	}

	r, err := Open(t.Context(), opt, Source{Name: "gold.by_sku", Table: into})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	// sku W-k holds the ids k, k+7, ...: a thousand each, and W-0 was replaced.
	got := first(t, r, "SELECT count(*), sum(n)::BIGINT, count(*) FILTER (WHERE sku = 'W-0' AND n = 0) FROM gold.by_sku")
	if want := []string{"7", "6000", "1"}; !slices.Equal(got, want) {
		t.Errorf("rows, sum(n) and the replaced key = %v, want %v", got, want)
	}
}
