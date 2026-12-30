package iceberg_test

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	ice "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bernardoforcillo/drops/adapters/iceberg"
	"github.com/bernardoforcillo/drops/olap"
	"github.com/bernardoforcillo/drops/pg"
	"github.com/bernardoforcillo/drops/stdlib"
)

func TestPostgresIcebergRevenue(t *testing.T) {
	dsn := os.Getenv("DROPS_PG_DSN")
	if dsn == "" {
		t.Skip("set DROPS_PG_DSN for the cross-source test")
	}
	ctx := context.Background()
	cat := localCatalog(t)
	id := table.Identifier{"sales", "customers"}
	customers, err := cat.CreateTable(ctx, id, ice.NewSchema(0,
		ice.NestedField{ID: 1, Name: "id", Type: ice.PrimitiveTypes.Int64, Required: true},
		ice.NestedField{ID: 2, Name: "country", Type: ice.PrimitiveTypes.String, Required: true},
		ice.NestedField{ID: 3, Name: "active", Type: ice.PrimitiveTypes.Bool, Required: true},
	))
	if err != nil {
		t.Fatal(err)
	}
	fields, err := table.SchemaToArrowSchema(customers.Schema(), nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	builder := array.NewRecordBuilder(memory.DefaultAllocator, fields)
	defer builder.Release()
	builder.Field(0).(*array.Int64Builder).AppendValues([]int64{1, 2, 3, 4, 5}, nil)
	builder.Field(1).(*array.StringBuilder).AppendValues([]string{"IT", "FR", "IT", "UK", "DE"}, nil)
	builder.Field(2).(*array.BooleanBuilder).AppendValues([]bool{true, true, true, false, true}, nil)
	rec := builder.NewRecordBatch()
	defer rec.Release()
	reader, err := array.NewRecordReader(fields, []arrow.RecordBatch{rec})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Release()
	if _, err := customers.Append(ctx, reader, nil); err != nil {
		t.Fatal(err)
	}
	active := iceberg.FromCatalog(cat, id, table.WithSelectedFields("id", "country"), table.WithRowFilter(ice.EqualTo(ice.Reference("active"), true)))

	raw, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	db := pg.New(stdlib.New(raw))
	err = db.InTx(ctx, func(tx *pg.DB) error {
		if _, err := tx.Exec(ctx, "CREATE TEMP TABLE revenue_orders (customer_id bigint, amount_cents bigint) ON COMMIT DROP"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO revenue_orders VALUES (1, 200), (2, 500), (3, 300), (4, 800), (5, 50), (NULL, 900), (6, 1000)"); err != nil {
			return err
		}
		orders := pg.NewTable("revenue_orders")
		customerID := pg.Add(orders, pg.BigInt("customer_id"))
		amount := pg.Add(orders, pg.BigInt("amount_cents"))
		query := tx.Select(customerID, amount).From(orders)
		type order struct {
			CustomerID *int64 `drop:"customer_id"`
			Amount     int64  `drop:"amount_cents"`
		}
		type customer struct {
			ID      int64
			Country string
		}
		type sale struct {
			Country string
			Amount  int64
		}
		join := olap.Join[order, customer, int64, sale]{
			LeftKey: func(row order) (int64, bool) {
				if row.CustomerID == nil {
					return 0, false
				}
				return *row.CustomerID, true
			},
			RightKey: func(row customer) (int64, bool) { return row.ID, true },
			Project:  func(o order, c *customer) sale { return sale{c.Country, o.Amount} },
		}
		input := join.Stream(olap.FromRows[order](query), olap.FromRows[customer](active))
		plan := olap.Plan[sale, string, int64]{
			Key: func(s sale) string { return s.Country },
			Add: func(sum *int64, s sale) error { *sum += s.Amount; return nil },
			Compare: func(a, b olap.Group[string, int64]) int {
				if byAmount := cmp.Compare(b.Value, a.Value); byAmount != 0 {
					return byAmount
				}
				return cmp.Compare(a.Key, b.Key)
			},
			Limit: 10,
		}
		want := []olap.Group[string, int64]{{Key: "FR", Value: 500}, {Key: "IT", Value: 500}, {Key: "DE", Value: 50}}
		dir := t.TempDir()
		for _, budget := range []olap.Budget{{}, {MemoryBytes: 64 << 20, SpillDir: dir}, {MemoryBytes: 384, SpillDir: dir}} {
			plan.Budget = budget
			got, report, err := plan.Analyze(ctx, input)
			if err != nil {
				return err
			}
			if !slices.Equal(got, want) {
				t.Errorf("budget %+v: %v", budget, got)
			}
			if budget.MemoryBytes > 0 && report.PeakMemoryBytes > budget.MemoryBytes {
				t.Error(report)
			}
			if budget.MemoryBytes == 384 && report.PeakDiskBytes == 0 {
				t.Error("expected disk spill")
			}
			t.Logf("budget %d, peak memory %d, peak disk %d, operators %+v", budget.MemoryBytes, report.PeakMemoryBytes, report.PeakDiskBytes, report.Operators)
		}
		plan.Budget = olap.Budget{MemoryBytes: 384}
		if got, err := plan.Run(ctx, input); !errors.Is(err, olap.ErrMemoryBudget) || got != nil {
			t.Errorf("expected budget error, got %v %v", got, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
