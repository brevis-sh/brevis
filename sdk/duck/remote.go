//go:build duckdb_arrow

package duck

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"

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
// scheme, an S3 or a GCS path as it is.
func pathOf(table, path string) (string, error) {
	if p, ok := strings.CutPrefix(path, "file://"); ok {
		return p, nil
	}
	if strings.HasPrefix(path, "s3://") || strings.HasPrefix(path, "s3a://") || onGCSPath(path) {
		return path, nil
	}
	if strings.Contains(path, "://") {
		return "", fmt.Errorf("duck: %s has %s; this reads local files, S3 and GCS", table, path)
	}
	return path, nil
}

// onGCSPath says a path is on GCS, in either of the schemes DuckDB reads it by.
func onGCSPath(path string) bool {
	return strings.HasPrefix(path, "gs://") || strings.HasPrefix(path, "gcs://")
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
// WITHOUT A KEY IN IO, THE AWS CREDENTIAL CHAIN, as iceberg-go: the
// variables, a shared profile (an IAM user's, or one that assumes a role),
// a web identity (IRSA), the container's or the instance's role. Go resolves
// it and hands DuckDB the credential it got, temporary ones with their
// session token: DuckDB would only walk the chain through its aws
// extension, which this package does not load. A temporary credential
// lasts an hour or more, and a session is opened per build or request.
func s3Secret(ctx context.Context, name, bucket string, io map[string]string) (statement string, secrets []string, err error) {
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
	key, secret, token := io[iceio.S3AccessKeyID], "", ""
	region := get(iceio.S3Region, "AWS_REGION", "AWS_DEFAULT_REGION")
	if key != "" {
		secret = get(iceio.S3SecretAccessKey, "AWS_SECRET_ACCESS_KEY")
		token = get(iceio.S3SessionToken, "AWS_SESSION_TOKEN")
	} else if key, secret, token, region, err = fromChain(ctx, region); err != nil {
		return "", nil, fmt.Errorf("duck: reading s3://%s needs a credential: Catalog.IO has no %s, and the AWS credential "+
			"chain found none (AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, a shared profile, a web identity, "+
			"the container's or the instance's role): %w", bucket, iceio.S3AccessKeyID, err)
	}
	if key == "" || secret == "" {
		return "", nil, fmt.Errorf("duck: reading s3://%s needs a key: Catalog.IO has %s and no %s, and AWS_SECRET_ACCESS_KEY "+
			"is not set", bucket, iceio.S3AccessKeyID, iceio.S3SecretAccessKey)
	}
	parts := []string{"TYPE s3", "KEY_ID " + literal(key), "SECRET " + literal(secret)}
	secrets = []string{key, secret}
	if token != "" {
		parts = append(parts, "SESSION_TOKEN "+literal(token))
		secrets = append(secrets, token)
	}
	if region != "" {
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

// fromChain is the credential the AWS chain resolves, and its region when
// region is empty. Bounded: off EC2, the instance metadata step waits for
// an endpoint that is not there.
func fromChain(ctx context.Context, region string) (key, secret, token, outRegion string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return "", "", "", "", err
	}
	if cfg.Credentials == nil {
		return "", "", "", "", fmt.Errorf("no credential provider")
	}
	c, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return "", "", "", "", err
	}
	if region == "" {
		region = cfg.Region
	}
	return c.AccessKeyID, c.SecretAccessKey, c.SessionToken, region, nil
}

// gcsSecret is the DuckDB secret that reads every GCS bucket with opt's HMAC
// key; source is the first source on GCS, named when there is no key.
func gcsSecret(opt Options, source string) (statement string, secrets []string, err error) {
	if opt.GCSKeyID == "" || opt.GCSSecret == "" {
		return "", nil, fmt.Errorf("duck: Source %q is on GCS, which DuckDB reads with an HMAC key: set Options.GCSKeyID and "+
			"Options.GCSSecret to one made for a service account that reads the bucket", source)
	}
	return "CREATE SECRET gcs (TYPE gcs, KEY_ID " + literal(opt.GCSKeyID) + ", SECRET " + literal(opt.GCSSecret) + ")",
		[]string{opt.GCSKeyID, opt.GCSSecret}, nil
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
