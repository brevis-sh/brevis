package gateway

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"
)

// Maintainer is a sink whose destination needs upkeep that serving does not
// do: an Iceberg table the gateway appends to every minute gains a file, a
// manifest and a snapshot a minute, and has to be compacted and its old
// snapshots expired.
//
// Optional, like Reconciler, and never called while the gateway serves: it is
// `gateway maintain`, a command a CronJob runs with the gateway's image and
// config. Upkeep reads and rewrites a table's files, which is I/O the process
// taking the traffic should not do, and with several replicas every one of
// them would do it at once.
type Maintainer interface {
	// Maintain does the upkeep and says, in one line, what it did.
	Maintain(ctx context.Context, req MaintainRequest) (report string, err error)
}

// MaintainRequest is one stream's upkeep.
type MaintainRequest struct {
	Stream string

	// DryRun asks for the report and no change.
	DryRun bool

	// KeepHistorySince is when the oldest batch of the stream's dead letter
	// that no resend delivered was buried; zero when there is none. While it
	// is set a sink must not expire history: a resend finds out whether its
	// batch already landed by looking for it there, and a batch whose trace
	// was expired lands twice.
	KeepHistorySince time.Time
}

// maintainMain is `gateway maintain [--stream <name>] [--dry-run] <config.yaml>`.
func maintainMain(ctx context.Context, args []string, o options, out io.Writer) error {
	usage := "usage: gateway maintain [--stream <name>] [--dry-run] <config.yaml>"
	fs := flag.NewFlagSet("maintain", flag.ContinueOnError)
	stream := fs.String("stream", "", "only this stream")
	dryRun := fs.Bool("dry-run", false, "say what would be done, and change nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New(usage)
	}
	cfg, err := Load(fs.Arg(0))
	if err != nil {
		return err
	}
	return maintain(ctx, cfg, o, *stream, *dryRun, out)
}

// maintain asks every stream's sink that is a Maintainer to do its upkeep,
// one line per stream. A stream that fails does not stop the others; the
// error after the lines names every one that did, and makes the exit
// non-zero.
func maintain(ctx context.Context, cfg *Config, o options, stream string, dryRun bool, out io.Writer) error {
	var errs []error
	found, maintained := false, 0
	for _, st := range cfg.Streams {
		if stream != "" && st.Name != stream {
			continue
		}
		found = true
		sink, ok := o.sinks[st.Name]
		if !ok {
			var err error
			if sink, err = o.build(ctx, st.Sink, st, cfg); err != nil {
				errs = append(errs, fmt.Errorf("stream %s: %w", st.Name, err))
				continue
			}
		}
		m, ok := sink.(Maintainer)
		if !ok {
			continue
		}
		maintained++
		hold, err := keepHistorySince(ctx, cfg, o.stores, st.Name)
		if err != nil {
			// Not knowing whether a batch may still be resent is not knowing
			// whether history can go, so the stream is left as it is.
			_, _ = fmt.Fprintf(out, "%s: %s: not maintained, the dead letter could not be read\n", st.Name, sink.Describe())
			errs = append(errs, fmt.Errorf("stream %s: reading the dead letter: %w", st.Name, err))
			continue
		}
		report, err := m.Maintain(ctx, MaintainRequest{Stream: st.Name, DryRun: dryRun, KeepHistorySince: hold})
		if err != nil {
			_, _ = fmt.Fprintf(out, "%s: %s: failed\n", st.Name, sink.Describe())
			errs = append(errs, fmt.Errorf("stream %s: %w", st.Name, err))
			continue
		}
		_, _ = fmt.Fprintf(out, "%s: %s: %s\n", st.Name, sink.Describe(), report)
	}
	if stream != "" && !found {
		return fmt.Errorf("the config has no stream %q", stream)
	}
	if maintained == 0 && len(errs) == 0 {
		_, _ = fmt.Fprintln(out, "nothing to maintain")
	}
	return errors.Join(errs...)
}

// keepHistorySince is the oldest buried_at among the stream's batches no
// resend delivered, the ones of its dead letter that name no stream
// included. A batch buried before rows said when holds history from the
// epoch: its time is unknown, not absent.
func keepHistorySince(ctx context.Context, cfg *Config, stores *Stores, stream string) (time.Time, error) {
	batches, err := listBuried(ctx, cfg, stores, stream)
	if err != nil {
		return time.Time{}, err
	}
	var hold time.Time
	for _, b := range batches {
		if b.Resent == resendDelivered {
			continue
		}
		at := b.At
		if at.IsZero() {
			at = time.Unix(0, 0).UTC()
		}
		if hold.IsZero() || at.Before(hold) {
			hold = at
		}
	}
	return hold, nil
}
