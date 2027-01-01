package drops_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/cache/memory"
	"github.com/bernardoforcillo/drops/clickhouse"
	"github.com/bernardoforcillo/drops/dropstest"
	"github.com/bernardoforcillo/drops/engine"
	"github.com/bernardoforcillo/drops/mysql"
	"github.com/bernardoforcillo/drops/pg"
	"github.com/bernardoforcillo/drops/sqlite"
)

type cachedRow struct {
	ID int64 `drop:"id"`
}

func resultCache(t *testing.T) *engine.ResultCache {
	m := memory.New(memory.Options{})
	t.Cleanup(func() { _ = m.Close() })
	return engine.NewResultCache(m, time.Minute)
}

// The tenant reaches a statement while it is being resolved. A cache key
// taken any earlier is one key for all of them.
func TestCachedSelectKeepsTenantsApart(t *testing.T) {
	results := resultCache(t)
	type reader func(ctx context.Context) error
	for name, build := range map[string]func(*dropstest.Driver) map[string]reader{
		"pg": func(drv *dropstest.Driver) map[string]reader {
			tbl := pg.NewTable("docs")
			pg.Add(tbl, pg.BigInt("id"))
			tbl.ContextFilter(pg.TenantFilter(pg.Add(tbl, pg.BigInt("tenantId").NotNull())))
			sel := func() *pg.SelectBuilder {
				return pg.New(drv).Select(tbl.Col("id")).From(tbl).Cached(results.Namespace("pg"))
			}
			return map[string]reader{
				"All":   func(ctx context.Context) error { var out []cachedRow; return sel().All(ctx, &out) },
				"One":   func(ctx context.Context) error { var out cachedRow; return sel().One(ctx, &out) },
				"Count": func(ctx context.Context) error { _, err := sel().Count(ctx); return err },
			}
		},
		"mysql": func(drv *dropstest.Driver) map[string]reader {
			tbl := mysql.NewTable("docs")
			mysql.Add(tbl, mysql.BigInt("id"))
			tbl.ContextFilter(mysql.TenantFilter(mysql.Add(tbl, mysql.BigInt("tenantId").NotNull())))
			sel := func() *mysql.SelectBuilder {
				return mysql.New(drv).Select(tbl.Col("id")).From(tbl).Cached(results.Namespace("mysql"))
			}
			return map[string]reader{
				"All": func(ctx context.Context) error { var out []cachedRow; return sel().All(ctx, &out) },
				"One": func(ctx context.Context) error { var out cachedRow; return sel().One(ctx, &out) },
			}
		},
		"sqlite": func(drv *dropstest.Driver) map[string]reader {
			tbl := sqlite.NewTable("docs")
			sqlite.Add(tbl, sqlite.BigInt("id"))
			tbl.ContextFilter(sqlite.TenantFilter(sqlite.Add(tbl, sqlite.BigInt("tenantId").NotNull())))
			sel := func() *sqlite.SelectBuilder {
				return sqlite.New(drv).Select(tbl.Col("id")).From(tbl).Cached(results.Namespace("sqlite"))
			}
			return map[string]reader{
				"All": func(ctx context.Context) error { var out []cachedRow; return sel().All(ctx, &out) },
				"One": func(ctx context.Context) error { var out cachedRow; return sel().One(ctx, &out) },
			}
		},
		"clickhouse": func(drv *dropstest.Driver) map[string]reader {
			tbl := clickhouse.NewTable("docs")
			clickhouse.Add(tbl, clickhouse.Int64("id"))
			tbl.ContextFilter(clickhouse.TenantFilter(clickhouse.Add(tbl, clickhouse.Int64("tenantId"))))
			sel := func() *clickhouse.SelectBuilder {
				return clickhouse.New(drv).Select(tbl.Col("id")).From(tbl).Cached(results.Namespace("clickhouse"))
			}
			return map[string]reader{
				"All":   func(ctx context.Context) error { var out []cachedRow; return sel().All(ctx, &out) },
				"One":   func(ctx context.Context) error { var out cachedRow; return sel().One(ctx, &out) },
				"Count": func(ctx context.Context) error { _, err := sel().Count(ctx); return err },
			}
		},
	} {
		drv := dropstest.New().AlwaysRows([]string{"id"}, []any{int64(1)})
		for method, read := range build(drv) {
			drv.Reset()
			drv.AlwaysRows([]string{"id"}, []any{int64(1)})
			for i := 0; i < 2; i++ {
				for _, tenant := range []int64{1, 2} {
					ctx := context.Background()
					ctx = pg.WithTenant(ctx, tenant)
					ctx = mysql.WithTenant(ctx, tenant)
					ctx = sqlite.WithTenant(ctx, tenant)
					ctx = clickhouse.WithTenant(ctx, tenant)
					if err := read(ctx); err != nil {
						t.Fatalf("%s %s: %v", name, method, err)
					}
				}
			}
			if got := len(drv.Statements()); got != 2 {
				t.Errorf("%s %s: %d statements for two tenants asking twice, want 2: %v", name, method, got, drv.SQL())
			}
			if err := read(context.Background()); err == nil {
				t.Errorf("%s %s: answered without a tenant", name, method)
			}
		}
	}
}

// A statement that locks rows is asked for its locks.
func TestCachedSelectStillLocks(t *testing.T) {
	results := resultCache(t)
	drv := dropstest.New().AlwaysRows([]string{"id"}, []any{int64(1)})
	p, m := pg.NewTable("t"), mysql.NewTable("t")
	pg.Add(p, pg.BigInt("id"))
	mysql.Add(m, mysql.BigInt("id"))
	for i := 0; i < 2; i++ {
		var out []cachedRow
		if err := pg.New(drv).Select().From(p).ForUpdate().Cached(results).All(context.Background(), &out); err != nil {
			t.Fatal(err)
		}
		if err := mysql.New(drv).Select().From(m).ForShare().Cached(results).All(context.Background(), &out); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(drv.Statements()); got != 4 {
		t.Errorf("%d statements, want 4", got)
	}
}

type cappedOwner struct {
	ID   int64        `drop:"id"`
	Docs []cachedRow2 `dropRel:"docs"`
}

type cachedRow2 struct {
	ID    int64 `drop:"id"`
	Owner int64 `drop:"owner"`
}

// A capped relation counts only rows the request may see, and a
// caller's OR cannot step around the filter.
func TestCappedRelationIsScoped(t *testing.T) {
	check := func(name string, drv *dropstest.Driver, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		last := drv.Last()
		inner, _, _ := strings.Cut(last.SQL, ") AS _ranked")
		if strings.Contains(name, "indexed") == strings.Contains(inner, "ROW_NUMBER") {
			t.Errorf("%s took the other form: %s", name, last.SQL)
		}
		if !strings.Contains(inner, "tenantId") || !strings.Contains(inner, "(a = 1 OR b = 2)") {
			t.Errorf("%s: %s", name, last.SQL)
		}
		found := false
		for _, a := range last.Args {
			found = found || a == any(int64(5))
		}
		if !found {
			t.Errorf("%s: the tenant is not bound: %v", name, last.Args)
		}
	}
	{
		owners, docs := mysql.NewTable("owners"), mysql.NewTable("docs")
		id := mysql.Add(owners, mysql.BigInt("id").PrimaryKey())
		mysql.Add(docs, mysql.BigInt("id").PrimaryKey())
		fk := mysql.Add(docs, mysql.BigInt("owner").NotNull())
		docs.ContextFilter(mysql.TenantFilter(mysql.Add(docs, mysql.BigInt("tenantId").NotNull())))
		mysql.NewRelations(owners).HasMany("docs", docs, id, fk)
		for _, name := range []string{"plain", "indexed"} {
			drv := dropstest.New().Rows([]string{"id"}, []any{int64(1)})
			var out []cappedOwner
			err := mysql.New(drv).Find(owners).WithRel("docs", func(r *mysql.RelConfig) {
				r.Where(drops.Raw("a = 1 OR b = 2")).Limit(3)
				if name == "indexed" {
					r.Indexed()
				}
			}).All(mysql.WithTenant(context.Background(), int64(5)), &out)
			check("mysql "+name, drv, err)
		}
	}
	{
		owners, docs := sqlite.NewTable("owners"), sqlite.NewTable("docs")
		id := sqlite.Add(owners, sqlite.BigInt("id").PrimaryKey())
		sqlite.Add(docs, sqlite.BigInt("id").PrimaryKey())
		fk := sqlite.Add(docs, sqlite.BigInt("owner").NotNull())
		docs.ContextFilter(sqlite.TenantFilter(sqlite.Add(docs, sqlite.BigInt("tenantId").NotNull())))
		sqlite.NewRelations(owners).HasMany("docs", docs, id, fk)
		for _, name := range []string{"plain", "indexed"} {
			drv := dropstest.New().Rows([]string{"id"}, []any{int64(1)})
			var out []cappedOwner
			err := sqlite.New(drv).Find(owners).WithRel("docs", func(r *sqlite.RelConfig) {
				r.Where(drops.Raw("a = 1 OR b = 2")).Limit(3)
				if name == "indexed" {
					r.Indexed()
				}
			}).All(sqlite.WithTenant(context.Background(), int64(5)), &out)
			check("sqlite "+name, drv, err)
		}
	}
}
