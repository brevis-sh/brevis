package gateway_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"brevis.sh/brevis/gateway"
)

var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/manifest.streams.golden.json")

// The example a gateway is configured from describes exactly as it did before
// the catalogs block existed.
//
// The manifest is what the console shows and what the engine stores, so a
// field that appears on a stream that never wrote it changes every gateway
// already deployed, without a line of its YAML changing. The golden was
// written by the release before `catalogs:` and is compared byte for byte.
func TestYesterdaysExampleDescribesTheSame(t *testing.T) {
	t.Setenv("BREVIS_ENV", gateway.EnvLocal)
	// The orders sink names its destination from the database in the DSN.
	t.Setenv("BREVIS_ORDERS_DSN", "postgres://loader:secret@db.internal:5432/shop")
	cfg, err := gateway.Load(filepath.Join("example", "gateway.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := gateway.Describe(cfg, locators(), "", time.Unix(0, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(m.Streams, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "manifest.streams.golden.json")
	if *updateGolden {
		if err := os.WriteFile(golden, append(got, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(append(got, '\n'), want) {
		t.Errorf("example/gateway.yaml describes differently than the golden; "+
			"a field nobody wrote reached the manifest. Got:\n%s", got)
	}
}
