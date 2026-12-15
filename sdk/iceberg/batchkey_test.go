package iceberg

import (
	"context"
	"iter"
	"testing"

	"brevis.sh/brevis/sdk"
)

// fixedRows is a source that reads the same records every time, as a re-run of
// the same load does.
type fixedRows []sdk.Envelope

func (fixedRows) Describe() string { return "fixed rows" }
func (f fixedRows) Read(context.Context, sdk.ReadOptions) (iter.Seq2[sdk.Envelope, error], error) {
	return func(yield func(sdk.Envelope, error) bool) {
		for _, e := range f {
			if !yield(e, nil) {
				return
			}
		}
	}, nil
}

// The same sdk.Load twice under one Target.BatchKey lands its rows once: the
// facade hands the key over, and the second commit finds it.
func TestTheSameLoadTwiceUnderOneBatchKeyLandsOnce(t *testing.T) {
	ctx := context.Background()
	tbl := Table{Catalog: onDisk(t), Namespace: "bronze", Name: "events", CreateTable: yes()}
	target := sdk.Target{To: tbl, Schema: events, BatchKey: "run-42"}

	var strategies []string
	for range 2 {
		data, err := sdk.Extract(ctx, sdk.Source{From: fixedRows(eventRows(50, 0))})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sdk.Load(ctx, data, target)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		strategies = append(strategies, res.Strategy)
	}

	if files, records := planned(t, tbl); records != 50 {
		t.Fatalf("the table has %d records in %d files, want the 50 once", records, files)
	}
	if strategies[1] != strategyAlreadyCommitted {
		t.Errorf("the replay reported %q, want %q", strategies[1], strategyAlreadyCommitted)
	}
}
