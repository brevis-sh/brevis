//go:build !duckdb_arrow

package duck

// duckdb-go builds the Arrow API this package reads results with only under
// its duckdb_arrow tag. Without the tag, this declaration is the build error,
// so the error says what to do instead of naming a missing function.
var _ int = "brevis.sh/brevis/sdk/duck: build with CGO_ENABLED=1 and -tags duckdb_arrow"
