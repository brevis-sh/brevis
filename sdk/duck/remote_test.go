//go:build duckdb_arrow

package duck

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	iceio "github.com/apache/iceberg-go/io"
)

// httpfs is built for one DuckDB and one platform: when a duckdb-go bump
// moves the embedded DuckDB, the directory Options.ExtensionDirectory names
// has to move with it, and this fails first.
func TestTheEmbeddedDuckDBIsTheOneHttpfsIsNamedFor(t *testing.T) {
	s := open(t)
	got := first(t, s, "SELECT library_version, platform FROM pragma_version(), pragma_platform()")
	if want := []string{duckVersion, platform()}; !slices.Equal(got, want) {
		t.Errorf("DuckDB %v, want %v: move duckVersion and the httpfs the images ship", got, want)
	}
}

func TestAnS3KeyComesFromCatalogIO(t *testing.T) {
	for _, env := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Setenv(env, "")
	}
	keys := map[string]string{iceio.S3AccessKeyID: "AK", iceio.S3SecretAccessKey: "it's secret"}
	with := func(more map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range []map[string]string{keys, more} {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	for _, c := range []struct {
		name string
		io   map[string]string
		want []string
		not  []string
	}{
		{"AWS itself", keys,
			[]string{"KEY_ID 'AK'", "SECRET 'it''s secret'", "URL_STYLE 'vhost'", "SCOPE 's3://lake'"},
			[]string{"ENDPOINT", "REGION", "SESSION_TOKEN"}},
		{"an S3-compatible store", with(map[string]string{iceio.S3EndpointURL: "http://localhost:9000", iceio.S3Region: "us-east-1"}),
			[]string{"ENDPOINT 'localhost:9000'", "USE_SSL false", "URL_STYLE 'path'", "REGION 'us-east-1'"}, nil},
		{"one over TLS with virtual hosts", with(map[string]string{iceio.S3EndpointURL: "https://s3.example.com", iceio.S3ForceVirtualAddressing: "true"}),
			[]string{"ENDPOINT 's3.example.com'", "USE_SSL true", "URL_STYLE 'vhost'"}, nil},
		{"a session token", with(map[string]string{iceio.S3SessionToken: "TOK"}),
			[]string{"SESSION_TOKEN 'TOK'"}, nil},
	} {
		st, hidden, err := s3Secret(t.Context(), "s3_0", "lake", c.io)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if !strings.HasPrefix(st, "CREATE SECRET s3_0 (TYPE s3, ") {
			t.Errorf("%s: %s", c.name, st)
		}
		for _, w := range c.want {
			if !strings.Contains(st, w) {
				t.Errorf("%s: %s lacks %s", c.name, st, w)
			}
		}
		for _, n := range c.not {
			if strings.Contains(st, n) {
				t.Errorf("%s: %s has %s", c.name, st, n)
			}
		}
		if !slices.Contains(hidden, "it's secret") {
			t.Errorf("%s: the secret %q is not among those hidden from errors", c.name, hidden)
		}
	}
}

// What Catalog.IO leaves out comes from the AWS variables, as it does for
// iceberg-go, which wrote the files.
func TestAnS3KeyFallsBackToTheAWSVariables(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "ENVKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ENVSECRET")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "sa-east-1")
	st, _, err := s3Secret(t.Context(), "s3_0", "lake", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"KEY_ID 'ENVKEY'", "SECRET 'ENVSECRET'", "REGION 'sa-east-1'"} {
		if !strings.Contains(st, w) {
			t.Errorf("%s lacks %s", st, w)
		}
	}
}

// isolated leaves the AWS credential chain nothing but what the test gives
// it: no variables, no profile files, no web identity, no container or
// instance role to ask.
func isolated(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, env := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION",
		"AWS_DEFAULT_REGION", "AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI"} {
		t.Setenv(env, "")
	}
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	return dir
}

// WITHOUT A KEY, THE CHAIN: here a profile whose credential_process hands
// out a temporary credential, as a role assumed through a profile or IRSA
// does. DuckDB gets the key, the secret and the session token, and the
// profile's region.
func TestWithoutAKeyTheAWSCredentialChainIsAsked(t *testing.T) {
	dir := isolated(t)
	creds := `{"Version": 1, "AccessKeyId": "ASIATEMP", "SecretAccessKey": "tempsecret", "SessionToken": "TEMPTOKEN"}`
	config := "[profile lake]\nregion = eu-west-1\ncredential_process = printf '%s' '" + creds + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_PROFILE", "lake")
	st, hidden, err := s3Secret(t.Context(), "s3_0", "lake", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"KEY_ID 'ASIATEMP'", "SECRET 'tempsecret'", "SESSION_TOKEN 'TEMPTOKEN'", "REGION 'eu-west-1'"} {
		if !strings.Contains(st, w) {
			t.Errorf("%s lacks %s", st, w)
		}
	}
	if !slices.Contains(hidden, "TEMPTOKEN") {
		t.Errorf("hidden %v; the session token is a secret too", hidden)
	}
}

func TestNoS3KeyIsRefusedByName(t *testing.T) {
	isolated(t)
	_, _, err := s3Secret(t.Context(), "s3_0", "lake", map[string]string{iceio.S3EndpointURL: "http://localhost:9000"})
	if err == nil || !strings.Contains(err.Error(), iceio.S3AccessKeyID) || !strings.Contains(err.Error(), "AWS_ACCESS_KEY_ID") ||
		!strings.Contains(err.Error(), "role") {
		t.Errorf("no key: %v; want a refusal naming %s, AWS_ACCESS_KEY_ID and the roles", err, iceio.S3AccessKeyID)
	}

	t.Setenv("AWS_ACCESS_KEY_ID", "K")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "S")
	_, _, err = s3Secret(t.Context(), "s3_0", "lake", map[string]string{iceio.S3EndpointURL: "localhost:9000"})
	if err == nil || !strings.Contains(err.Error(), iceio.S3EndpointURL) {
		t.Errorf("an endpoint without a scheme: %v; want a refusal naming %s", err, iceio.S3EndpointURL)
	}
}

func TestAKeyInADuckDBErrorIsHidden(t *testing.T) {
	err := redact(errors.New(`Parser Error: syntax error at or near "AKIA123"`), []string{"AKIA123", "s3cr3t"})
	if strings.Contains(err.Error(), "AKIA123") || !strings.Contains(err.Error(), "***") {
		t.Errorf("redacted: %v", err)
	}
}
