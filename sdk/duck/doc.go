// Package duck runs SQL over Iceberg tables with DuckDB embedded in the
// process.
//
// THE GO SIDE PLANS AND DUCKDB READS. For each source, iceberg-go resolves a
// snapshot to its schema and its data files (iceberg.Table.Plan), and DuckDB
// reads those Parquet files itself with read_parquet, matching columns by
// Iceberg field id, so a column renamed after the file was written still
// reads. The result comes back as Arrow, through DuckDB's export of its own
// result chunks. No Go buffer is ever handed to C.
//
// The reverse split was measured on 2026-12-14 and lost: handing DuckDB an
// Arrow stream from Go (duckdb-go's RegisterView, DuckDB's arrow scan)
// returned WRONG RESULTS WITHOUT AN ERROR. DuckDB pushes projection and
// filters into the stream, the stream ignores them, and DuckDB reads the
// wrong column: a sum came back as the sum of another column read as int32.
// The stream could also be read once only, a self-join returning nothing, and
// it failed cgocheck2. Nothing in this package registers a stream.
//
// # Building
//
// cgo, and one build tag. duckdb-go builds its Arrow API only under its
// duckdb_arrow tag, so a program that imports this package builds with
//
//	CGO_ENABLED=1 go build -tags duckdb_arrow
//
// and without the tag the package does not compile, with an error that says
// so. The binary then links libstdc++, so its image is distroless/cc, not
// distroless/static.
//
// # Sessions
//
// A Session is one DuckDB database in memory with one connection, and each
// Source is a view in it: "bronze.events" is the schema bronze and the view
// events. A database of its own per session is what lets two sessions read
// two snapshots of the same table under the same name.
//
// Every session sets TimeZone to UTC before anything else. DuckDB stamps a
// timestamptz with the session's zone, the machine's by default, and
// iceberg-go takes UTC only.
package duck
