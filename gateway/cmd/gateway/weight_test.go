package main

import (
	osexec "os/exec"
	"strings"
	"testing"
)

// The full build carries every driver, which is what makes it the one that
// "just works" -- and the largest image. The slim build's half, that it
// links none of this, is in the library: gateway/weight_test.go.
func TestTheFullBuildCarriesEverything(t *testing.T) {
	out, err := osexec.Command("go", "list", "-deps", ".").Output() //nolint:gosec // a literal
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	deps := strings.Split(strings.TrimSpace(string(out)), "\n")
	for _, required := range []string{
		"github.com/jackc/pgx/v5",
		"github.com/go-sql-driver/mysql",
		"cloud.google.com/go/pubsub",
		"cloud.google.com/go/bigquery",
		"cloud.google.com/go/storage",
		"github.com/aws/aws-sdk-go-v2/service/s3",
		"github.com/redis/go-redis/v9",
		"github.com/bradfitz/gomemcache/memcache",
		"brevis.sh/brevis/gateway/sink/iceberg",
		"github.com/apache/iceberg-go/io/gocloud/s3",
		"github.com/apache/iceberg-go/io/gocloud/gcs",
	} {
		found := false
		for _, d := range deps {
			found = found || strings.HasPrefix(d, required)
		}
		if !found {
			t.Errorf("the published image does not link %s, so a config naming "+
				"its sink would be refused by an image that claims to carry it",
				required)
		}
	}
}
