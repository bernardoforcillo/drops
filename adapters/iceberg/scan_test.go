package iceberg_test

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog/hadoop"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/adapters/iceberg"
	"github.com/bernardoforcillo/drops/olap"
)

func localCatalog(t *testing.T) *hadoop.Catalog {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	t.Chdir(dir)
	registry := iceio.NewRegistry()
	// The catalog parses absolute Windows drive paths as URI schemes.
	if drive := filepath.VolumeName(dir); drive != "" {
		registry.MustRegister(strings.ToLower(strings.TrimSuffix(drive, ":")), func(context.Context, *url.URL, map[string]string) (iceio.IO, error) {
			return iceio.LocalFS{}, nil
		})
	}
	cat, err := hadoop.NewCatalog(ctx, "local", "warehouse", nil, hadoop.WithIORegistry(registry))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cat.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := cat.CreateNamespace(ctx, table.Identifier{"sales"}, nil); err != nil {
		t.Fatal(err)
	}
	return cat
}

func TestLocalScan(t *testing.T) {
	ctx := context.Background()
	cat := localCatalog(t)
	id := table.Identifier{"sales", "orders"}
	schema := ice.NewSchema(0,
		ice.NestedField{ID: 1, Name: "region", Type: ice.PrimitiveTypes.String, Required: true},
		ice.NestedField{ID: 2, Name: "amount", Type: ice.PrimitiveTypes.Int64},
	)
	orders, err := cat.CreateTable(ctx, id, schema)
	if err != nil {
		t.Fatal(err)
	}
	source := iceberg.FromCatalog(cat, id, table.WithArrowBatchSize(1))
	if _, err := drops.One[int64](ctx, iceberg.FromTable(orders, table.WithSelectedFields("amount"))); !errors.Is(err, drops.ErrNoRows) {
		t.Fatal(err)
	}
	fields, err := table.SchemaToArrowSchema(orders.Schema(), nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	builder := array.NewRecordBuilder(memory.DefaultAllocator, fields)
	defer builder.Release()
	builder.Field(0).(*array.StringBuilder).AppendValues([]string{"IT", "FR", "IT"}, nil)
	builder.Field(1).(*array.Int64Builder).AppendValues([]int64{3, 0, 7}, []bool{true, false, true})
	rec := builder.NewRecordBatch()
	defer rec.Release()
	reader, err := array.NewRecordReader(fields, []arrow.RecordBatch{rec})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Release()
	if _, err := orders.Append(ctx, reader, nil); err != nil {
		t.Fatal(err)
	}
	type order struct {
		Region string
		Amount sql.NullInt64
	}
	groups, err := olap.GroupBy(ctx, olap.FromRows[order](source), func(o order) string { return o.Region }, func(total *int64, o order) error {
		if o.Amount.Valid {
			*total += o.Amount.Int64
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].Key != "IT" || groups[0].Value != 10 || groups[1].Key != "FR" || groups[1].Value != 0 {
		t.Fatal(groups)
	}
	selected := iceberg.FromCatalog(cat, id, table.WithSelectedFields("amount"), table.WithRowFilter(ice.GreaterThan(ice.Reference("amount"), int64(3))))
	result, err := drops.One[int64](ctx, selected)
	if err != nil || result != 7 {
		t.Fatal(result, err)
	}
}
