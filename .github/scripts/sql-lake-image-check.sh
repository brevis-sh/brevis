#!/usr/bin/env bash
# brevis-sql-lake's image builds a project on S3, reading back what it landed.
#
# Usage: sql-lake-image-check.sh <image>
#
# WHY THIS AND NOT `compile --project /nope`: that proves the binary starts,
# and the image's reason to exist is the httpfs it carries for S3. A wrong
# platform directory, a file that is not the one DuckDB signed, or a libstdc++
# the base image lacks all start fine and fail at the first read on S3. So the
# check is a real build: `silver` lands 7,000 rows on an S3 and `gold` reads
# them back from there, through httpfs, as the release would be used.
#
# On the release's runner, natively: an amd64 image run under emulation (an
# Apple Silicon laptop) fails DuckDB's signature check on httpfs while the
# same image passes natively, so run it on the image's own architecture.
set -euo pipefail

image="${1:?usage: sql-lake-image-check.sh <image>}"
tag="sql-lake-check-$$"
dir="$(mktemp -d)"
cleanup() {
  docker rm -f "$tag-s3" >/dev/null 2>&1 || true
  docker network rm "$tag" >/dev/null 2>&1 || true
  rm -rf "$dir"
}
trap cleanup EXIT

mkdir -p "$dir/project/models/silver" "$dir/project/models/gold" "$dir/catalog"
# The image runs as nonroot; the catalog is a SQLite file it must write.
chmod 777 "$dir/catalog"
cat > "$dir/project/brevis.yaml" <<EOF
connections:
  - name: lake
    dialect: lake
    extensions: /opt/duckdb/extensions
    catalog:
      type: sqlite
      dsn_from: LAKE_DSN
      warehouse: s3://lake-image/check
      io:
        s3.endpoint: http://$tag-s3:9090
        s3.region: us-east-1
        s3.force-virtual-addressing: "false"
        s3.access-key-id_from: AWS_ACCESS_KEY_ID
        s3.secret-access-key_from: AWS_SECRET_ACCESS_KEY
EOF
cat > "$dir/project/models/silver/by_sku.sql" <<'EOF'
/* brevis
materialized: table
*/
SELECT 'W-' || (i % 7)::VARCHAR AS sku, 1 AS n FROM range(7000) t(i)
EOF
cat > "$dir/project/models/gold/skus.sql" <<'EOF'
/* brevis
materialized: table
*/
SELECT count(DISTINCT sku) AS skus, sum(n) AS orders FROM silver.by_sku
EOF

# The same S3 the tests use (docker-compose.drivers.yml), on a network of its
# own so the image reaches it by name.
docker network create "$tag" >/dev/null
docker run -d --name "$tag-s3" --network "$tag" \
  -e COM_ADOBE_TESTING_S3MOCK_STORE_INITIAL_BUCKETS=lake-image \
  adobe/s3mock:5.2.3 >/dev/null

# s3mock is a JVM that takes seconds to listen, and has no curl to probe it
# with; the build itself is the probe, retried while S3 is not there yet.
built=0
for _ in $(seq 1 30); do
  rm -f "$dir/catalog/catalog.db"
  if out=$(docker run --rm --network "$tag" \
      -v "$dir/project:/project:ro" -v "$dir/catalog:/catalog" \
      -e LAKE_DSN=file:/catalog/catalog.db \
      -e AWS_ACCESS_KEY_ID=brevis -e AWS_SECRET_ACCESS_KEY=brevis-secret -e AWS_REGION=us-east-1 \
      "$image" build --project /project --connection lake 2>&1); then
    built=1
    break
  fi
  if ! echo "$out" | grep -qiE 'connection refused|no such host|dial tcp'; then
    echo "$out"
    echo "::error::$image did not build the project on S3"
    exit 1
  fi
  sleep 2
done

echo "$out"
if [ "$built" != 1 ]; then
  echo "::error::the S3 for the check never answered"
  exit 1
fi
for want in '"target":"iceberg://lake/silver/by_sku","rows":7000}' \
            '"target":"iceberg://lake/gold/skus","rows":1}'; do
  if ! echo "$out" | grep -qF "$want"; then
    echo "::error::$image built, and its output has no $want"
    exit 1
  fi
done
echo "✅ $image builds on S3 and reads back through its httpfs"
