//go:build duckdb_arrow

package duck

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"maps"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/duckdb/duckdb-go/v2"
)

// Options configure one session's DuckDB. The zero value is DuckDB's
// defaults.
type Options struct {
	// MemoryLimit is DuckDB's memory_limit: "4GB". Empty is DuckDB's
	// default, 80% of the machine's memory, and it is per session: two
	// sessions at once may each take that much.
	MemoryLimit string

	// Threads is DuckDB's threads. Zero is DuckDB's default, every core.
	Threads int

	// TempDirectory is where DuckDB spills what does not fit MemoryLimit.
	// Empty is DuckDB's default, and a database in memory then spills
	// nowhere: a query that does not fit fails.
	TempDirectory string
}

// A Session is one DuckDB database in memory, with one connection and a
// view per Source. It is not safe for concurrent use; open one per
// goroutine.
type Session struct {
	connector *duckdb.Connector
	conn      driver.Conn
	arrow     *duckdb.Arrow
	snapshots map[string]int64
}

// Open plans every source and opens a DuckDB that reads them by name.
//
// The sources are planned before DuckDB opens: a name that is refused, a
// table that is missing or one with delete files (iceberg.ErrDeleteFiles)
// fails here, before any SQL runs.
func Open(ctx context.Context, opt Options, sources ...Source) (*Session, error) {
	if opt.Threads < 0 {
		return nil, fmt.Errorf("duck: Options.Threads is %d; zero is every core", opt.Threads)
	}
	if err := checkNames(sources); err != nil {
		return nil, err
	}

	var statements []string
	snapshots := make(map[string]int64, len(sources))
	for _, src := range sources {
		plan, err := src.Table.Plan(ctx, src.At...)
		if err != nil {
			return nil, fmt.Errorf("duck: Source %q: %w", src.Name, err)
		}
		view, err := viewOf(src.Name, plan)
		if err != nil {
			return nil, err
		}
		statements = append(statements, view...)
		snapshots[src.Name] = plan.SnapshotID
	}

	settings := settingsOf(opt)
	connector, err := duckdb.NewConnector("", func(ex driver.ExecerContext) error {
		for _, s := range settings {
			if _, err := ex.ExecContext(ctx, s.statement, nil); err != nil {
				return fmt.Errorf("duck: %s: %w", s.field, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("duck: opening DuckDB: %w", err)
	}
	conn, err := connector.Connect(ctx)
	if err != nil {
		return nil, errors.Join(err, connector.Close())
	}
	ar, err := duckdb.NewArrowFromConn(conn)
	if err != nil {
		return nil, errors.Join(err, conn.Close(), connector.Close())
	}

	s := &Session{connector: connector, conn: conn, arrow: ar, snapshots: snapshots}
	for _, st := range statements {
		if err := s.Exec(ctx, st); err != nil {
			return nil, errors.Join(fmt.Errorf("duck: making the sources readable: %w", err), s.Close())
		}
	}
	return s, nil
}

type setting struct{ field, statement string }

// settingsOf is what every connection runs first. TimeZone leads: DuckDB
// stamps a timestamptz with the session's zone, and iceberg-go takes UTC
// only. Nothing is installed or loaded from the network behind a query.
func settingsOf(opt Options) []setting {
	out := []setting{
		{"TimeZone", "SET TimeZone = 'UTC'"},
		{"autoinstall", "SET autoinstall_known_extensions = false"},
		{"autoload", "SET autoload_known_extensions = false"},
	}
	if opt.MemoryLimit != "" {
		out = append(out, setting{"Options.MemoryLimit", "SET memory_limit = " + literal(opt.MemoryLimit)})
	}
	if opt.Threads > 0 {
		out = append(out, setting{"Options.Threads", fmt.Sprintf("SET threads = %d", opt.Threads)})
	}
	if opt.TempDirectory != "" {
		out = append(out, setting{"Options.TempDirectory", "SET temp_directory = " + literal(opt.TempDirectory)})
	}
	return out
}

// Exec runs a statement that returns nothing: CREATE TEMP TABLE, SET.
func (s *Session) Exec(ctx context.Context, statement string) error {
	_, err := s.conn.(driver.ExecerContext).ExecContext(ctx, statement, nil)
	return err
}

// Query runs a query and returns its rows as Arrow, read from DuckDB's own
// result chunks.
//
// The reader is valid until the session closes, and each batch's buffers
// are C memory freed with the batch: a value kept after the batch is
// released, such as a string from (*array.String).Value, has to be copied
// first (strings.Clone).
func (s *Session) Query(ctx context.Context, query string) (array.RecordReader, error) {
	return s.arrow.QueryContext(ctx, query)
}

// Snapshots is the snapshot each source was read at, by name. Zero is a
// table that had none.
func (s *Session) Snapshots() map[string]int64 { return maps.Clone(s.snapshots) }

// Close closes the connection and the database, and with them every reader
// Query returned.
func (s *Session) Close() error {
	return errors.Join(s.conn.Close(), s.connector.Close())
}
