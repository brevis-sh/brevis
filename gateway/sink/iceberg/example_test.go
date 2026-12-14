package iceberg

import (
	"testing"
	"time"

	"brevis.sh/brevis/gateway"
	"brevis.sh/brevis/gateway/sink/files"
)

// THE EXAMPLE LOADS AND DESCRIBES, with no catalog and no variable set: the
// manifest a deploy pipeline publishes names the table and the catalog, and
// carries the notes marked `#:`.
func TestTheExampleDescribesTheTableWithoutTheCatalog(t *testing.T) {
	t.Setenv("BREVIS_ENV", "local") // the example declares no listen.auth
	cfg, err := gateway.Load("example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	sinks := gateway.NewSinks()
	sinks.MustRegisterLocator(Sink, Locate)
	sinks.MustRegisterLocator(files.Sink, files.Locate)
	m, err := gateway.Describe(cfg, sinks, "", time.Unix(0, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Streams) != 1 {
		t.Fatalf("%d streams, want 1", len(m.Streams))
	}
	st := m.Streams[0]

	var target string
	for _, d := range st.Destinations {
		if d.Role == "sink" && d.Target != nil {
			target = *d.Target
		}
	}
	if target != "iceberg://lake/bronze/events" {
		t.Errorf("the sink's target is %q, want iceberg://lake/bronze/events (destinations: %+v)", target, st.Destinations)
	}

	fields := map[string]any{}
	for _, f := range st.Fields {
		fields[f.Path] = f.Value
	}
	for path, want := range map[string]any{"sink.type": "iceberg", "sink.catalog": "lake", "sink.table": "bronze.events", "sink.write": "append"} {
		if fields[path] != want {
			t.Errorf("field %s = %v, want %v", path, fields[path], want)
		}
	}
	if st.Notes["sink.table"] == "" || st.Notes["buffer.flush"] == "" {
		t.Errorf("the #: notes did not reach the manifest: %v", st.Notes)
	}
}
