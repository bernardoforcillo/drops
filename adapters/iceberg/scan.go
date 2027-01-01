// Package iceberg exposes Apache Iceberg scans as Drops row sources.
// It uses the Go Iceberg reader for snapshot selection, filtering,
// projection and delete handling, and streams Arrow batches to Drops.
package iceberg

import (
	"context"
	"errors"
	"iter"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go/table"

	"github.com/bernardoforcillo/drops"
)

// Catalog is the subset of an Iceberg catalog used to resolve a table.
type Catalog interface {
	LoadTable(context.Context, table.Identifier) (*table.Table, error)
}

// Source is reusable. FromCatalog resolves the table on every read;
// FromTable uses the supplied table's metadata.
type Source struct {
	load    func(context.Context) (*table.Table, error)
	options []table.ScanOption
}

var _ drops.RowSource = Source{}

// FromCatalog reads a named table using the caller's catalog and credentials.
func FromCatalog(catalog Catalog, id table.Identifier, opts ...table.ScanOption) Source {
	name := slices.Clone(id)
	return Source{
		load: func(ctx context.Context) (*table.Table, error) {
			if catalog == nil {
				return nil, errors.New("iceberg: missing catalog")
			}
			return catalog.LoadTable(ctx, slices.Clone(name))
		},
		options: slices.Clone(opts),
	}
}

// FromTable reads a previously loaded table.
func FromTable(t *table.Table, opts ...table.ScanOption) Source {
	return Source{
		load:    func(context.Context) (*table.Table, error) { return t, nil },
		options: slices.Clone(opts),
	}
}

// Rows streams the projected columns. Callers must close the cursor;
// drops.All, drops.One and drops.Each do this automatically.
func (s Source) Rows(ctx context.Context) (drops.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.load == nil {
		return nil, errors.New("iceberg: missing source")
	}
	t, err := s.load(ctx)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, errors.New("iceberg: missing table")
	}
	schema, records, err := t.Scan(s.options...).ToArrowRecords(ctx)
	if err != nil {
		return nil, err
	}
	return newRows(ctx, schema, records), nil
}

func newRows(ctx context.Context, schema *arrow.Schema, records iter.Seq2[arrow.RecordBatch, error]) *rows {
	fields := schema.Fields()
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.Name
	}
	next, stop := iter.Pull2(records)
	return &rows{ctx: ctx, names: names, next: next, stop: stop}
}
