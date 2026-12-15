package sdk_test

import (
	"context"
	"strings"
	"testing"

	"brevis.sh/brevis/sdk"
	"brevis.sh/brevis/sdk/to/postgres"
)

// keyingSink takes a BatchKey and keeps the ones it was handed.
type keyingSink struct{ keys *[]string }

func (keyingSink) Describe() string { return "keyed" }
func (keyingSink) TakesBatchKey()   {}
func (k keyingSink) Write(_ context.Context, e []sdk.Envelope, opt sdk.WriteOptions) (*sdk.LoadResult, error) {
	*k.keys = append(*k.keys, opt.BatchKey)
	return &sdk.LoadResult{RowsLoaded: int64(len(e))}, nil
}

// The key reaches the destination on every Load, unchanged: a replay of the
// same load is the same write, and the destination is the one that knows.
func TestLoadHandsTheBatchKeyToADestinationThatTakesIt(t *testing.T) {
	var keys []string
	for range 2 {
		data, err := sdk.Extract(context.Background(), sdk.Source{From: rowSource{n: 3}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sdk.Load(context.Background(), data,
			sdk.Target{To: keyingSink{&keys}, BatchKey: "run-42"}); err != nil {
			t.Fatalf("load: %v", err)
		}
	}
	if len(keys) != 2 || keys[0] != "run-42" || keys[1] != "run-42" {
		t.Fatalf("keys = %q, want run-42 twice", keys)
	}
}

// A destination that does not take the key refuses it, naming itself: one that
// accepted it and wrote anyway would land the replay twice.
func TestABatchKeyIsRefusedByADestinationThatIgnoresIt(t *testing.T) {
	err := sdk.ValidateTarget(sdk.Target{
		To:       postgres.Table{DSN: "postgres://x/y", Name: "orders"},
		BatchKey: "run-42",
	})
	if err == nil {
		t.Fatal("postgres.Table accepted a BatchKey it does nothing with")
	}
	for _, want := range []string{"BatchKey", "postgres.Table", "orders"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
}

func TestABatchKeyIsRefusedWithFlushEvery(t *testing.T) {
	err := sdk.ValidateTarget(sdk.Target{To: keyingSink{new([]string)}, BatchKey: "run-42", FlushEvery: 100})
	if err == nil || !strings.Contains(err.Error(), "FlushEvery") {
		t.Fatalf("BatchKey with FlushEvery = %v, want a refusal naming FlushEvery", err)
	}
}

// Without a key, nothing changes for anyone: every destination still loads.
func TestNoBatchKeyAsksNothingOfTheDestination(t *testing.T) {
	if err := sdk.ValidateTarget(sdk.Target{To: postgres.Table{DSN: "postgres://x/y", Name: "orders"}}); err != nil {
		t.Fatalf("a Target with no BatchKey was refused: %v", err)
	}
}
