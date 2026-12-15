# Changelog — SQL over the lake with DuckDB

`brevis.sh/brevis/sdk/duck`, published from an `sdk/duck/v*` tag.

Its own module and its own version, because it is the only module here with
cgo: DuckDB is C++ linked into the binary, and a program that does not import
this package must not pay for it. It requires the published
[`sdk/iceberg`](../iceberg/CHANGELOG.md).

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and
the versions follow [SemVer](https://semver.org/).

---

## [Unreleased]

### Added: a DuckDB session that reads Iceberg tables by name

`duck.Open(ctx, duck.Options{...}, duck.Source{Name: "bronze.events", Table: t})`
opens a DuckDB database in memory in which `bronze.events` is a view over the
table's data files at the snapshot `iceberg.Table.Plan` chose. `Exec` runs a
statement, `Query` returns rows as Arrow, `Snapshots` says which snapshot each
source was read at.

- **The Go side plans, DuckDB reads.** Columns are matched by Iceberg field id
  (`read_parquet` with a schema map), so a column renamed after its file was
  written still reads. A table with no snapshot is a view with its columns and
  no rows; a table with delete files is refused (`iceberg.ErrDeleteFiles`)
  before any SQL runs.
- **No Arrow stream is ever handed to DuckDB.** Measured 2026-12-14, that path
  (`RegisterView`) returned wrong results without an error, read a view once
  only and failed `cgocheck2`. A test keeps the call out of this package.
- **Every session is in UTC**, whatever the machine's zone: DuckDB stamps a
  `timestamptz` with the session's zone and iceberg-go takes UTC only.
- **Nothing is fetched from the network**: autoinstall and autoload of
  extensions are off. Local warehouses only; S3 and GCS come with `httpfs`.
- **A database per session**, so two sessions can read two snapshots of one
  table under one name. Opening one costs about 9 ms (darwin/arm64), 10 ms
  with a table of four files planned.
- **Build with `CGO_ENABLED=1 -tags duckdb_arrow`.** duckdb-go builds its
  Arrow API only under that tag; without it, the build error says so.

Requires `sdk/iceberg` v0.4.0 and duckdb-go v2.20001.0 (DuckDB 2.0.1).
