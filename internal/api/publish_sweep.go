package api

import (
	"context"
	"log/slog"
	"time"

	"brevis.sh/brevis/internal/infrastructure/postgres"
)

// SilentSweeper finds and removes the services that stopped syncing.
type SilentSweeper interface {
	Silent(ctx context.Context, after time.Duration) ([]postgres.SilentService, error)
	Unpublish(ctx context.Context, kind, owner, actor string) error
}

// sweepEvery is how often the engine looks for silent services: removal is a
// matter of hours, and the query is one GROUP BY.
const sweepEvery = 5 * time.Minute

// SweepSilent unpublishes, every few minutes, each service none of whose
// replicas synced its tokens for `after`: a gateway or an API that was turned
// off leaves the console and the OpenAPI document by itself, as it entered.
//
// NEVER ON A SERVICE'S OWN WORD. A replica that stops cannot know it is the
// last, so a shutdown that unpublished would empty the console on every
// rollout; silence is the only signal that means "gone". And not before this
// engine has itself been up for `after`: its own downtime silences everybody.
// Silent adds the third guard -- nothing while nobody syncs at all.
//
// A service removed by mistake comes back on its next sync: the sync answers
// `publish: true` to a service that is not published, and it publishes again.
func SweepSilent(ctx context.Context, s SilentSweeper, after time.Duration, log *slog.Logger) {
	if after <= 0 {
		return
	}
	started := time.Now()
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if time.Since(started) < after {
			continue
		}
		sweepOnce(ctx, s, after, log)
	}
}

func sweepOnce(ctx context.Context, s SilentSweeper, after time.Duration, log *slog.Logger) {
	silent, err := s.Silent(ctx, after)
	if err != nil {
		log.Error("looking for silent services", "error", err)
		return
	}
	for _, svc := range silent {
		if err := s.Unpublish(ctx, svc.Kind, svc.Owner, "engine:silent"); err != nil {
			log.Error("unpublishing a silent service", "kind", svc.Kind, "owner", svc.Owner, "error", err)
			continue
		}
		log.Info("unpublished a service that stopped syncing", "kind", svc.Kind, "owner", svc.Owner, "silent_for", after.String())
	}
}
