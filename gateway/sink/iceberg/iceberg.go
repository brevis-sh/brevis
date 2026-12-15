// Package iceberg lands a gateway's batches in an Apache Iceberg table.
//
// A MODULE OF ITS OWN, like sdk/iceberg underneath it, and for the same
// reason: importing it costs the Arrow stack -- +166 packages and +38 MB on
// the binary, measured 2026-12-14 -- and only a module boundary keeps that
// out of a go.mod. A gateway built without this import never sees iceberg-go,
// not even in go.sum.
//
// The writing is sdk/iceberg's: one Write is one snapshot, committed with the
// batch key in its summary. This package reads the YAML, refuses what the
// driver cannot honor, answers Reconcile by that key, and maintains the table
// for `gateway maintain`.
package iceberg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"brevis.sh/brevis/gateway"
	"brevis.sh/brevis/sdk"
	toice "brevis.sh/brevis/sdk/iceberg"
	"github.com/apache/iceberg-go/catalog"
)

// Sink is what the YAML calls this driver.
const Sink = "iceberg"

// minFlush is the shortest flush window this sink takes.
const minFlush = time.Minute

// conn stands in for the catalog connection in tests, which hand New a
// filesystem catalog; nil everywhere else.
var conn catalog.Catalog

// New builds the driver from a config block, and fails the startup when the
// catalog cannot be reached or the table is not there.
//
// EVERY FLUSH IS A SNAPSHOT. A stream flushing every second writes 86,400
// snapshots a day into a table whose planning cost grows with each one, so a
// flush window under a minute is refused here, by name, rather than accepted
// and discovered in a slow query months later.
//
// THE GATEWAY DOES NOT CREATE ICEBERG TABLES. Partitioning and types are the
// table owner's decision, made once with the SDK (Table.CreateTable); a
// gateway that guessed them from the first event would make that decision
// for them. So a missing table stops the startup, and an auto_table routing
// here is refused.
func New(b gateway.Build) (gateway.Sinker, error) {
	s := b.Sink
	if s.Write != gateway.WriteAppend {
		return nil, fmt.Errorf("`write` is %q: the iceberg sink appends (use %s); a merge needs equality deletes, which it does not write yet",
			s.Write, gateway.WriteAppend)
	}
	if err := foreign(s); err != nil {
		return nil, err
	}
	if b.Target != nil {
		return nil, fmt.Errorf("an auto_table routes into the iceberg sink, which does not create tables: " +
			"create each one with the SDK and name it in its own stream")
	}
	if b.Flush.Every < minFlush {
		return nil, fmt.Errorf("`buffer.flush.every` is %s: an iceberg sink needs at least %s, because every flush is a "+
			"snapshot and a table with one a second is one nobody can plan a query on", b.Flush.Every, minFlush)
	}
	t, err := tableOf(s)
	if err != nil {
		return nil, err
	}
	if t.Catalog, err = catalogOf(s.Catalog, b.Catalogs); err != nil {
		return nil, err
	}
	if err := exists(b.Ctx, t); err != nil {
		return nil, err
	}
	return &sink{table: t, name: "iceberg:" + t.Describe() + " (" + s.Write + ")"}, nil
}

// Locate names the table from the configuration alone, opening nothing, so
// `describe` runs in a deploy pipeline that has no catalog credential.
func Locate(s gateway.Sink, _ *gateway.Sinks) (string, error) {
	t, err := tableOf(s)
	if err != nil {
		return "", err
	}
	t.Catalog.Name = s.Catalog
	return gateway.Located(t.Locate(), "iceberg:"+s.Table)
}

type sink struct {
	table toice.Table
	name  string
}

func (p *sink) Describe() string { return p.name }

// Write appends the batch as one snapshot under the batch key.
//
// No Columns, for the reason the Postgres sink gives: a gateway's batch is
// what N clients posted in one flush window, and the table is the authority
// on its shape. A field the table lacks is refused by name; a column no event
// carried is null.
func (p *sink) Write(ctx context.Context, batch []gateway.Envelope) (int64, error) {
	key := gateway.BatchKeyOf(ctx)
	if key == "" {
		return 0, errors.New("iceberg sink: the batch has no key, and without one a commit retried after a lost answer would land twice")
	}
	res, err := p.table.Write(ctx, batch, sdk.WriteOptions{BatchKey: key})
	if res == nil {
		return 0, err
	}
	return res.RowsLoaded, err
}

// Reconcile asks the table whether a snapshot carries the batch key of the
// write that failed: the catalog may have taken the commit and only the
// answer been lost. Landed is not buried, and so not resent twice.
func (p *sink) Reconcile(ctx context.Context, cause error) (gateway.Reconciliation, error) {
	key := gateway.BatchKeyOf(ctx)
	if key == "" {
		return gateway.Reconciliation{Cause: cause}, nil
	}
	landed, err := p.table.Landed(ctx, key)
	if err != nil {
		return gateway.Reconciliation{Cause: cause}, err
	}
	return gateway.Reconciliation{Landed: landed, Cause: cause}, nil
}

// Maintain runs sdk/iceberg's DefaultMaintenance on the table -- compaction,
// the manifest rewrite, expiry, orphan removal -- for `gateway maintain`.
// KeepHistorySince is passed on and holds expiry: Write and Reconcile find a
// batch by its key in the table's snapshots, so a snapshot expired before its
// batch is resent would let the resend land twice.
func (p *sink) Maintain(ctx context.Context, req gateway.MaintainRequest) (string, error) {
	m := toice.DefaultMaintenance()
	m.DryRun, m.KeepHistorySince = req.DryRun, req.KeepHistorySince
	rep, err := p.table.Maintain(ctx, m)
	if err != nil {
		return "", err
	}
	return report(rep, req.DryRun), nil
}

// report is the maintenance in one line, what was skipped and why at the end.
func report(r toice.MaintenanceReport, dryRun bool) string {
	line := fmt.Sprintf("%d files compacted into %d, %d manifests merged, %d snapshots expired, %d orphan files removed",
		r.FilesRewritten, r.FilesWritten, r.ManifestsRewritten, r.SnapshotsExpired, r.OrphansRemoved)
	if dryRun {
		line = "dry run, nothing changed: " + line
	}
	for _, s := range r.Skipped {
		line += "; skipped " + s
	}
	return line
}

// tableOf reads `catalog` and `table` (namespace.table, the namespace
// possibly dotted itself), with the catalog only named.
func tableOf(s gateway.Sink) (toice.Table, error) {
	if strings.TrimSpace(s.Catalog) == "" {
		return toice.Table{}, fmt.Errorf("`catalog` is empty: name an entry of `catalogs:`, the catalog that holds %s", s.Table)
	}
	if err := gateway.CheckTable(s); err != nil {
		return toice.Table{}, err
	}
	i := strings.LastIndex(s.Table, ".")
	if i <= 0 || i == len(s.Table)-1 {
		return toice.Table{}, fmt.Errorf("`table` is %q: write namespace.table, as in bronze.events", s.Table)
	}
	no := false
	return toice.Table{
		Catalog:     toice.Catalog{Name: s.Catalog},
		Namespace:   s.Table[:i],
		Name:        s.Table[i+1:],
		CreateTable: &no,
	}, nil
}

// catalogOf turns the `catalogs:` entry into the driver's Catalog, reading
// every *_from from the environment. The file carries variable NAMES; the
// values carry secrets.
func catalogOf(name string, all map[string]gateway.Catalog) (toice.Catalog, error) {
	c, ok := all[name]
	if !ok {
		return toice.Catalog{}, fmt.Errorf("`catalog` is %q, and `catalogs:` does not declare it", name)
	}
	at := "catalogs." + name
	out := toice.Catalog{Name: name, Type: toice.CatalogType(c.Type), URI: c.URI, Warehouse: c.Warehouse, Conn: conn}
	var err error
	if out.DSN, err = env(at+".dsn_from", c.DSNFrom); err != nil {
		return out, err
	}
	if out.Credential, err = env(at+".credential_from", c.CredentialFrom); err != nil {
		return out, err
	}
	if out.Token, err = env(at+".token_from", c.TokenFrom); err != nil {
		return out, err
	}
	out.IO = make(map[string]string, len(c.IO))
	for k, v := range c.IO {
		prop, secret := strings.CutSuffix(k, "_from")
		if !secret {
			out.IO[k] = v
			continue
		}
		if out.IO[prop], err = env(at+".io."+k, v); err != nil {
			return out, err
		}
	}
	return out, nil
}

// env reads the variable a *_from field names; an empty name is a field the
// file did not set, and an unset variable is an error naming both.
func env(field, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	v, set := os.LookupEnv(name)
	if !set || strings.TrimSpace(v) == "" {
		return "", fmt.Errorf("`%s` names %s, which is empty", field, name)
	}
	return v, nil
}

// exists loads the table once, so a typo or a table nobody created stops
// the startup instead of burying the first batch.
func exists(ctx context.Context, t toice.Table) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cat, err := t.Catalog.Open(ctx)
	if err != nil {
		return err
	}
	id := catalog.ToIdentifier(append(strings.Split(t.Namespace, "."), t.Name)...)
	if _, err := cat.LoadTable(ctx, id); err != nil {
		return fmt.Errorf("`table` %s.%s in catalog %q: %w. The gateway does not create Iceberg tables: "+
			"create it with the SDK and start again", t.Namespace, t.Name, t.Catalog.Name, err)
	}
	return nil
}

// read is every sink field this driver uses; any other one set is refused,
// because a `dataset` or a `dsn_from` here means the block was written for
// another sink, and ignoring it would hide that. `metastore` is the stream's,
// written in this block, and the library fills it for every sink.
var read = map[string]bool{"type": true, "catalog": true, "table": true, "write": true, "metastore": true}

func foreign(s gateway.Sink) error {
	v, t := reflect.ValueOf(s), reflect.TypeOf(s)
	for i := range t.NumField() {
		tag, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		if tag != "" && tag != "-" && !read[tag] && !v.Field(i).IsZero() {
			return fmt.Errorf("`%s` is set, and the iceberg sink does not read it: the block looks written for another sink", tag)
		}
	}
	return nil
}
