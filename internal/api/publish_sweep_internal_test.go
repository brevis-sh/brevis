package api

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"brevis.sh/brevis/internal/infrastructure/postgres"
)

type sweeperFake struct {
	silent  []postgres.SilentService
	removed []string
}

func (f *sweeperFake) Silent(context.Context, time.Duration) ([]postgres.SilentService, error) {
	return f.silent, nil
}

func (f *sweeperFake) Unpublish(_ context.Context, kind, owner, actor string) error {
	f.removed = append(f.removed, kind+"/"+owner+" by "+actor)
	return nil
}

// What Silent finds is unpublished, said as the engine's doing.
func TestTheSweepUnpublishesWhatIsSilent(t *testing.T) {
	f := &sweeperFake{silent: []postgres.SilentService{{Kind: "gateway", Owner: "edge"}, {Kind: "endpoints", Owner: "metrics-api"}}}
	sweepOnce(context.Background(), f, time.Hour, slog.New(slog.DiscardHandler))
	if len(f.removed) != 2 || f.removed[0] != "gateway/edge by engine:silent" || f.removed[1] != "endpoints/metrics-api by engine:silent" {
		t.Errorf("removed = %v", f.removed)
	}
}

// Off is off: no sweep runs at all.
func TestASweepOfZeroIsOff(t *testing.T) {
	f := &sweeperFake{silent: []postgres.SilentService{{Kind: "gateway", Owner: "edge"}}}
	done := make(chan struct{})
	go func() { SweepSilent(context.Background(), f, 0, slog.New(slog.DiscardHandler)); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a zero sweep did not return")
	}
}
