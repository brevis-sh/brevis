package gateway

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "brevis.sh/brevis/sdk"
)

// upkeep is a sink that is a Maintainer: it remembers what it was asked and
// answers with fail when that is set.
type upkeep struct {
	mu   sync.Mutex
	asks []MaintainRequest
	fail error
}

func (*upkeep) Describe() string                                     { return "iceberg:lake.bronze.events" }
func (*upkeep) Write(context.Context, []sdk.Envelope) (int64, error) { return 0, nil }
func (u *upkeep) Maintain(_ context.Context, req MaintainRequest) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.asks = append(u.asks, req)
	if u.fail != nil {
		return "", u.fail
	}
	return "compacted 200 files into 1", nil
}

// plain is a sink with no upkeep.
type plain struct{}

func (plain) Describe() string                                     { return "postgres:public.events" }
func (plain) Write(context.Context, []sdk.Envelope) (int64, error) { return 0, nil }

func maintainWith(t *testing.T, cfg *Config, sinks map[string]Sinker, stream string, dryRun bool) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := maintain(context.Background(), cfg, options{sinks: sinks}, stream, dryRun, &out)
	return out.String(), err
}

// EVERY STREAM WHOSE SINK IS A MAINTAINER IS ASKED ONCE, AND ONLY THOSE: one
// line each, the others skipped; --stream narrows it to one, and --dry-run
// reaches the sink.
func TestMaintainAsksEachMaintainerOnce(t *testing.T) {
	cfg := dlConfig(t.TempDir(), "clicks", "orders", "audit")
	clicks, orders := &upkeep{}, &upkeep{}
	sinks := map[string]Sinker{"clicks": clicks, "orders": orders, "audit": plain{}}

	out, err := maintainWith(t, cfg, sinks, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(clicks.asks) != 1 || len(orders.asks) != 1 {
		t.Fatalf("asked clicks %d and orders %d times, want once each", len(clicks.asks), len(orders.asks))
	}
	if clicks.asks[0].Stream != "clicks" || clicks.asks[0].DryRun {
		t.Errorf("clicks was asked %+v", clicks.asks[0])
	}
	if !strings.Contains(out, "clicks: iceberg:lake.bronze.events: compacted 200 files into 1") || strings.Contains(out, "audit") {
		t.Errorf("output:\n%s\nwant one line per maintained stream and none for audit", out)
	}

	if _, err := maintainWith(t, cfg, sinks, "orders", true); err != nil {
		t.Fatal(err)
	}
	if len(clicks.asks) != 1 || len(orders.asks) != 2 || !orders.asks[1].DryRun {
		t.Errorf("--stream orders --dry-run asked clicks %d times and orders %+v", len(clicks.asks), orders.asks)
	}
	if _, err := maintainWith(t, cfg, sinks, "nope", false); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("an unknown --stream gave %v; want an error naming it", err)
	}
}

// A CONFIG WITH NO MAINTAINER HAS NOTHING TO DO, AND THAT IS NOT AN ERROR:
// the slim build, or a gateway with no Iceberg stream.
func TestMaintainWithNoMaintainerSaysSo(t *testing.T) {
	cfg := dlConfig(t.TempDir(), "audit")
	out, err := maintainWith(t, cfg, map[string]Sinker{"audit": plain{}}, "", false)
	if err != nil || strings.TrimSpace(out) != "nothing to maintain" {
		t.Errorf("output %q, error %v; want \"nothing to maintain\" and no error", out, err)
	}
}

// ONE STREAM FAILING DOES NOT STOP THE OTHERS, AND MAKES THE EXIT NON-ZERO.
func TestMaintainGoesOnPastAFailureAndReportsIt(t *testing.T) {
	cfg := dlConfig(t.TempDir(), "clicks", "orders")
	clicks, orders := &upkeep{fail: errors.New("catalog unreachable")}, &upkeep{}
	out, err := maintainWith(t, cfg, map[string]Sinker{"clicks": clicks, "orders": orders}, "", false)
	if err == nil || !strings.Contains(err.Error(), "clicks") || !strings.Contains(err.Error(), "catalog unreachable") {
		t.Errorf("error %v; want one naming clicks and its cause", err)
	}
	if len(orders.asks) != 1 || !strings.Contains(out, "orders: iceberg:lake.bronze.events: compacted") {
		t.Errorf("orders was asked %d times, output:\n%s", len(orders.asks), out)
	}
	if !strings.Contains(out, "clicks: iceberg:lake.bronze.events: failed") {
		t.Errorf("output:\n%s\nwant a line saying clicks failed", out)
	}
}

// THE HISTORY IS HELD FROM THE OLDEST BATCH NO RESEND DELIVERED: a batch
// buried and not resent holds it from when it was buried; once a resend
// delivered it, nothing holds it.
func TestKeepHistorySinceIsTheOldestUndeliveredBatch(t *testing.T) {
	dir := t.TempDir()
	cfg := dlConfig(dir, "clicks")
	sink := &upkeep{}
	sinks := map[string]Sinker{"clicks": sink}

	if _, err := maintainWith(t, cfg, sinks, "", false); err != nil {
		t.Fatal(err)
	}
	if !sink.asks[0].KeepHistorySince.IsZero() {
		t.Errorf("with nothing buried, KeepHistorySince = %s; want zero", sink.asks[0].KeepHistorySince)
	}

	buryInto(t, dir, "clicks", &keyedRefusal{}, row("first"))
	b := onlyBatch(t, cfg)
	if _, err := maintainWith(t, cfg, sinks, "", false); err != nil {
		t.Fatal(err)
	}
	if got := sink.asks[1].KeepHistorySince; !got.Equal(b.At) || got.IsZero() {
		t.Errorf("with a batch buried at %s, KeepHistorySince = %s", b.At, got)
	}

	rc := resendConfig(dir, "clicks", WriteMerge)
	if _, err := resendWith(t, rc, &takes{}, resendRequest{ID: b.Batch, By: "oncall"}); err != nil {
		t.Fatal(err)
	}
	if _, err := maintainWith(t, cfg, sinks, "", false); err != nil {
		t.Fatal(err)
	}
	if got := sink.asks[2].KeepHistorySince; !got.IsZero() {
		t.Errorf("after the batch was delivered, KeepHistorySince = %s; want zero", got)
	}
}

// A BATCH THAT DOES NOT SAY WHEN IT WAS BURIED HOLDS THE HISTORY TOO: its
// time is unknown, not absent.
func TestABatchWithoutATimeHoldsTheHistory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "part-1.ndjson"), []byte(`{"id":"old"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sink := &upkeep{}
	if _, err := maintainWith(t, dlConfig(dir, "clicks"), map[string]Sinker{"clicks": sink}, "", false); err != nil {
		t.Fatal(err)
	}
	if got := sink.asks[0].KeepHistorySince; got.IsZero() || got.After(time.Unix(0, 0)) {
		t.Errorf("KeepHistorySince = %s; want it held from the epoch", got)
	}
}

// A DEAD LETTER THAT CANNOT BE READ LEAVES THE STREAM ALONE: whether a batch
// may still be resent is unknown, so its history is not touched.
func TestAnUnreadableDeadLetterLeavesTheStreamAlone(t *testing.T) {
	cfg := &Config{Streams: []Stream{{Name: "clicks", DeadLetter: Sink{Type: "postgres"}}}}
	sink := &upkeep{}
	out, err := maintainWith(t, cfg, map[string]Sinker{"clicks": sink}, "", false)
	if err == nil || len(sink.asks) != 0 {
		t.Errorf("asked %d times, error %v; want no upkeep and an error", len(sink.asks), err)
	}
	if !strings.Contains(out, "not maintained") {
		t.Errorf("output:\n%s\nwant it to say the stream was not maintained", out)
	}
}

func TestMaintainMainNeedsAConfig(t *testing.T) {
	if err := maintainMain(context.Background(), nil, options{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("no config gave %v; want the usage", err)
	}
}
