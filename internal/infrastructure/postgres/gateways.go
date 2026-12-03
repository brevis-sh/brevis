package postgres

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"brevis.sh/brevis/internal/domain/catalog"
	"brevis.sh/brevis/internal/domain/events"
)

// GatewayRepo stores what gateways were published with.
type GatewayRepo struct{ pool *Pool }

func NewGatewayRepo(p *Pool) *GatewayRepo { return &GatewayRepo{pool: p} }

// Publish replaces one gateway's destinations and streams with the manifest's,
// in one transaction: a stream removed from the config is gone after this, and
// a failure leaves the previous publish whole rather than half of either.
// Other gateways' rows are not touched.
//
// Each stream's configuration is stored once by its hash, and its history
// gains a line only when that hash differs from the last one recorded.
//
// A stream that is new, or whose configuration changed, is in the events
// feed, in the same transaction, with actor as who published it -- the rule
// the history follows, so a republish that changes nothing records nothing.
//
// The manifest must already have been through catalog.ParseManifest.
func (r *GatewayRepo) Publish(ctx context.Context, m catalog.Manifest, at time.Time, actor string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// One publish of a gateway at a time. A deploy publishes it from a Job,
	// and two rollouts can overlap: interleaved, the delete-then-insert below
	// put a row back that the other had just put back, and failed on its
	// key. Transaction-scoped, so a failed publish never leaves it held.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, gatewayLock(m.Gateway)); err != nil {
		return err
	}
	// The streams published before this one, read before they are replaced:
	// what is new is what is not among them.
	rows, err := tx.Query(ctx, `SELECT stream_path FROM gateway_streams WHERE gateway = $1`, m.Gateway)
	if err != nil {
		return err
	}
	before, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM gateway_destinations WHERE gateway = $1`, m.Gateway); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM gateway_streams WHERE gateway = $1`, m.Gateway); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO gateway_manifests (gateway, public_url, published_at) VALUES ($1, $2, $3)
		ON CONFLICT (gateway) DO UPDATE SET public_url = EXCLUDED.public_url, published_at = EXCLUDED.published_at`,
		m.Gateway, m.PublicURL, at); err != nil {
		return err
	}
	for _, st := range m.Streams {
		changed, err := publishStream(ctx, tx, m.Gateway, st, at)
		if err != nil {
			return err
		}
		if isNew := !slices.Contains(before, st.Path); isNew || changed {
			if err := recordEvent(ctx, tx, events.StreamPublished, m.Gateway+st.Path, actor, map[string]any{
				"gateway": m.Gateway, "path": st.Path, "new": isNew,
			}); err != nil {
				return err
			}
		}
		for _, d := range st.Destinations {
			if _, err := tx.Exec(ctx, `
				INSERT INTO gateway_destinations
				    (gateway, stream_path, role, kind, target, note, routes, published_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
				m.Gateway, st.Path, d.Role, d.Kind, d.Target, d.Note, d.Routes, at); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

// gatewayLock is the advisory lock key of one gateway's publish. Its own
// namespace, so it cannot share a key with a step's history (historyLock).
func gatewayLock(gateway string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("gateway-publish\x00"))
	_, _ = h.Write([]byte(gateway))
	return int64(h.Sum64()) // #nosec G115 -- an advisory-lock key: wrapping into the negatives is fine, only equality matters
}

// publishStream stores one stream's configuration and its current row, and
// says whether its configuration changed: whether the history gained a line.
func publishStream(ctx context.Context, tx pgx.Tx, gateway string, st catalog.ManifestStream, at time.Time) (bool, error) {
	changed := false
	hash, body := st.ConfigHash()
	var ref *string
	if hash != "" {
		ref = &hash
		if _, err := tx.Exec(ctx, `
			INSERT INTO writer_configs (hash, body, first_seen) VALUES ($1, $2, $3)
			ON CONFLICT (hash) DO NOTHING`, hash, body, at); err != nil {
			return false, err
		}
		// A line only when the configuration differs from the LAST one: going
		// back to an earlier configuration is a change too, and is recorded.
		tag, err := tx.Exec(ctx, `
			INSERT INTO gateway_config_history (gateway, stream_path, config_hash, published_at)
			SELECT $1, $2, $3, $4
			WHERE $3 IS DISTINCT FROM (
				SELECT config_hash FROM gateway_config_history
				WHERE gateway = $1 AND stream_path = $2
				ORDER BY published_at DESC LIMIT 1)
			ON CONFLICT DO NOTHING`, gateway, st.Path, hash, at)
		if err != nil {
			return false, err
		}
		changed = tag.RowsAffected() == 1
	}
	var notes []byte
	if len(st.Notes) > 0 {
		var err error
		if notes, err = json.Marshal(st.Notes); err != nil {
			return false, err
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO gateway_streams (gateway, stream_path, name, config_hash, notes, published_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, gateway, st.Path, st.Name, ref, notes, at)
	return changed, err
}

// Unpublish removes a decommissioned gateway from /data, reporting how many
// destinations went. Its configuration history stays: see migration 00018.
// Taking down a gateway that had streams is in the events feed.
func (r *GatewayRepo) Unpublish(ctx context.Context, gateway, actor string) (int64, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `DELETE FROM gateway_destinations WHERE gateway = $1`, gateway)
	if err != nil {
		return 0, err
	}
	streams, err := tx.Exec(ctx, `DELETE FROM gateway_streams WHERE gateway = $1`, gateway)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM gateway_manifests WHERE gateway = $1`, gateway); err != nil {
		return 0, err
	}
	if n := streams.RowsAffected(); n > 0 {
		if err := recordEvent(ctx, tx, events.GatewayUnpublished, gateway, actor, map[string]any{"streams": n}); err != nil {
			return 0, err
		}
	}
	return tag.RowsAffected(), tx.Commit(ctx)
}

// PublishedStream is one stream as the OpenAPI document needs it: its
// gateway's address beside its configuration.
type PublishedStream struct {
	Gateway, PublicURL, Name, Path string
	Fields                         []catalog.ManifestField
}

// Streams is every published stream, by gateway and path. A stream published
// before its configuration was kept has no fields.
func (r *GatewayRepo) Streams(ctx context.Context) ([]PublishedStream, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT s.gateway, COALESCE(m.public_url, ''), s.name, s.stream_path, c.body
		FROM gateway_streams s
		LEFT JOIN gateway_manifests m ON m.gateway = s.gateway
		LEFT JOIN writer_configs c ON c.hash = s.config_hash
		ORDER BY s.gateway, s.stream_path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PublishedStream
	for rows.Next() {
		var s PublishedStream
		var body []byte
		if err := rows.Scan(&s.Gateway, &s.PublicURL, &s.Name, &s.Path, &body); err != nil {
			return nil, err
		}
		if body != nil {
			if err := json.Unmarshal(body, &s.Fields); err != nil {
				return nil, err
			}
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Publishers is both publishes behind one value, for the services that
// publish themselves (POST /api/internal/publish).
type Publishers struct {
	gateways  *GatewayRepo
	endpoints *EndpointRepo
}

func NewPublishers(p *Pool) Publishers {
	return Publishers{gateways: NewGatewayRepo(p), endpoints: NewEndpointRepo(p)}
}

func (p Publishers) PublishGateway(ctx context.Context, m catalog.Manifest, at time.Time, actor string) error {
	return p.gateways.Publish(ctx, m, at, actor)
}

func (p Publishers) PublishEndpoints(ctx context.Context, m catalog.Endpoints, at time.Time, actor string) error {
	return p.endpoints.Publish(ctx, m, at, actor)
}

// Published is whether a service's manifest is in the console: the token
// sync asks the service to publish again when it is not.
func (p Publishers) Published(ctx context.Context, kind, owner string) (bool, error) {
	query := `SELECT EXISTS (SELECT 1 FROM gateway_manifests WHERE gateway = $1)`
	if kind == "endpoints" {
		query = `SELECT EXISTS (SELECT 1 FROM api_manifests WHERE api = $1)`
	}
	var ok bool
	err := p.gateways.pool.QueryRow(ctx, query, owner).Scan(&ok)
	return ok, err
}

// SilentService is a published service none of whose replicas synced its
// tokens lately.
type SilentService struct{ Kind, Owner string }

// Silent is every published service whose last token sync, from any replica,
// is older than `after` -- but only while some other service synced in the
// last five minutes: when nobody syncs, the silence is the engine's or the
// network's, and nothing is removed. A service that never synced (published
// by the CLI, no tokens_from) is never silent.
func (p Publishers) Silent(ctx context.Context, after time.Duration) ([]SilentService, error) {
	rows, err := p.gateways.pool.Query(ctx, `
		WITH last AS (SELECT kind, owner, max(seen_at) AS seen FROM api_token_syncs GROUP BY kind, owner)
		SELECT l.kind, l.owner FROM last l
		WHERE l.seen < now() - $1 * interval '1 second'
		  AND ((l.kind = 'gateway' AND EXISTS (SELECT 1 FROM gateway_manifests m WHERE m.gateway = l.owner))
		    OR (l.kind = 'endpoints' AND EXISTS (SELECT 1 FROM api_manifests m WHERE m.api = l.owner)))
		  AND EXISTS (SELECT 1 FROM api_token_syncs WHERE seen_at > now() - interval '5 minutes')
		ORDER BY l.kind, l.owner`, after.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[SilentService])
}

// Unpublish removes a service from the console, as `brevis gateway
// unpublish` or `brevis endpoints unpublish` does.
func (p Publishers) Unpublish(ctx context.Context, kind, owner, actor string) error {
	var err error
	if kind == "endpoints" {
		_, err = p.endpoints.Unpublish(ctx, owner, actor)
	} else {
		_, err = p.gateways.Unpublish(ctx, owner, actor)
	}
	return err
}
