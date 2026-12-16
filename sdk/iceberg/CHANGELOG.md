# Changelog — the Iceberg destination

`brevis.sh/brevis/sdk/iceberg`, published from an
`sdk/iceberg/v*` tag.

Its own version, on purpose. The destination is a separate Go module because
iceberg-go brings Arrow, and a separate module is what keeps that weight out
of every SDK consumer who does not import it. A module that versions apart
from the SDK also releases apart from it: a fix here must not force an SDK
release, and an SDK release must not claim a maturity this module does not
have. The SDK's versions are in [`CHANGELOG.md`](../../CHANGELOG.md).

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and
the versions follow [SemVer](https://semver.org/).

---

## [0.6.0] - 2026-12-16

### Added: `Overwrite` evolves the schema when told to

`t.Overwrite(ctx, rows, nil, opt, iceberg.EvolveSchema)` makes the table's
columns the rows', in the same commit as the rows: a rebuilt model whose
query changed. A column the rows lack is dropped; a new one is added,
nullable, after the table's columns; one whose type changed is dropped and
added again with the new type; a required column the rows may leave NULL
becomes nullable. A column that stayed keeps its field id, and every earlier
snapshot keeps its schema, so `Plan` at one of them reads the columns it had.

It takes an overwrite of the whole table only: the rows a filter keeps were
written for the old columns, so a filter with `EvolveSchema` is refused. A
commit that finds the schema moved under it, so that the written files would
carry the wrong field ids, fails instead of retrying. Without the option an
overwrite refuses other columns as before, and an option the module does not
know is refused, not ignored. The new parameter is variadic, so existing
calls compile unchanged.

## [0.5.0] - 2026-12-15

### Added: `iceberg.Table` takes `Target.BatchKey`

`sdk.Load(ctx, data, sdk.Target{To: lake, BatchKey: run.ID})` lands a re-run
of the same load once: `Table` implements `sdk.BatchKeyer`, so the facade
hands the key over instead of refusing it, and `Write` commits a key once, as
it already did for a caller of `Write`. The module requires `sdk` v0.90.0,
the release that has the field; requiring it moves the AWS SDK, `pgx` and a
few indirect dependencies forward, by minimum version selection.

## [0.4.0] - 2026-12-15

### Added: the SQLite catalog, a lake with no server

`Catalog{Type: SQLite, DSN: "file:/var/lib/lake/catalog.db", Warehouse:
"file:///var/lib/lake"}` keeps the metadata pointer in a SQLite file:
iceberg-go's SQL catalog on its SQLite dialect, with the same `Name`,
batch key, plan and maintenance as on Postgres. For a lake on one machine --
a laptop, a test, a query engine running locally -- because SQLite's lock
does not hold on a network disk.

The driver is the consumer's blank import, as the object-store backends
are: `modernc.org/sqlite` (pure Go) or `github.com/mattn/go-sqlite3` (cgo),
looked for in that order. Without either, opening the catalog says which to
import; a lake on Postgres or REST compiles no SQLite. The module's tests use
`modernc.org/sqlite`, which iceberg-go already requires, so a consumer's
module graph does not change.

### Added: `Table.Delete`, rows out by a filter, copy-on-write

`Table.Delete(ctx, filter, opt)` removes the rows an iceberg-go expression
matches (`iceberg.EqualTo`, `IsIn`, `GreaterThanEqual`...): each data file
whose column bounds admit a match is rewritten without the matching rows,
and no delete file is written, so `Table.Plan` keeps reading the table.
Every row is `iceberg.AlwaysTrue{}`, said explicitly: a nil filter is
refused. A filter no file's bounds admit commits nothing (iceberg-go alone
would commit an empty snapshot).

It takes the `BatchKey` as an append does: a key already in a snapshot
deletes nothing and reports `already-committed`, and `Landed` answers for
it. Every other `WriteOptions` field is refused by name. `RowsLoaded` is the
rows removed: the snapshot's `deleted-records` less its `added-records`,
since copy-on-write takes whole files out and puts them back rewritten.

A file whose bounds straddle a value but that holds no match is rewritten
unchanged: iceberg-go decides on metadata, and reading every candidate
first would cost a full read.

### Added: `Table.Overwrite`, a query's result in place of what a filter matches

`Table.Overwrite(ctx, rows, filter, opt)` replaces the rows `filter` matches
with `rows`, an Arrow `RecordReader`: every row of the table when `filter`
is nil, which is what a rebuilt model writes, or the rows whose key came in
again, which is what an incremental one writes. Copy-on-write, like `Delete`.

- **The rows are written once.** They become data files before anything is
  committed, and a commit that conflicts with another writer reapplies
  "delete what the filter matches, add these files" on the reloaded table:
  the query is not run again, and the filter holds against the table as the
  commit finds it. With files already written, iceberg-go commits that as
  two snapshots, a `delete` and an `append`, in one catalog commit; both
  carry the `BatchKey`.
- **The `BatchKey` is looked for before any file is written**: a replay
  writes nothing and reports `already-committed` with the rows of the
  overwrite it found.
- **The table is never altered.** The rows' columns must be the table's by
  name, both ways, and the refusal lists what is missing and what is extra;
  types are iceberg-go's to check, the same or promotable.
- **A missing table is created from the rows' Arrow schema** under
  `CreateTable`, as `Write` does from `Schema`: typed, not inferred, with
  nanosecond timestamps taken down to microseconds.
- No rows empty the table (through the delete); a nil `rows` is refused.

### Changed: created tables are copy-on-write, said explicitly

A created table sets `write.delete.mode`, `write.update.mode` and
`write.merge.mode` to `copy-on-write`, so Spark or Trino writing to it do
not switch to merge-on-read. `Delete` refuses a table whose
`write.delete.mode` is `merge-on-read`, naming the property: iceberg-go
would write delete files, and `Plan` refuses those. Tables created before
this release carry no such property; iceberg-go's default is copy-on-write.

## [0.3.1] - 2026-12-15

### Security: golang.org/x/net v0.64.0

The module requires `golang.org/x/net` v0.64.0, which fixes GO-2026-7051
(excessive CPU in IDNA processing, reached through `net/http`).

## [0.3.0] - 2026-12-14

### Added: `Table.Plan`, what a reader of a snapshot reads

`Table.Plan(ctx, opts...)` returns a `ReadPlan`: the snapshot id, the schema
that snapshot was written with (field ids included, so a renamed column still
matches its files), and the data files with their record counts and sizes. It
reads metadata only and opens no data file. `AtSnapshot(id)` and `AsOf(time)`
pick an older snapshot; a table with no snapshot plans to no file.

The files are read by whoever holds the plan, DuckDB's `read_parquet` in the
lake's query engine, and not by this module: handing Arrow from Go to DuckDB
was measured slower and, through its view API, wrong. A snapshot with delete
files is refused with `ErrDeleteFiles`, never planned as if the deletes were
not there, because a reader of the file list alone would count deleted rows.

### Added: `Table.Maintain`, the upkeep a table of small appends needs

A table the gateway appends to every minute gains a file, a manifest and a
snapshot a minute. `Table.Maintain(ctx, m)` runs, in this order and each on
what the step before left: compaction (`Compact`, toward `TargetFileSize`,
512 MiB unless the table says otherwise), the manifest rewrite
(`RewriteManifests`), snapshot expiry (`ExpireOlderThan`, keeping
`RetainLast`), and the removal of files no snapshot references
(`OrphansOlderThan`). `DefaultMaintenance()` is Iceberg's defaults: all four,
seven days, the last ten, orphans after three days. `DryRun` plans and
reports every step and changes nothing. The work is iceberg-go's; what this
module adds is what iceberg-go does not know about this writer:

- Compaction reads and rewrites the files once, and only its commit is
  retried: on a conflict the table is reloaded and the same result applied to
  the new base, with `Write`'s limits and backoff, so the files appended
  meanwhile stay. A compaction whose input another one already replaced gives
  up without an error, and says so in `MaintenanceReport.Skipped`. Its
  snapshot carries `brevis.maintenance=compact`.
- `KeepHistorySince` holds expiry: a batch key is found in the snapshots that
  exist, so a snapshot expired before its batch is replayed lets the replay
  land twice. The gateway sets it while a stream has an unresolved dead
  letter.
- `OrphansOlderThan` under 24 hours is refused: a writer puts its Parquet in
  the table before it commits, and a shorter age could remove it.

## [0.2.1] - 2026-12-14

### Changed: on iceberg-go v0.8.0, and Go 1.27

iceberg-go v0.8.0 takes a `context.Context` in `sql.NewCatalog`,
`Snapshot.Manifests` and `ManifestFile.Entries`, and its `DecimalTypeOf`
returns an error; the module follows, and the behavior is unchanged. The
module's `go` directive rises from 1.26.0 to 1.27.0, with every module of the
repository (iceberg-go v0.8.0 alone needs 1.26.3), so a consumer builds with
Go 1.27 or newer.

## [0.2.0] - 2026-12-14

### Added: `Table.Landed`, whether a batch key already landed

`Table.Landed(ctx, batchKey)` says whether a snapshot of the table carries the
`WriteOptions.BatchKey` a `Write` put in its summary (`brevis.batch-key`). It
is the question a writer that gave up on a commit asks before it calls the
batch lost: the catalog may have accepted the commit and only the answer
failed. The gateway's Iceberg sink asks it from `Reconcile`, so a batch that
did land does not go to the dead letter.

It reads metadata only, one table load and no data file, the same lookup the
commit retry already made. An empty key is an error, and so is a table that
cannot be loaded, because "I cannot tell" is not "it did not land"; a missing
table still matches `catalog.ErrNoSuchTable` through `errors.Is`.

## [0.1.0] - 2026-11-02

The first release: an append-only Iceberg destination for the SDK, in a
module of its own, `brevis.sh/brevis/sdk/iceberg`, on the published
`brevis.sh/brevis/sdk v0.88.0`. Everything below is what it does on day one,
in the order it was built.

### Added: the pruning case, and the destination in the SDK's documents

- `pruning-check.sh` builds a consumer that declares an `iceberg.Table` and
  measures it: 662 packages on go1.27, linux/amd64, cgo off, under a
  ceiling of 690, with no Google client and **no S3 backend** -- iceberg-go
  writes to S3 only through the consumer's blank import, and the case fails
  if the module ever imports it for everyone. The `files` control now also
  forbids Arrow and iceberg-go by name, at any size: 201 packages, clean.
- `docs/SDK_MATRIX.md` has the `iceberg.Table` row -- `Dedup` refused naming
  `Dedup` and `BatchKey`, `CreateTable` from `Schema`, `Preview` yes -- its
  column in the destinations table, its refusals and a point-by-point
  section. `docs/SDK_ARCHITECTURE.md` has the module in the package map,
  with the one sentence on why it is a module, next to otelmeter.
  `sdk/README.md` has an Iceberg section with the import, a `Catalog`, a
  `Table` and what it refuses.

### Added: integration against Postgres, S3 and a REST catalog, and DuckDB as the oracle

- `integration_test.go` runs the destination against the catalogs it will
  meet, each test behind its variable and skipped without it: the SQL
  catalog on Postgres with S3 (`BREVIS_ICEBERG_TEST_PG_DSN`,
  `BREVIS_ICEBERG_TEST_S3_ENDPOINT`), and REST through
  `apache/iceberg-rest-fixture` backed by the same S3
  (`BREVIS_ICEBERG_TEST_REST_URI`). Each one creates the table, replays a
  batch key and lands nothing, appends a second batch, and has two more
  writers on connections of their own land every batch: ten snapshots, the
  record count the sum. The compose file gains the `lake` profile with the
  fixture; CI runs both tests and fails if either skipped.
- A reader that is not iceberg-go reads what the destination wrote: the
  DuckDB CLI, pinned to 2.0.0 as the spike S2 measured, scans the table by
  its `metadata.json` path and has to find the row count and the
  `sum(quantity)` the SQL test left for it in `BREVIS_ICEBERG_TEST_ORACLE`.
  `.github/scripts/iceberg-oracle.sh` refuses to pass without that file,
  because a green oracle that read nothing is the defect the workflow's own
  comments warn about.
- Learned on the way, and now on `Catalog.Name`: in the SQL catalog the
  Name is also the `catalog_name` the tables are registered under in
  Postgres, so two processes that share a lake share the Name, and a
  different Name is a different catalog with no tables in it.

### Added: the commit, with the batch key and a retry

- Every snapshot this destination writes carries `brevis.batch-key`, the
  `WriteOptions.BatchKey`, and `brevis.sdk`, the writer, in its summary. A
  `Write` whose key already names a snapshot writes nothing and reports
  `Strategy: "already-committed"` with the rows that snapshot added and no
  `Objects`: a replay lands once, which is what the gateway's dead letter
  needs since `Dedup` is refused. The key is checked on every attempt, so
  a commit that landed and then failed to report is recognised by the
  retry instead of written twice.
- A conflicting commit is retried: the table is reloaded and the append
  redone, with backoff from 50 ms doubling to 2 s and jitter, up to
  `Table.CommitRetries` attempts (ten by default) within
  `Table.CommitWithin` (thirty seconds by default), both listed by
  `Configuration()` when set. Both forms the spike S3 measured count as a
  conflict -- iceberg-go's `ErrCommitFailed` and the raw
  `requirement failed` the catalogs raise before the compare-and-swap --
  and nothing else does: a refusal from the catalog is reported as it
  came, once. Two writers on one table in goroutines land every batch,
  under the race detector.

### Added: `iceberg.Table`, the destination

- `Table{Catalog, Namespace, Name, PartitionBy, CreateTable}` satisfies the
  SDK's `Writer`, `Locator` and `Configured`. `Write` refuses first, loads
  the table on every call, creates it when asked and missing, reconciles
  the batch against it, converts it in batches and appends them as one
  snapshot. The result carries the rows and the Parquet bytes from the
  snapshot's summary, the data files it added, `Strategy: "append"`,
  `Format: "parquet"` and whether the table is new. A `Write` with no rows
  creates the table if asked and appends nothing.
- A created table is format v2, `write.parquet.compression-codec = zstd`,
  `commit.retry.num-retries = 4`, partitioned by `day(PartitionBy)` when
  there is one, in a namespace created if missing. `CreateTable` is
  tri-state like BigQuery's: explicit first, then the engine's first run or
  its `create_table` parameter. Without `Schema`, creation is refused
  listing the batch's columns. On an existing table, `PartitionBy` has to
  be the table's own `day(column)` or it is refused saying what the table
  has; no `PartitionBy` makes no claim.
- Refusals, before a catalog opens: `Dedup` set to anything but none, a
  `Default` or a `Unique` on a declared column -- an Iceberg table has
  nothing that applies either -- and a `PartitionBy` set both on the Table
  and on the Target to different columns. `Evolve` is not an option here:
  the destination has no such field, and a divergence is `Reconcile`'s
  error, never an ALTER.
- `Locate()` is `iceberg://{catalog}/{namespace}/{table}`, a dotted
  namespace one segment, without opening anything. `Describe()` is
  `catalog.namespace.table`. `Configuration()` lists the catalog, its type,
  the server without userinfo, the warehouse, the table and the options,
  and never a DSN, a token, a credential or an IO key.
- The matrix row lives in the module's `capabilities_test.go`, since the
  SDK's cannot import a module that depends on it: Dedup refused naming
  `Dedup` and `BatchKey`, `CreateTable` from `Schema`, no `Evolve` field.
- Tested end to end without a service, through iceberg-go's filesystem
  catalog on a temporary directory handed over as `Conn`.

### Added: the catalog, REST and SQL on Postgres, opened once per process

- `Catalog{Name, Type, URI, Credential, Token, Warehouse, DSN, IO, Conn}`
  and `Open(ctx)`. `REST` goes through iceberg-go's client, which does the
  `/v1/config` handshake with the warehouse and carries the token or
  exchanges the credential; `SQL` goes through `database/sql` on pgx with
  the `postgres` dialect, and the catalog's own tables are created on first
  use. One catalog per `Name` per process, the way the SDK's Google clients
  are one per process: eight goroutines opening one name produce one
  handshake. The same `Name` with another configuration is refused naming
  the fields that differ and never their values. A failed open is not
  cached. `Conn` hands over an opened catalog and `Open` returns it as it is.
- The IO properties reach the catalog verbatim -- they are iceberg-go's keys,
  `s3.endpoint`, `s3.access-key-id`, `s3.region`, so there is no translation
  to lag behind -- with the warehouse alongside and nothing else: a DSN, a
  token or a credential is not a file IO property. A refusal names the
  field: a `Type` this destination does not open, a REST catalog without
  `URI`, a SQL catalog without `DSN`, a catalog without `Name`.
- The module now requires `github.com/jackc/pgx/v5`, at the version the
  published sdk already pins. The REST client brings `aws-sdk-go-v2` into
  the graph for its SigV4 option; the pruning case in CI will say what it
  weighs on a binary.

### Added: the asymmetric reconciliation, as a pure function

- `Reconcile` takes the table's schema, the batch and the write options and
  gives back the schema `Records` converts with: every table column in the
  table's order, typed as the consumer declared it when they did and as the
  table holds it when they did not, required where the table or the
  declaration says so. The rule is the SDK's 2.8: a field the table does not
  have is refused naming it, a table column the records do not carry stays
  null, incompatible types are refused naming the column and both types --
  the declaration against the table, and the table against what this
  destination writes -- and a required column no record carries is refused
  before a Parquet file with an all-null required column exists. A `Columns`
  entry the Transform chain did not produce is its own refusal, distinct
  from a table column nobody sent. No catalog, no context.

### Added: envelopes become Arrow batches, 65,536 rows at a time

- `Records` turns a `Write`'s envelopes into Arrow record batches in the
  declared schema's shape, `BatchRows` rows per batch, with one batch alive
  at a time: a million rows of ten columns go through with the heap under
  512 MB, and the test measures it. Every value is converted by the column's
  declared type and nothing else: `int64` takes an integer or an integral
  float, `numeric` takes plain decimal text with at most nine fractional
  digits or a number, `timestamp` takes RFC 3339 or a `time.Time`, `date`
  takes `YYYY-MM-DD` or a `time.Time`'s calendar day, `json` takes a document
  serialised or already serialised, `bytes` takes `[]byte` or standard
  base64. A value that does not fit is refused naming the record, the column,
  the declared type and what arrived; a number into a timestamp is refused
  rather than guessed between seconds and milliseconds. An absent or null
  value is null in a column that takes it, and a refusal in a required one.

### Added: the type map, as two pure functions

- `IcebergSchema` and `ArrowSchema` turn a declared `sdk.Schema` into the
  table's schema and the rows' in-memory shape: the same columns in the same
  order, field ids 1..n in that order, required where declared. One SDK type
  becomes one Iceberg type and one Arrow type, by a written table: `numeric`
  is `decimal(38, 9)`, `timestamp` is `timestamptz` in microseconds, `json`
  is the serialised document as a `string`. A type outside the table is
  refused naming the column and the type; a schema with no columns is
  refused before it becomes a table with none.
- The module requires `github.com/apache/iceberg-go v0.7.0`,
  `github.com/apache/arrow-go/v18 v18.8.0` and the published SDK.

### Added: the module

- `sdk/iceberg` exists, with its own `go.mod` and no code yet beyond the
  package's documentation. The boundary comes first because it is the
  decision: what this module will weigh must never reach `sdk/go.mod`.
- CI builds, vets, tests and lints it on every push that touches `sdk/`,
  with `CGO_ENABLED=0`, the way every image in this repository is built.
