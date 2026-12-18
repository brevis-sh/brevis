# Changelog — SQL over the lake with DuckDB

`brevis.sh/brevis/sdk/duck`, published from an `sdk/duck/v*` tag.

Its own module and its own version, because it is the only module here with
cgo: DuckDB is C++ linked into the binary, and a program that does not import
this package must not pay for it. It requires the published
[`sdk/iceberg`](../iceberg/CHANGELOG.md).

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and
the versions follow [SemVer](https://semver.org/).

---

## [0.3.0] - 2026-12-18

### Added

- GCS: a source on `gs://` or `gcs://` is read with a GCS HMAC key in the new
  `Options.GCSKeyID` and `Options.GCSSecret`, made for a service account in
  Cloud Storage's interoperability settings. DuckDB's httpfs signs GCS with
  an HMAC key and cannot use the service account in `Catalog.IO`, which still
  reads the metadata. A source on GCS without the key, or half a key, is
  refused by name; the key is hidden from DuckDB's errors. Until now a GCS
  file was refused.
- S3 without a key: when Catalog.IO has no `s3.access-key-id`, the source is
  read with what the AWS credential chain resolves, as iceberg-go writes it:
  the variables, a shared profile (an IAM user's, or one that assumes a
  role), a web identity (IRSA), the container's or the instance's role. Go
  resolves the chain and gives DuckDB the credential, a temporary one with its
  session token; DuckDB's aws extension is still not loaded. Before, only a
  key was read, and a lake written with a role could not be read back.

## [0.2.0] - 2026-12-16

### Added: `Land` evolves the table when told to

`s.Land(ctx, query, into, nil, opt, iceberg.EvolveSchema)` lets the query
decide the table's columns and their types, as on the table's first run:
nothing is CAST to the table's current types, and `Overwrite` makes the
table the query's columns in the same commit, keeping every earlier
snapshot's schema. It is what a rebuilt model whose query changed needs.
Without the option, `Land` casts to the table's types and refuses other
columns by name, as before. The new parameter is variadic and goes to
`Overwrite` as it is, so a filter with `EvolveSchema` is refused there.

## [0.1.0] - 2026-12-15

### Added: sources on S3

A source whose files are on S3 is read by DuckDB's `httpfs`, loaded from
`Options.ExtensionDirectory` and never downloaded: the image ships it, at
`<dir>/v2.0.1/<platform>/httpfs.duckdb_extension`. Without the directory, a
source on S3 is refused by the field's name before DuckDB opens; with one that
lacks the file, the error says where it was looked for.

- **The key is the catalog's.** One DuckDB secret per bucket, scoped to it,
  from the source's `Catalog.IO` in iceberg-go's keys (`s3.endpoint`,
  `s3.access-key-id`, `s3.secret-access-key`, `s3.session-token`,
  `s3.region`, `s3.force-virtual-addressing`) and the AWS variables for what
  it leaves out. With an endpoint, path-style addressing unless the IO forces
  virtual hosts. A key never appears in an error.
- **No key, no read.** An instance role or web identity is not read: DuckDB
  does that only through its `aws` extension, which this package does not
  load.
- **GCS is refused**, naming the path: DuckDB signs GCS with an HMAC key, and
  `Catalog.IO` carries a service account.
- A test fails when a duckdb-go bump moves the embedded DuckDB away from the
  version the extension directory is laid out for.

### Added: `Session.Land`, a query's rows written to an Iceberg table

`s.Land(ctx, query, into, filter, opt)` runs the query and writes its rows
with `iceberg.Table.Overwrite`: in place of what `filter` matches, every row
when it is nil, with `opt.BatchKey` making a replay write nothing.

- **The table decides the types, not DuckDB.** Each of the table's columns
  comes out of the query `CAST` to the table's type: DuckDB returns a sum of
  integers as `decimal(38,0)` and every column as nullable, and the table may
  say `long` and required. A column the query has and the table does not, or
  the reverse, is refused by name; `Land` never alters a table. A table that
  does not exist is created from the query's own types when `CreateTable`
  says so.
- **A NULL in a required column fails the write, naming the column.**
  Checked here because nothing below does: without it, iceberg-go writes the
  NULL into the required column without an error.
- **The rows are copied out of DuckDB one batch at a time.** A batch from
  DuckDB is C memory freed with the batch, and iceberg-go keeps a string
  partition value read from a batch until the commit.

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
  extensions are off.
- **A database per session**, so two sessions can read two snapshots of one
  table under one name. Opening one costs about 9 ms (darwin/arm64), 10 ms
  with a table of four files planned.
- **Build with `CGO_ENABLED=1 -tags duckdb_arrow`.** duckdb-go builds its
  Arrow API only under that tag; without it, the build error says so.

Requires `sdk/iceberg` v0.4.0 and duckdb-go v2.20001.0 (DuckDB 2.0.1).
