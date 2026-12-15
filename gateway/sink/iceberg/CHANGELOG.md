# Changelog — the gateway's Iceberg sink

`brevis.sh/brevis/gateway/sink/iceberg`, published from a
`gateway/sink/iceberg/v*` tag.

A module of its own because importing it costs the Arrow stack, and only a
module boundary keeps that out of the go.mod of a gateway built without it.
The library's versions are in [`../../CHANGELOG.md`](../../CHANGELOG.md); the
driver underneath is [`sdk/iceberg`](../../../sdk/iceberg/CHANGELOG.md).

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and
the versions follow [SemVer](https://semver.org/).

---

## [Unreleased]

### Changed: requires `sdk` v0.90.0

`sdk/iceberg` in this tree requires `sdk` v0.90.0 (for `Target.BatchKey`),
and the sink builds against that tree through its `replace`, so its own
requirement moves with it. Nothing the sink does changes.

## [0.2.1] - 2026-12-15

### Security: golang.org/x/net v0.64.0

The sink requires `golang.org/x/net` v0.64.0, which fixes GO-2026-7051
(excessive CPU in IDNA processing, reached through `net/http`).

## [0.2.0] - 2026-12-15

### Added: the sink maintains its table, for `gateway maintain`

The sink is a `gateway.Maintainer`: `gateway maintain` runs `sdk/iceberg`'s
`DefaultMaintenance` on its table (compaction, the manifest rewrite, snapshot
expiry, orphan removal) and prints one line of what it did. The request's
`KeepHistorySince` is passed on and holds expiry while the stream's dead
letter has a batch no resend delivered, because a resend finds its batch by
the key in the snapshots. `DryRun` reports and changes nothing.

The module requires `sdk/iceberg` v0.3.0 and `gateway` v0.38.0.

## [0.1.1] - 2026-12-14

### Changed: on sdk/iceberg 0.2.1, iceberg-go v0.8.0 and Go 1.27

The sink requires `sdk/iceberg` v0.2.1 and iceberg-go v0.8.0 and declares
`go 1.27.0`; a stream lands exactly as before.

## [0.1.0] - 2026-12-14

### Added: `type: iceberg`, a stream that lands in an Iceberg table

```yaml
catalogs:
  lake:
    type: sql
    dsn_from: LAKE_CATALOG_DSN
    warehouse: s3://lake/warehouse
streams:
  - name: events
    buffer:
      flush: {every: 5m, records: 50000}
    sink:
      type: iceberg
      catalog: lake
      table: bronze.events
      write: append
```

- Each flush is one snapshot, appended by `sdk/iceberg` with the batch key in
  its summary.
- `Reconcile` asks `Table.Landed` by that key, so a commit whose answer was
  lost is counted as landed and not buried in the dead letter.
- `Locate` names `iceberg://lake/bronze/events` without opening the catalog.
- Refused at startup, naming the field: a `write` other than `append`, a
  `buffer.flush.every` under one minute, an empty or undeclared `catalog`, a
  `table` that is not `namespace.table`, a field of another sink (`dataset`,
  `dsn_from`, ...), an `auto_table` routing here, a `*_from` whose variable is
  empty, and a table that is not there. The gateway does not create Iceberg
  tables: their owner does, with the SDK.
