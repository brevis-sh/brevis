package iceberg

import (
	"context"
	"errors"
	"fmt"
)

// Landed says whether a snapshot of the table carries batchKey, the
// WriteOptions.BatchKey a Write put in its summary. It is the question a
// writer that gave up on a commit asks before calling the batch lost: the
// catalog may have accepted it and the answer been what failed.
//
// Metadata only, like the retry in commit: one table load, no data file
// read. An empty key, or a table that cannot be loaded, is an error and not
// false, because "I cannot tell" is not "it did not land". A missing table
// still matches catalog.ErrNoSuchTable through errors.Is.
func (t Table) Landed(ctx context.Context, batchKey string) (bool, error) {
	if batchKey == "" {
		return false, errors.New("iceberg: Landed needs a batch key: a snapshot without one names no batch")
	}
	if err := t.check(); err != nil {
		return false, err
	}
	cat, err := t.Catalog.Open(ctx)
	if err != nil {
		return false, err
	}
	tbl, err := cat.LoadTable(ctx, t.identifier())
	if err != nil {
		return false, fmt.Errorf("iceberg: loading %s: %w", t.Describe(), err)
	}
	return committed(tbl, batchKey) != nil, nil
}
