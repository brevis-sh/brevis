// Command brevis-sql-lake builds a brevis-sql project on an Iceberg lake.
//
//	brevis-sql-lake compile --project .
//	brevis-sql-lake graph   --project .
//	brevis-sql-lake build   --project . --connection lake
//	brevis-sql-lake test    --project . --connection lake
//	brevis-sql-lake maintain --project . --connection lake
//
// The same models/ as brevis-sql, the same headers; the connection is a
// `dialect: lake` entry of the project's brevis.yaml. Its own binary because
// it carries DuckDB, through cgo, and brevis-sql does not.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	_ "github.com/apache/iceberg-go/io/gocloud/s3" // a warehouse on S3
	_ "modernc.org/sqlite"                         // the "sqlite" driver a SQLite catalog opens

	"brevis.sh/brevis/sql/internal/dialect/postgres"
	"brevis.sh/brevis/sql/internal/project"
	"brevis.sh/brevis/sql/lake"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "brevis-sql-lake:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		usage(os.Stderr)
		return fmt.Errorf("say which command")
	}
	cmd, rest := args[0], args[1:]
	if cmd == "--help" || cmd == "-h" || cmd == "help" {
		usage(out)
		return nil
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	root := fs.String("project", ".", "the directory holding models/ and brevis.yaml")
	sel := fs.String("select", "", "one model, or `model+` for it and everything downstream")
	conn := fs.String("connection", "", "the `dialect: lake` connection in brevis.yaml (build, test, maintain)")
	full := fs.Bool("full-refresh", false, "rebuild every incremental model from scratch (build)")
	dryRun := fs.Bool("dry-run", false, "say what maintain would do, and change nothing (maintain)")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	switch cmd {
	case "compile", "graph", "build", "test", "maintain":
	default:
		usage(os.Stderr)
		return fmt.Errorf("%q is not a command", cmd)
	}

	// Read as Postgres reads it: DuckDB folds an unquoted name the same way.
	p, err := project.Load(*root, postgres.Dialect{}.Name())
	if err != nil {
		return err
	}
	order, err := p.Select(*sel)
	if err != nil {
		return err
	}

	switch cmd {
	case "compile":
		_, _ = fmt.Fprintf(out, "%d models, %d to build\n", len(p.Models), len(order))
		for _, ref := range order {
			m := p.Models[ref]
			_, _ = fmt.Fprintf(out, "  %-34s %-11s %d test(s)\n", ref, m.Materialized, len(m.Tests))
		}
		return nil
	case "graph":
		for _, ref := range order {
			_, _ = fmt.Fprintln(out, ref)
			for _, d := range p.Edges[ref] {
				_, _ = fmt.Fprintf(out, "  ├─ %s\n", d)
			}
			for _, s := range p.Sources[ref] {
				_, _ = fmt.Fprintf(out, "  └─ %s (source)\n", s)
			}
		}
		return nil
	}

	if *conn == "" {
		return fmt.Errorf("%s needs --connection, the name of a `dialect: lake` entry in brevis.yaml", cmd)
	}
	c, err := lake.LoadConnection(filepath.Join(*root, "brevis.yaml"), *conn)
	if err != nil {
		return err
	}
	if cmd == "test" {
		return runTests(out, c, p, order)
	}
	if cmd == "maintain" {
		done, err := lake.Maintain(context.Background(), c, p, order, *dryRun)
		// REPORTED EVEN WHEN ONE FAILED: the others were maintained.
		for _, m := range done {
			_, _ = fmt.Fprintf(out, "  %-34s %s: %s\n", m.Ref, m.Target, m.Report)
		}
		return err
	}
	res, err := lake.Build(context.Background(), c, p, order, lake.Options{FullRefresh: *full})
	// REPORTED EVEN WHEN IT FAILED: the models before the failure did land.
	marks := map[string]string{}
	for _, b := range res.Built {
		_, _ = fmt.Fprintf(out, "  %-34s %-11s %s\n", b.Ref, b.Kind, b.Took.Round(time.Millisecond))
		_, _ = fmt.Fprintln(out, landedLine(b.Target, b.Rows))
		if b.Watermark != "" {
			marks[b.Ref] = b.Watermark
		}
	}
	// brevis-sql's context line, after the landings and only when there is
	// a watermark: an empty object would clear what an earlier run published.
	if len(marks) > 0 {
		_, _ = fmt.Fprintln(out, contextLine(marks))
	}
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "%d models built on the lake %s\n", len(res.Built), *conn)
	return nil
}

// landedLine is brevis-sql's: how a step tells the engine what it wrote, on
// one line, marshalled so a name cannot break it.
//
//	@brevis:{"type":"landed","target":"iceberg://lake/silver/orders","rows":48213}
func landedLine(target string, rows *int64) string {
	encoded, err := json.Marshal(struct {
		Type   string `json:"type"`
		Target string `json:"target"`
		Rows   *int64 `json:"rows,omitempty"`
	}{"landed", target, rows})
	if err != nil {
		return "# brevis-sql-lake could not encode a landing for " + target
	}
	return "@brevis:" + string(encoded)
}

// runTests is brevis-sql's report: a failure names the model, the column and
// a row, with the query to paste into a console, and any failure is a
// non-zero exit so the step that ran it fails.
func runTests(out io.Writer, c lake.Connection, p *project.Project, order []string) error {
	res, err := lake.Test(context.Background(), c, p, order)
	if err != nil {
		return err
	}
	for _, f := range res.Failed {
		example := ""
		if f.Value != "" {
			example = fmt.Sprintf("  e.g. %q", f.Value)
		}
		_, _ = fmt.Fprintf(out, "FAIL  %-30s %-16s %-20s %d row(s)%s\n", f.Model, f.Kind, f.Column, f.Rows, example)
		_, _ = fmt.Fprintf(out, "      %s\n", f.Count)
	}
	if len(res.Failed) > 0 {
		return fmt.Errorf("%d of %d tests failed", len(res.Failed), res.Ran)
	}
	_, _ = fmt.Fprintf(out, "%d tests passed on the lake %s\n", res.Ran, c.Catalog.Name)
	return nil
}

// contextLine is brevis-sql's: the incremental models' new watermarks, keyed
// by model, for the steps below.
//
//	@brevis:{"type":"context","value":{"silver.orders":"2026-03-11T04:00:00Z"}}
func contextLine(marks map[string]string) string {
	encoded, err := json.Marshal(struct {
		Type  string            `json:"type"`
		Value map[string]string `json:"value"`
	}{"context", marks})
	if err != nil {
		return "# brevis-sql-lake could not encode the watermarks"
	}
	return "@brevis:" + string(encoded)
}

func usage(w io.Writer) {
	_, _ = fmt.Fprint(w, `usage: brevis-sql-lake <command> [flags]

commands:
  compile   read every model and the order, connecting to nothing
  graph     print the order with each model's models and sources
  build     build the models on the lake
  test      run every model's tests; each one is a SELECT that must find nothing
  maintain  compact the models' tables and expire their old snapshots and files

flags:
  --project DIR      the directory holding models/ and brevis.yaml (default .)
  --select MODEL     one model, or MODEL+ for it and everything downstream
  --connection NAME  the dialect: lake connection in brevis.yaml   (build, test, maintain)
  --full-refresh     rebuild every incremental model from scratch   (build)
  --dry-run          say what would be done, and change nothing     (maintain)
`)
}
