package main

// The integration test builds a project on a lake whose files are on S3. It
// needs what sdk/duck's need:
//
//	BREVIS_DUCK_TEST_S3_ENDPOINT   an S3 endpoint, http://localhost:9000
//	BREVIS_DUCK_TEST_EXTENSIONS    a directory with httpfs for this DuckDB
//
// and the AWS variables for the key, brevis/brevis-secret on the test S3.
// Without the endpoint it skips.

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/duck"
	"brevis.sh/brevis/sdk/iceberg"
	"brevis.sh/brevis/sql/lake"
)

// A BUILD ON S3, declared the way a deployment declares it: the keys by the
// names of the variables holding them, httpfs from `extensions:`. The gold
// model reads what the silver one landed, so DuckDB read S3, not only wrote.
func TestIntegrationABuildOnS3(t *testing.T) {
	endpoint := os.Getenv("BREVIS_DUCK_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("BREVIS_DUCK_TEST_S3_ENDPOINT is not set; see the comment at the top of integration_test.go")
	}
	extensions := os.Getenv("BREVIS_DUCK_TEST_EXTENSIONS")
	if extensions == "" {
		t.Fatal("BREVIS_DUCK_TEST_S3_ENDPOINT is set and BREVIS_DUCK_TEST_EXTENSIONS is not: S3 is read through httpfs")
	}
	for k, v := range map[string]string{"AWS_ACCESS_KEY_ID": "brevis", "AWS_SECRET_ACCESS_KEY": "brevis-secret", "AWS_REGION": "us-east-1"} {
		if os.Getenv(k) == "" {
			t.Setenv(k, v)
		}
	}
	const bucket = "lake-query"
	cfg, err := awsconfig.LoadDefaultConfig(t.Context(), awsconfig.WithRegion(os.Getenv("AWS_REGION")),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY"), "")))
	if err != nil {
		t.Fatal(err)
	}
	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.BaseEndpoint = aws.String(endpoint); o.UsePathStyle = true })
	_, err = client.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	if err != nil && !strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") && !strings.Contains(err.Error(), "BucketAlreadyExists") {
		t.Fatalf("creating bucket %s at %s: %v", bucket, endpoint, err)
	}

	root := t.TempDir()
	t.Setenv("LAKE_DSN", "file:"+filepath.Join(root, "catalog.db"))
	write(t, filepath.Join(root, "brevis.yaml"), fmt.Sprintf(`connections:
  - name: lake
    dialect: lake
    extensions: %s
    catalog:
      type: sqlite
      dsn_from: LAKE_DSN
      warehouse: s3://%s/run-%d
      io:
        s3.endpoint: %s
        s3.region: us-east-1
        s3.force-virtual-addressing: "false"
        s3.access-key-id_from: AWS_ACCESS_KEY_ID
        s3.secret-access-key_from: AWS_SECRET_ACCESS_KEY
`, extensions, bucket, time.Now().UnixNano(), endpoint))
	write(t, filepath.Join(root, "models/silver/by_sku.sql"), "/* brevis\nmaterialized: table\n*/\n"+
		"SELECT sku, count(*) AS n FROM bronze.orders GROUP BY sku\n")
	write(t, filepath.Join(root, "models/gold/skus.sql"), "/* brevis\nmaterialized: table\n*/\n"+
		"SELECT count(*) AS skus, sum(n) AS orders FROM silver.by_sku\n")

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
	_, err = s.Land(t.Context(), "SELECT 'W-' || (i % 7)::VARCHAR AS sku FROM range(7000) t(i)", orders, nil, sdk.WriteOptions{})
	_ = s.Close()
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := run([]string{"build", "--project", root, "--connection", "lake"}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{
		`"target":"iceberg://lake/silver/by_sku","rows":7}`,
		`"target":"iceberg://lake/gold/skus","rows":1}`,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output has no %s:\n%s", want, out.String())
		}
	}

	r, err := duck.Open(t.Context(), duck.Options{ExtensionDirectory: extensions},
		duck.Source{Name: "gold.skus", Table: iceberg.Table{Catalog: c.Catalog, Namespace: "gold", Name: "skus"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	rdr, err := r.Query(t.Context(), "SELECT skus || '/' || orders FROM gold.skus")
	if err != nil {
		t.Fatal(err)
	}
	defer rdr.Release()
	if !rdr.Next() || rdr.RecordBatch().Column(0).ValueStr(0) != "7/7000" {
		t.Errorf("gold.skus does not read 7/7000 back from S3")
	}
}
