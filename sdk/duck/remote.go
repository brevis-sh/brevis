//go:build duckdb_arrow

package duck

import (
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strings"

	iceio "github.com/apache/iceberg-go/io"
)

// duckVersion is the DuckDB that duckdb-go v2.20001.0 embeds. httpfs is built
// for one DuckDB version and one platform, and a test fails when a duckdb-go
// bump makes this line wrong.
const duckVersion = "v2.0.1"

// platform is DuckDB's name for the machine: linux_amd64, osx_arm64.
func platform() string {
	goos := runtime.GOOS
	if goos == "darwin" {
		goos = "osx"
	}
	return goos + "_" + runtime.GOARCH
}

// httpfsAt says where httpfs has to be, and where it comes from.
func httpfsAt(dir string) string {
	return fmt.Sprintf("%s/%s/%s/httpfs.duckdb_extension (from http://extensions.duckdb.org/%s/%s/httpfs.duckdb_extension.gz, unzipped)",
		dir, duckVersion, platform(), duckVersion, platform())
}

// pathOf is a data file's path as DuckDB reads it: a local path without its
// scheme, an S3 path as it is. GCS is refused: DuckDB's httpfs signs GCS with
// an HMAC key, and iceberg-go's Catalog.IO carries a service account, so
// there is no key to give it.
func pathOf(table, path string) (string, error) {
	if p, ok := strings.CutPrefix(path, "file://"); ok {
		return p, nil
	}
	if strings.HasPrefix(path, "s3://") || strings.HasPrefix(path, "s3a://") {
		return path, nil
	}
	if strings.HasPrefix(path, "gs://") || strings.HasPrefix(path, "gcs://") {
		return "", fmt.Errorf("duck: %s has %s; GCS is not read yet: DuckDB's httpfs signs GCS with an HMAC key, "+
			"and Catalog.IO carries a service account", table, path)
	}
	if strings.Contains(path, "://") {
		return "", fmt.Errorf("duck: %s has %s; this reads local files and S3", table, path)
	}
	return path, nil
}

// bucketOf is the bucket of an S3 path, "" for any other.
func bucketOf(path string) string {
	u, err := url.Parse(path)
	if err != nil || (u.Scheme != "s3" && u.Scheme != "s3a") {
		return ""
	}
	return u.Host
}

// s3Secret is the DuckDB secret that reads bucket with the catalog's S3
// configuration: its Catalog.IO, in iceberg-go's own keys, and the AWS
// variables for what IO leaves out, as iceberg-go itself falls back to them.
//
// Keys only. iceberg-go also takes an instance role or a web identity
// through the AWS credential chain; DuckDB does that only through its aws
// extension, which this package does not load.
func s3Secret(name, bucket string, io map[string]string) (statement string, secrets []string, err error) {
	get := func(key string, env ...string) string {
		if v := io[key]; v != "" {
			return v
		}
		for _, e := range env {
			if v := os.Getenv(e); v != "" {
				return v
			}
		}
		return ""
	}
	key := get(iceio.S3AccessKeyID, "AWS_ACCESS_KEY_ID")
	secret := get(iceio.S3SecretAccessKey, "AWS_SECRET_ACCESS_KEY")
	if key == "" || secret == "" {
		return "", nil, fmt.Errorf("duck: reading s3://%s needs a key: Catalog.IO has no %s and %s, and AWS_ACCESS_KEY_ID "+
			"and AWS_SECRET_ACCESS_KEY are not set; an instance role is not read by DuckDB's httpfs",
			bucket, iceio.S3AccessKeyID, iceio.S3SecretAccessKey)
	}
	parts := []string{"TYPE s3", "KEY_ID " + literal(key), "SECRET " + literal(secret)}
	secrets = []string{key, secret}
	if token := get(iceio.S3SessionToken, "AWS_SESSION_TOKEN"); token != "" {
		parts = append(parts, "SESSION_TOKEN "+literal(token))
		secrets = append(secrets, token)
	}
	if region := get(iceio.S3Region, "AWS_REGION", "AWS_DEFAULT_REGION"); region != "" {
		parts = append(parts, "REGION "+literal(region))
	}

	// With an endpoint, an S3-compatible store: path-style unless IO forces
	// virtual hosts. Without one, AWS, whose default is virtual hosts.
	style := "vhost"
	if endpoint := io[iceio.S3EndpointURL]; endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || u.Host == "" {
			return "", nil, fmt.Errorf("duck: Catalog.IO %s is %q, want scheme://host[:port]", iceio.S3EndpointURL, endpoint)
		}
		parts = append(parts, "ENDPOINT "+literal(u.Host), fmt.Sprintf("USE_SSL %t", u.Scheme == "https"))
		if io[iceio.S3ForceVirtualAddressing] != "true" {
			style = "path"
		}
	}
	parts = append(parts, "URL_STYLE "+literal(style), "SCOPE "+literal("s3://"+bucket))
	return "CREATE SECRET " + name + " (" + strings.Join(parts, ", ") + ")", secrets, nil
}

// redact takes the secrets out of an error DuckDB returned for a statement
// that held them: a parser error quotes the statement.
func redact(err error, secrets []string) error {
	msg := err.Error()
	for _, s := range secrets {
		msg = strings.ReplaceAll(msg, s, "***")
	}
	return fmt.Errorf("%s", msg)
}
