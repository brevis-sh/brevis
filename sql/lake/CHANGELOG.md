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

- `brevis-sql-lake maintain`: the upkeep of the tables the models build,
  which the gateway's `maintain` never reached. Every `table` build left a
  snapshot and the files it replaced for good. It runs sdk/iceberg's
  DefaultMaintenance, the gateway's: compaction, the manifest rewrite,
  expiry past 7 days beyond the last 10 snapshots, orphans past 3 days.
  `--dry-run` reports and changes nothing; a model not built yet is passed
  over; a table that fails does not stop the others, and the exit names it.
- The connection's `maintain:` block (`expire_older_than`, `retain_last`,
  `orphans_older_than`) changes those defaults.

## [0.2.0] - 2026-12-16

### Changed: a model whose query changed is rebuilt as it now is

A build of the whole table, a `table` model or an incremental one's first
build or `--full-refresh`, lands with `iceberg.EvolveSchema`: a column the
query dropped is dropped, a new one is added, one whose type changed takes
the query's type, in the same commit as the rows; every earlier snapshot
keeps its columns. Before, such a build was refused naming the column.

An incremental build that only adds rows refuses instead, as dbt's
`on_schema_change: fail`, and names what changed (`drops sku`, `turns qty
from int into string`, `adds batch`): evolving under the rows the table holds
would leave them NULL or cast them, and the new rows used to be cast to the
old types without a word. `--full-refresh` rebuilds it. A retyped column
moves to the end of the table.

It requires `sdk/duck` 0.2.0, whose `Land` takes the option.

## [0.1.0] - 2026-12-15

### Added

- The image, `brevissh/brevis-sql-lake`, for linux/amd64 and linux/arm64:
  `distroless/cc`, no shell, a non-root user, with DuckDB's `httpfs` for its
  platform at `/opt/duckdb/extensions`, pinned by sha256. A project on S3
  says `extensions: /opt/duckdb/extensions` and nothing is downloaded at run
  time. The release builds a project on S3 with the image before pushing it.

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
- `materialized: incremental` builds as on Postgres, with the Postgres
  dialect's SQL: the first build, or `--full-refresh`, is a table build; from
  then on the rows past the target's watermark (with `lookback`), one per
  `unique_key`, the latest by watermark, replace the rows those keys had, in
  one copy-on-write commit. A build with nothing new commits nothing. A key
  is matched when it is an integer, text, date or timestamp; any other type
  is refused by the column's name. A NULL key replaces nothing, as Postgres's
  MERGE.
- The incremental models' watermarks after the build are published on
  brevis-sql's context line, keyed by model:
  `@brevis:{"type":"context","value":{"silver.orders":"2026-03-11T04:00:00Z"}}`.
- `materialized: view` is refused: only DuckDB could read it.
- `brevis-sql-lake test` runs brevis-sql's tests (`not_null`, `unique`,
  `accepted_values`, `relationships`) with the Postgres dialect's queries,
  unchanged, on one DuckDB session over the tested models and the models
  their `relationships` point to. The report and the exit are brevis-sql's:
  a FAIL line with the model, the column, a row and the query, and a
  non-zero exit on any failure.
- `functions/<schema>/<name>.sql` run in every session before the model. On
  the lake a function is DuckDB's `CREATE OR REPLACE MACRO`; one DuckDB
  refuses is named by its file.
