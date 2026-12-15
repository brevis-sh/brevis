# Changelog — brevis-sql on the lake

`brevis.sh/brevis/sql/lake` and its command, `brevis-sql-lake`, published from
a `sql/lake/v*` tag.

Its own module because it is brevis-sql with DuckDB in it: the same
`models/`, the same headers, the Postgres dialect's SQL, read by
[`sdk/duck`](../../sdk/duck/CHANGELOG.md) and landed by its `Land` as Iceberg
tables. brevis-sql itself stays without cgo.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and
the versions follow [SemVer](https://semver.org/).

---

## [Unreleased]

### Added

- `brevis-sql-lake compile | graph | build`, over a `dialect: lake` entry of
  the project's `brevis.yaml`. Its `catalog:` block is the gateway's
  `catalogs:` entry, field for field (`sql`, `sqlite` or `rest`); a credential
  is named by the variable holding it (`dsn_from`, `<io property>_from`) and a
  plain one in the file is refused. `extensions:` is where DuckDB finds
  `httpfs`, for a lake on S3.
- `materialized: table` builds: each model in its own DuckDB session, reading
  the snapshot the models before it landed, and replaces its table in one
  Iceberg commit. Each prints
  `@brevis:{"type":"landed","target":"iceberg://{catalog}/{namespace}/{table}","rows":N}`.
- Run by the engine, a model's write carries the run's id: a step retried in
  the same run lands nothing twice, and its landed line has no `rows`.
- `materialized: view` is refused (only DuckDB could read it), and
  `incremental` is refused until it is built here.
