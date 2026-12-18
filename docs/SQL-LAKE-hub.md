# brevis-sql-lake

brevis-sql's models, built as Iceberg tables on a lake. The same
`models/`, the same headers and the same SQL as brevis-sql on Postgres; an
embedded DuckDB runs it and each model lands as an Iceberg table, in
dependency order. No warehouse, no Spark, no dbt: one Go binary.

```
models/silver/orders.sql  →  iceberg://lake/silver/orders   (incremental)
models/gold/revenue.sql   →  iceberg://lake/gold/revenue    (table)
                              ↑ the order is inferred from the SQL
```

```bash
docker run --rm \
  -v ./my-project:/project:ro \
  -e LAKE_DSN=postgres://user:pass@host:5432/catalog \
  -e AWS_ACCESS_KEY_ID -e AWS_SECRET_ACCESS_KEY -e AWS_REGION \
  brevissh/brevis-sql-lake:0.2.0 \
  build --project /project --connection lake
```

## Tags

| tag | what it is |
|---|---|
| `0.2.0` | this release, linux/amd64 and linux/arm64 |
| `latest` | the newest release; pin a version in production |

## Five commands

| command | what it does |
|---|---|
| `compile` | parses every model and resolves every edge, **connecting to nothing** |
| `graph` | prints the inferred edges |
| `build` | builds every model on the lake, in dependency order |
| `test` | runs every model's tests; each is a SELECT that must find nothing |
| `maintain` | compacts the models' tables and expires their old snapshots and files |

`--select orders+` narrows any of them to one model and everything
downstream of it. `--full-refresh` rebuilds the incremental models from
scratch.

## Maintenance

Every `table` build leaves a snapshot and the files it replaced, and every
incremental one adds small files: a lake built every hour grows for as long
as it is built. `maintain` is the gateway's `maintain` for the models'
tables. Schedule it as a step of its own, once a day, apart from the builds;
`--dry-run` says what it would do. It compacts, merges the manifests,
expires the snapshots older than 7 days beyond the last 10, and removes the
files no snapshot references once they are 3 days old. The connection's
`maintain:` block changes the ages, as Go durations:

```yaml
    maintain:
      expire_older_than: 72h   # 0 keeps every snapshot
      retain_last: 3
      orphans_older_than: 72h  # under 24h is refused
```

## The connection

A `dialect: lake` entry in the project's `brevis.yaml`. Its `catalog:` is
the gateway's `catalogs:` entry, field for field: `sql` (Postgres),
`sqlite` or `rest`. A credential is named by the variable that holds it;
a plain one written in the file is refused.

```yaml
connections:
  - name: lake
    dialect: lake
    extensions: /opt/duckdb/extensions
    catalog:
      type: sql
      dsn_from: LAKE_DSN
      warehouse: s3://my-bucket/lake
      io:
        s3.region: us-east-1
        s3.access-key-id_from: AWS_ACCESS_KEY_ID
        s3.secret-access-key_from: AWS_SECRET_ACCESS_KEY
```

`extensions: /opt/duckdb/extensions` is where this image keeps DuckDB's
`httpfs`, for its platform, pinned by sha256: a lake on S3 is read without
downloading anything at run time. A lake on a local volume (`warehouse:
file:///data/lake`) needs neither the extension nor a key.

## What a model can be

- `materialized: table` replaces its table in one Iceberg commit.
- `materialized: incremental` replaces only the rows whose `unique_key`
  arrived past the watermark (with `lookback`), in one copy-on-write
  commit. A build with nothing new commits nothing.
- `materialized: view` is refused: only DuckDB could read it.
- `functions/<schema>/<name>.sql` are DuckDB macros
  (`CREATE OR REPLACE MACRO`), run before every model.

Each model prints
`@brevis:{"type":"landed","target":"iceberg://lake/gold/revenue","rows":N}`,
which a Brevis workflow records. Run by the engine, a step retried in the
same run lands nothing twice.

## What it does not do yet

- **GCS** is refused; S3 and a local volume are read.
- An **incremental** model whose columns changed is not evolved: it is
  refused, naming what changed, and `--full-refresh` rebuilds it. A `table`
  model takes its query's new columns on its next build, and the earlier
  snapshots keep theirs.

## The image

`gcr.io/distroless/cc-debian12:nonroot`: no shell, a non-root user, glibc
and libstdc++ for the DuckDB the binary links. The source is
[brevis-sh/brevis](https://github.com/brevis-sh/brevis), under `sql/lake`.
MIT licensed.
