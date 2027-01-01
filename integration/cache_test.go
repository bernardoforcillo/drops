package integration_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops"
	"github.com/bernardoforcillo/drops/cache"
	"github.com/bernardoforcillo/drops/cache/memcached"
	"github.com/bernardoforcillo/drops/cache/memory"
	"github.com/bernardoforcillo/drops/cache/objectstore"
	"github.com/bernardoforcillo/drops/cache/redis"
	"github.com/bernardoforcillo/drops/cache/tiered"
	"github.com/bernardoforcillo/drops/duckdb"
	"github.com/bernardoforcillo/drops/engine"
	"github.com/bernardoforcillo/drops/integration"
	"github.com/bernardoforcillo/drops/mysql"
	"github.com/bernardoforcillo/drops/pg"
	"github.com/bernardoforcillo/drops/sqlite"
	"github.com/bernardoforcillo/drops/storage"
)

// The cache has to be invisible: whatever was written, and however, a
// cached read returns what the database would. Each dialect runs the
// same story against its own server.

type cachedItem struct {
	ID    int64   `drop:"id"`
	Owner *int64  `drop:"owner"`
	Score *int64  `drop:"score"`
	Note  *string `drop:"note"`
}

func num(n int64) *int64 { return &n }

var errUndo = errors.New("undo")

// onEveryBackend runs story against each cache drops ships that can be
// reached from here. Entries of earlier runs are kept apart by a prefix.
func onEveryBackend(t *testing.T, story func(*testing.T, cache.Cache)) {
	prefix := fmt.Sprintf("/%d/", time.Now().UnixNano())
	openRedis := func(t *testing.T) cache.Cache {
		return redis.New(redis.Options{Addr: integration.DSN(t, integration.EnvRedis), KeyPrefix: t.Name() + prefix})
	}
	for _, b := range []struct {
		name string
		open func(*testing.T) cache.Cache
	}{
		{"memory", func(*testing.T) cache.Cache { return memory.New(memory.Options{}) }},
		{"redis", openRedis},
		{"memcached", func(t *testing.T) cache.Cache {
			c, err := memcached.New(memcached.Options{Addr: integration.DSN(t, integration.EnvMemcached), KeyPrefix: t.Name() + prefix})
			if err != nil {
				t.Fatal(err)
			}
			return c
		}},
		{"tiered", func(t *testing.T) cache.Cache {
			return tiered.New(tiered.Options{L1: memory.New(memory.Options{}), L2: openRedis(t), L1TTL: time.Minute})
		}},
		{"objectstore", func(t *testing.T) cache.Cache {
			files, err := storage.OpenFiles(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			c, err := objectstore.New(files, "cache")
			if err != nil {
				t.Fatal(err)
			}
			return c
		}},
	} {
		t.Run(b.name, func(t *testing.T) {
			c := b.open(t)
			t.Cleanup(func() { _ = c.Close() })
			if err := c.Ping(context.Background()); err != nil {
				t.Fatal(err)
			}
			story(t, c)
		})
	}
}

// A backend may refuse a key for what is in it. Topics carry the
// caller's values, so they have to work whatever those are.
func TestTopicsTakeAnyValueOnEveryBackend(t *testing.T) {
	onEveryBackend(t, func(t *testing.T, backend cache.Cache) {
		ctx := context.Background()
		for _, value := range []string{"plain", "New York", "a\nb", "", "città", strings.Repeat("x", 300)} {
			results := engine.NewResultCache(backend, time.Minute).Namespace("my app " + value)
			stored, reads := 1, 0
			read := func(topic engine.Topic) int {
				t.Helper()
				var out int
				if err := results.Query(ctx, engine.Statement{Table: "my towns", SQL: topic.String(), Topics: []engine.Topic{topic}}, &out,
					func(_ context.Context, dest any) error {
						reads++
						*dest.(*int) = stored
						return nil
					}); err != nil {
					t.Fatal(err)
				}
				return out
			}
			topics := []engine.Topic{engine.TableTopic("my towns"), engine.ValueTopic("my towns", "city", value)}
			for i := 0; i < 2; i++ {
				for _, topic := range topics {
					read(topic)
				}
			}
			if reads != len(topics) {
				t.Errorf("%.10q: %d reads, want %d: it was not cached", value, reads, len(topics))
			}
			stored = 2
			if err := engine.NewTopicIndex(backend, 0).InvalidateRow(ctx, "my towns", map[string]any{"city": value}, nil, "city"); err != nil {
				t.Errorf("%.10q: %v", value, err)
			}
			for _, topic := range topics {
				if got := read(topic); got != 2 {
					t.Errorf("%.10q: %s is stale", value, topic)
				}
			}
		}
	})
}

func TestPGCachedReadsFollowTheWrites(t *testing.T) {
	onEveryBackend(t, cachedReadsPG)
}

func cachedReadsPG(t *testing.T, backend cache.Cache) {
	db := openPG(t)
	ctx := context.Background()
	name := integration.UniqueName(t, "cached")
	tbl := pg.NewTable(name)
	id := pg.Add(tbl, pg.BigInt("id").PrimaryKey())
	owner := pg.Add(tbl, pg.BigInt("owner"))
	pg.Add(tbl, pg.BigInt("score"))
	note := pg.Add(tbl, pg.Text("note"))
	dropPG(t, db, tbl)
	execPG(t, db, pg.CreateTable(tbl))

	queries := 0
	db = db.WithHook(func(_ context.Context, e drops.QueryEvent) {
		if e.Kind == "query" {
			queries++
		}
	})
	ent := pg.NewEntity[cachedItem](tbl).
		WithCache(backend, time.Minute).
		WithTopics(pg.NewTopicIndex(backend, 0), "owner")
	plain := pg.NewEntity[cachedItem](tbl)
	results := engine.NewResultCache(backend, time.Minute)

	// check reads everything twice through the cache, and compares each
	// answer with an uncached one.
	check := func(step string) {
		t.Helper()
		for i := 0; i < 2; i++ {
			for key := int64(1); key <= 3; key++ {
				got, gerr := ent.Get(db, ctx, key)
				want, werr := plain.Get(db, ctx, key)
				if (gerr == nil) != (werr == nil) || !reflect.DeepEqual(got, want) {
					t.Errorf("%s: Get(%d): got %+v (%v), want %+v (%v)", step, key, got, gerr, want, werr)
				}
			}
			for who := int64(7); who <= 9; who++ {
				got, err := ent.Query(db).Where(owner.Eq(who)).OrderBy(id.Asc()).
					DependsOn(pg.UnscopedTopic(name), pg.ValueTopic(name, "owner", who)).All(ctx)
				if err != nil {
					t.Fatal(err)
				}
				want, err := plain.Query(db).Where(owner.Eq(who)).OrderBy(id.Asc()).All(ctx)
				if err != nil {
					t.Fatal(err)
				}
				derived, err := ent.Query(db).Where(owner.Eq(who)).OrderBy(id.Asc()).Limit(50).All(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if len(derived)+len(want) > 0 && !reflect.DeepEqual(derived, want) {
					t.Errorf("%s: owner %d, nothing declared: got %+v, want %+v", step, who, derived, want)
				}
				if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
					t.Errorf("%s: owner %d: got %+v, want %+v", step, who, got, want)
				}
			}
			var got, want []cachedItem
			if err := db.Select().From(tbl).OrderBy(id.Asc()).Cached(results).All(ctx, &got); err != nil {
				t.Fatal(err)
			}
			if err := db.Select().From(tbl).OrderBy(id.Asc()).All(ctx, &want); err != nil {
				t.Fatal(err)
			}
			if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
				t.Errorf("%s: all: got %+v, want %+v", step, got, want)
			}
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	empty := ""
	check("empty table")
	must(ent.Create(db, ctx, &cachedItem{ID: 1, Owner: num(7), Score: num(0), Note: &empty}))
	check("create")
	_, err := ent.CreateMany(db, ctx, []cachedItem{{ID: 2, Owner: num(7)}, {ID: 3, Owner: num(8), Score: num(5)}})
	must(err)
	check("create many")
	must(ent.Update(db, ctx, &cachedItem{ID: 2, Owner: num(9), Score: num(0)}))
	check("update moves a row between owners")
	_, err = ent.Patch(db, ctx, int64(3), note.Val("patched"))
	must(err)
	check("patch")
	_, err = ent.UpsertMany(db, ctx, []cachedItem{{ID: 1, Owner: num(9), Score: num(3)}, {ID: 2, Owner: num(8)}})
	must(err)
	check("upsert many")
	must(db.InTx(ctx, func(tx *pg.DB) error {
		must(ent.Update(tx, ctx, &cachedItem{ID: 1, Owner: num(8), Score: num(42)}))
		if in, err := ent.Get(tx, ctx, int64(1)); err != nil || in.Score == nil || *in.Score != 42 {
			t.Errorf("a transaction does not see its own write: %+v, %v", in, err)
		}
		// Someone else reads the old row meanwhile, and caches it.
		_, err := ent.Get(db, ctx, int64(1))
		must(err)
		_, err = ent.Query(db).Where(owner.Eq(8)).OrderBy(id.Asc()).
			DependsOn(pg.UnscopedTopic(name), pg.ValueTopic(name, "owner", 8)).All(ctx)
		must(err)
		return nil
	}))
	check("transaction")
	if err := db.InTx(ctx, func(tx *pg.DB) error {
		must(ent.Update(tx, ctx, &cachedItem{ID: 1, Owner: num(9), Score: num(-1)}))
		_, err := ent.Get(tx, ctx, int64(1))
		must(err)
		return errUndo
	}); !errors.Is(err, errUndo) {
		t.Fatal(err)
	}
	check("rolled back transaction")
	_, err = ent.Delete(db, ctx, int64(3))
	must(err)
	check("delete")

	// And it is a cache: warm, none of it reaches the server.
	warm := func() {
		_, err := ent.Get(db, ctx, int64(1))
		must(err)
		_, err = ent.Query(db).Where(owner.Eq(7)).One(ctx)
		if err != nil && !errors.Is(err, drops.ErrNoRows) && !errors.Is(err, pg.ErrNoRows) {
			t.Fatal(err)
		}
		var all []cachedItem
		must(db.Select().From(tbl).OrderBy(id.Asc()).Cached(results).All(ctx, &all))
	}
	_, err = ent.CreateMany(db, ctx, []cachedItem{{ID: 20, Owner: num(7)}})
	must(err)
	warm()
	before := queries
	warm()
	if queries != before {
		t.Errorf("%d queries on a warm cache", queries-before)
	}
}

func TestMySQLCachedReadsFollowTheWrites(t *testing.T) {
	onEveryBackend(t, cachedReadsMySQL)
}

func cachedReadsMySQL(t *testing.T, backend cache.Cache) {
	db := openMySQL(t)
	ctx := context.Background()
	name := integration.UniqueName(t, "cached")
	tbl := mysql.NewTable(name)
	id := mysql.Add(tbl, mysql.BigInt("id").PrimaryKey())
	owner := mysql.Add(tbl, mysql.BigInt("owner"))
	mysql.Add(tbl, mysql.BigInt("score"))
	note := mysql.Add(tbl, mysql.Text("note"))
	dropMySQL(t, db, tbl)
	execMySQL(t, db, mysql.CreateTable(tbl))

	queries := 0
	db = db.WithHook(func(_ context.Context, e drops.QueryEvent) {
		if e.Kind == "query" {
			queries++
		}
	})
	ent := mysql.NewEntity[cachedItem](tbl).
		WithCache(backend, time.Minute).
		WithTopics(mysql.NewTopicIndex(backend, 0), "owner")
	plain := mysql.NewEntity[cachedItem](tbl)
	results := engine.NewResultCache(backend, time.Minute)

	// check reads everything twice through the cache, and compares each
	// answer with an uncached one.
	check := func(step string) {
		t.Helper()
		for i := 0; i < 2; i++ {
			for key := int64(1); key <= 3; key++ {
				got, gerr := ent.Get(db, ctx, key)
				want, werr := plain.Get(db, ctx, key)
				if (gerr == nil) != (werr == nil) || !reflect.DeepEqual(got, want) {
					t.Errorf("%s: Get(%d): got %+v (%v), want %+v (%v)", step, key, got, gerr, want, werr)
				}
			}
			for who := int64(7); who <= 9; who++ {
				got, err := ent.Query(db).Where(owner.Eq(who)).OrderBy(id.Asc()).
					DependsOn(mysql.UnscopedTopic(name), mysql.ValueTopic(name, "owner", who)).All(ctx)
				if err != nil {
					t.Fatal(err)
				}
				want, err := plain.Query(db).Where(owner.Eq(who)).OrderBy(id.Asc()).All(ctx)
				if err != nil {
					t.Fatal(err)
				}
				derived, err := ent.Query(db).Where(owner.Eq(who)).OrderBy(id.Asc()).Limit(50).All(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if len(derived)+len(want) > 0 && !reflect.DeepEqual(derived, want) {
					t.Errorf("%s: owner %d, nothing declared: got %+v, want %+v", step, who, derived, want)
				}
				if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
					t.Errorf("%s: owner %d: got %+v, want %+v", step, who, got, want)
				}
			}
			var got, want []cachedItem
			if err := db.Select().From(tbl).OrderBy(id.Asc()).Cached(results).All(ctx, &got); err != nil {
				t.Fatal(err)
			}
			if err := db.Select().From(tbl).OrderBy(id.Asc()).All(ctx, &want); err != nil {
				t.Fatal(err)
			}
			if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
				t.Errorf("%s: all: got %+v, want %+v", step, got, want)
			}
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	empty := ""
	check("empty table")
	must(ent.Create(db, ctx, &cachedItem{ID: 1, Owner: num(7), Score: num(0), Note: &empty}))
	check("create")
	_, err := ent.CreateMany(db, ctx, []cachedItem{{ID: 2, Owner: num(7)}, {ID: 3, Owner: num(8), Score: num(5)}})
	must(err)
	check("create many")
	must(ent.Update(db, ctx, &cachedItem{ID: 2, Owner: num(9), Score: num(0)}))
	check("update moves a row between owners")
	_, err = ent.Patch(db, ctx, int64(3), note.Val("patched"))
	must(err)
	check("patch")
	_, err = ent.UpsertMany(db, ctx, []cachedItem{{ID: 1, Owner: num(9), Score: num(3)}, {ID: 2, Owner: num(8)}})
	must(err)
	check("upsert many")
	must(db.InTx(ctx, func(tx *mysql.DB) error {
		must(ent.Update(tx, ctx, &cachedItem{ID: 1, Owner: num(8), Score: num(42)}))
		if in, err := ent.Get(tx, ctx, int64(1)); err != nil || in.Score == nil || *in.Score != 42 {
			t.Errorf("a transaction does not see its own write: %+v, %v", in, err)
		}
		// Someone else reads the old row meanwhile, and caches it.
		_, err := ent.Get(db, ctx, int64(1))
		must(err)
		_, err = ent.Query(db).Where(owner.Eq(8)).OrderBy(id.Asc()).
			DependsOn(mysql.UnscopedTopic(name), mysql.ValueTopic(name, "owner", 8)).All(ctx)
		must(err)
		return nil
	}))
	check("transaction")
	if err := db.InTx(ctx, func(tx *mysql.DB) error {
		must(ent.Update(tx, ctx, &cachedItem{ID: 1, Owner: num(9), Score: num(-1)}))
		_, err := ent.Get(tx, ctx, int64(1))
		must(err)
		return errUndo
	}); !errors.Is(err, errUndo) {
		t.Fatal(err)
	}
	check("rolled back transaction")
	_, err = ent.Delete(db, ctx, int64(3))
	must(err)
	check("delete")

	// And it is a cache: warm, none of it reaches the server.
	warm := func() {
		_, err := ent.Get(db, ctx, int64(1))
		must(err)
		_, err = ent.Query(db).Where(owner.Eq(7)).One(ctx)
		if err != nil && !errors.Is(err, drops.ErrNoRows) {
			t.Fatal(err)
		}
		var all []cachedItem
		must(db.Select().From(tbl).OrderBy(id.Asc()).Cached(results).All(ctx, &all))
	}
	_, err = ent.CreateMany(db, ctx, []cachedItem{{ID: 20, Owner: num(7)}})
	must(err)
	warm()
	before := queries
	warm()
	if queries != before {
		t.Errorf("%d queries on a warm cache", queries-before)
	}
}

func TestSQLiteCachedReadsFollowTheWrites(t *testing.T) {
	onEveryBackend(t, cachedReadsSQLite)
}

func cachedReadsSQLite(t *testing.T, backend cache.Cache) {
	db := openSQLite(t)
	ctx := context.Background()
	name := integration.UniqueName(t, "cached")
	tbl := sqlite.NewTable(name)
	id := sqlite.Add(tbl, sqlite.BigInt("id").PrimaryKey())
	owner := sqlite.Add(tbl, sqlite.BigInt("owner"))
	sqlite.Add(tbl, sqlite.BigInt("score"))
	note := sqlite.Add(tbl, sqlite.Text("note"))
	if _, err := db.ExecExpr(ctx, sqlite.CreateTable(tbl)); err != nil {
		t.Fatal(err)
	}

	queries := 0
	db = db.WithHook(func(_ context.Context, e drops.QueryEvent) {
		if e.Kind == "query" {
			queries++
		}
	})
	ent := sqlite.NewEntity[cachedItem](tbl).
		WithCache(backend, time.Minute).
		WithTopics(sqlite.NewTopicIndex(backend, 0), "owner")
	plain := sqlite.NewEntity[cachedItem](tbl)
	results := engine.NewResultCache(backend, time.Minute)

	// check reads everything twice through the cache, and compares each
	// answer with an uncached one.
	check := func(step string) {
		t.Helper()
		for i := 0; i < 2; i++ {
			for key := int64(1); key <= 3; key++ {
				got, gerr := ent.Get(db, ctx, key)
				want, werr := plain.Get(db, ctx, key)
				if (gerr == nil) != (werr == nil) || !reflect.DeepEqual(got, want) {
					t.Errorf("%s: Get(%d): got %+v (%v), want %+v (%v)", step, key, got, gerr, want, werr)
				}
			}
			for who := int64(7); who <= 9; who++ {
				got, err := ent.Query(db).Where(owner.Eq(who)).OrderBy(id.Asc()).
					DependsOn(sqlite.UnscopedTopic(name), sqlite.ValueTopic(name, "owner", who)).All(ctx)
				if err != nil {
					t.Fatal(err)
				}
				want, err := plain.Query(db).Where(owner.Eq(who)).OrderBy(id.Asc()).All(ctx)
				if err != nil {
					t.Fatal(err)
				}
				derived, err := ent.Query(db).Where(owner.Eq(who)).OrderBy(id.Asc()).Limit(50).All(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if len(derived)+len(want) > 0 && !reflect.DeepEqual(derived, want) {
					t.Errorf("%s: owner %d, nothing declared: got %+v, want %+v", step, who, derived, want)
				}
				if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
					t.Errorf("%s: owner %d: got %+v, want %+v", step, who, got, want)
				}
			}
			var got, want []cachedItem
			if err := db.Select().From(tbl).OrderBy(id.Asc()).Cached(results).All(ctx, &got); err != nil {
				t.Fatal(err)
			}
			if err := db.Select().From(tbl).OrderBy(id.Asc()).All(ctx, &want); err != nil {
				t.Fatal(err)
			}
			if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
				t.Errorf("%s: all: got %+v, want %+v", step, got, want)
			}
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	empty := ""
	check("empty table")
	must(ent.Create(db, ctx, &cachedItem{ID: 1, Owner: num(7), Score: num(0), Note: &empty}))
	check("create")
	_, err := ent.CreateMany(db, ctx, []cachedItem{{ID: 2, Owner: num(7)}, {ID: 3, Owner: num(8), Score: num(5)}})
	must(err)
	check("create many")
	must(ent.Update(db, ctx, &cachedItem{ID: 2, Owner: num(9), Score: num(0)}))
	check("update moves a row between owners")
	_, err = ent.Patch(db, ctx, int64(3), note.Val("patched"))
	must(err)
	check("patch")

	must(db.InTx(ctx, func(tx *sqlite.DB) error {
		must(ent.Update(tx, ctx, &cachedItem{ID: 1, Owner: num(8), Score: num(42)}))
		if in, err := ent.Get(tx, ctx, int64(1)); err != nil || in.Score == nil || *in.Score != 42 {
			t.Errorf("a transaction does not see its own write: %+v, %v", in, err)
		}

		return nil
	}))
	check("transaction")
	if err := db.InTx(ctx, func(tx *sqlite.DB) error {
		must(ent.Update(tx, ctx, &cachedItem{ID: 1, Owner: num(9), Score: num(-1)}))
		_, err := ent.Get(tx, ctx, int64(1))
		must(err)
		return errUndo
	}); !errors.Is(err, errUndo) {
		t.Fatal(err)
	}
	check("rolled back transaction")
	_, err = ent.Delete(db, ctx, int64(3))
	must(err)
	check("delete")

	// And it is a cache: warm, none of it reaches the server.
	warm := func() {
		_, err := ent.Get(db, ctx, int64(1))
		must(err)
		_, err = ent.Query(db).Where(owner.Eq(7)).One(ctx)
		if err != nil && !errors.Is(err, drops.ErrNoRows) && !errors.Is(err, sqlite.ErrNoRows) {
			t.Fatal(err)
		}
		var all []cachedItem
		must(db.Select().From(tbl).OrderBy(id.Asc()).Cached(results).All(ctx, &all))
	}
	_, err = ent.CreateMany(db, ctx, []cachedItem{{ID: 20, Owner: num(7)}})
	must(err)
	warm()
	before := queries
	warm()
	if queries != before {
		t.Errorf("%d queries on a warm cache", queries-before)
	}
}

type cappedParent struct {
	ID   int64         `drop:"id"`
	Kids []cappedChild `dropRel:"kids"`
	Tags []cappedTag   `dropRel:"tags"`
}

type cappedChild struct {
	ID     int64 `drop:"id"`
	Parent int64 `drop:"parent"`
	Rank   int64 `drop:"rank_no"`
}

type cappedTag struct {
	ID int64 `drop:"id"`
}

func ids[T any](rows []T, id func(T) int64) []int64 {
	out := []int64{}
	for _, r := range rows {
		out = append(out, id(r))
	}
	return out
}

func TestMySQLPerParentLimit(t *testing.T) {
	db := openMySQL(t)
	ctx := context.Background()
	parents := mysql.NewTable(integration.UniqueName(t, "cap_parent"))
	pID := mysql.Add(parents, mysql.BigInt("id").PrimaryKey())
	kids := mysql.NewTable(integration.UniqueName(t, "cap_kid"))
	kID := mysql.Add(kids, mysql.BigInt("id").PrimaryKey())
	kParent := mysql.Add(kids, mysql.BigInt("parent").NotNull())
	kRank := mysql.Add(kids, mysql.BigInt("rank_no").NotNull())
	tags := mysql.NewTable(integration.UniqueName(t, "cap_tag"))
	tID := mysql.Add(tags, mysql.BigInt("id").PrimaryKey())
	links := mysql.NewTable(integration.UniqueName(t, "cap_link"))
	lID := mysql.Add(links, mysql.BigInt("id").PrimaryKey())
	lParent := mysql.Add(links, mysql.BigInt("parent").NotNull())
	lTag := mysql.Add(links, mysql.BigInt("tag").NotNull())
	mysql.NewRelations(parents).
		HasMany("kids", kids, pID, kParent).
		ManyToMany("tags", tags, links, lParent, lTag, pID, tID)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tbl := range []*mysql.Table{parents, kids, tags, links} {
		dropMySQL(t, db, tbl)
		execMySQL(t, db, mysql.CreateTable(tbl))
	}
	insert := func(tbl *mysql.Table, vals ...mysql.ColumnValue) {
		_, err := db.Insert(tbl).Row(vals...).Exec(ctx)
		must(err)
	}
	// Parent 1 has kids 1..5, parent 2 has 6, parent 3 none.
	for i := int64(1); i <= 3; i++ {
		insert(parents, pID.Val(i))
	}
	for i := int64(1); i <= 6; i++ {
		insert(kids, kID.Val(i), kParent.Val((i+4)/5), kRank.Val(i%3))
		insert(tags, tID.Val(i))
		insert(links, lID.Val(i), lParent.Val((i+4)/5), lTag.Val(i))
	}
	load := func(kid, tag func(*mysql.RelConfig)) []cappedParent {
		t.Helper()
		var out []cappedParent
		must(db.Find(parents).OrderBy(pID.Asc()).WithRel("kids", kid).WithRel("tags", tag).All(ctx, &out))
		if len(out) != 3 || out[2].Kids == nil || len(out[2].Kids) != 0 {
			t.Fatalf("parents: %+v", out)
		}
		return out
	}
	kidIDs := func(p cappedParent) []int64 { return ids(p.Kids, func(c cappedChild) int64 { return c.ID }) }
	tagIDs := func(p cappedParent) []int64 { return ids(p.Tags, func(c cappedTag) int64 { return c.ID }) }
	for _, tt := range []struct {
		name                string
		kid, tag            func(*mysql.RelConfig)
		kids1, kids2, tags1 []int64
	}{
		{"unconstrained", nil, nil, []int64{1, 2, 3, 4, 5}, []int64{6}, []int64{1, 2, 3, 4, 5}},
		{"primary key order", func(r *mysql.RelConfig) { r.Limit(2) }, func(r *mysql.RelConfig) { r.OrderBy(tID.Asc()).Limit(2) },
			[]int64{1, 2}, []int64{6}, []int64{1, 2}},
		{"ordered, with offset",
			func(r *mysql.RelConfig) { r.OrderBy(kRank.Desc(), kID.Asc()).Limit(2).Offset(1) },
			func(r *mysql.RelConfig) { r.OrderBy(tID.Desc()).Limit(2).Offset(1) },
			[]int64{5, 1}, []int64{}, []int64{4, 3}},
		{"filtered before the cap",
			func(r *mysql.RelConfig) {
				r.Where(drops.Raw("rank_no = 1 OR rank_no = 2")).OrderBy(kID.Desc()).Limit(3)
			},
			func(r *mysql.RelConfig) { r.Where(tID.Gt(2)).OrderBy(tID.Asc()).Limit(2) },
			[]int64{5, 4, 2}, []int64{}, []int64{3, 4}},
		{"ordered without a cap", func(r *mysql.RelConfig) { r.OrderBy(kID.Desc()) }, func(r *mysql.RelConfig) { r.OrderBy(tID.Desc()) },
			[]int64{5, 4, 3, 2, 1}, []int64{6}, []int64{5, 4, 3, 2, 1}},
	} {
		got := load(tt.kid, tt.tag)
		if tt.kid != nil {
			// An index changes how the rows are found, not which.
			indexed := load(func(r *mysql.RelConfig) { tt.kid(r.Indexed()) }, tt.tag)
			if !reflect.DeepEqual(indexed, got) {
				t.Errorf("%s: indexed: got %+v, want %+v", tt.name, indexed, got)
			}
		}
		for what, pair := range map[string][2][]int64{
			"kids of 1": {kidIDs(got[0]), tt.kids1}, "kids of 2": {kidIDs(got[1]), tt.kids2}, "tags of 1": {tagIDs(got[0]), tt.tags1},
		} {
			if !reflect.DeepEqual(pair[0], pair[1]) {
				t.Errorf("%s: %s: got %v, want %v", tt.name, what, pair[0], pair[1])
			}
		}
	}
}

func TestSQLitePerParentLimit(t *testing.T) {
	db := openSQLite(t)
	ctx := context.Background()
	parents := sqlite.NewTable(integration.UniqueName(t, "cap_parent"))
	pID := sqlite.Add(parents, sqlite.BigInt("id").PrimaryKey())
	kids := sqlite.NewTable(integration.UniqueName(t, "cap_kid"))
	kID := sqlite.Add(kids, sqlite.BigInt("id").PrimaryKey())
	kParent := sqlite.Add(kids, sqlite.BigInt("parent").NotNull())
	kRank := sqlite.Add(kids, sqlite.BigInt("rank_no").NotNull())
	tags := sqlite.NewTable(integration.UniqueName(t, "cap_tag"))
	tID := sqlite.Add(tags, sqlite.BigInt("id").PrimaryKey())
	links := sqlite.NewTable(integration.UniqueName(t, "cap_link"))
	lID := sqlite.Add(links, sqlite.BigInt("id").PrimaryKey())
	lParent := sqlite.Add(links, sqlite.BigInt("parent").NotNull())
	lTag := sqlite.Add(links, sqlite.BigInt("tag").NotNull())
	sqlite.NewRelations(parents).
		HasMany("kids", kids, pID, kParent).
		ManyToMany("tags", tags, links, lParent, lTag, pID, tID)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tbl := range []*sqlite.Table{parents, kids, tags, links} {
		if _, err := db.ExecExpr(ctx, sqlite.CreateTable(tbl)); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(tbl *sqlite.Table, vals ...sqlite.ColumnValue) {
		_, err := db.Insert(tbl).Values(vals...).Exec(ctx)
		must(err)
	}
	// Parent 1 has kids 1..5, parent 2 has 6, parent 3 none.
	for i := int64(1); i <= 3; i++ {
		insert(parents, pID.Val(i))
	}
	for i := int64(1); i <= 6; i++ {
		insert(kids, kID.Val(i), kParent.Val((i+4)/5), kRank.Val(i%3))
		insert(tags, tID.Val(i))
		insert(links, lID.Val(i), lParent.Val((i+4)/5), lTag.Val(i))
	}
	load := func(kid, tag func(*sqlite.RelConfig)) []cappedParent {
		t.Helper()
		var out []cappedParent
		must(db.Find(parents).OrderBy(pID.Asc()).WithRel("kids", kid).WithRel("tags", tag).All(ctx, &out))
		if len(out) != 3 || out[2].Kids == nil || len(out[2].Kids) != 0 {
			t.Fatalf("parents: %+v", out)
		}
		return out
	}
	kidIDs := func(p cappedParent) []int64 { return ids(p.Kids, func(c cappedChild) int64 { return c.ID }) }
	tagIDs := func(p cappedParent) []int64 { return ids(p.Tags, func(c cappedTag) int64 { return c.ID }) }
	for _, tt := range []struct {
		name                string
		kid, tag            func(*sqlite.RelConfig)
		kids1, kids2, tags1 []int64
	}{
		{"unconstrained", nil, nil, []int64{1, 2, 3, 4, 5}, []int64{6}, []int64{1, 2, 3, 4, 5}},
		{"primary key order", func(r *sqlite.RelConfig) { r.Limit(2) }, func(r *sqlite.RelConfig) { r.OrderBy(tID.Asc()).Limit(2) },
			[]int64{1, 2}, []int64{6}, []int64{1, 2}},
		{"ordered, with offset",
			func(r *sqlite.RelConfig) { r.OrderBy(kRank.Desc(), kID.Asc()).Limit(2).Offset(1) },
			func(r *sqlite.RelConfig) { r.OrderBy(tID.Desc()).Limit(2).Offset(1) },
			[]int64{5, 1}, []int64{}, []int64{4, 3}},
		{"filtered before the cap",
			func(r *sqlite.RelConfig) {
				r.Where(drops.Raw("rank_no = 1 OR rank_no = 2")).OrderBy(kID.Desc()).Limit(3)
			},
			func(r *sqlite.RelConfig) { r.Where(tID.Gt(2)).OrderBy(tID.Asc()).Limit(2) },
			[]int64{5, 4, 2}, []int64{}, []int64{3, 4}},
		{"ordered without a cap", func(r *sqlite.RelConfig) { r.OrderBy(kID.Desc()) }, func(r *sqlite.RelConfig) { r.OrderBy(tID.Desc()) },
			[]int64{5, 4, 3, 2, 1}, []int64{6}, []int64{5, 4, 3, 2, 1}},
	} {
		got := load(tt.kid, tt.tag)
		if tt.kid != nil {
			// An index changes how the rows are found, not which.
			indexed := load(func(r *sqlite.RelConfig) { tt.kid(r.Indexed()) }, tt.tag)
			if !reflect.DeepEqual(indexed, got) {
				t.Errorf("%s: indexed: got %+v, want %+v", tt.name, indexed, got)
			}
		}
		for what, pair := range map[string][2][]int64{
			"kids of 1": {kidIDs(got[0]), tt.kids1}, "kids of 2": {kidIDs(got[1]), tt.kids2}, "tags of 1": {tagIDs(got[0]), tt.tags1},
		} {
			if !reflect.DeepEqual(pair[0], pair[1]) {
				t.Errorf("%s: %s: got %v, want %v", tt.name, what, pair[0], pair[1])
			}
		}
	}
}

func TestDuckDBCachedSelect(t *testing.T) {
	db := openDuckDB(t)
	ctx := context.Background()
	backend := memory.New(memory.Options{})
	t.Cleanup(func() { _ = backend.Close() })
	results := engine.NewResultCache(backend, time.Minute)
	queries := 0
	db = db.WithHook(func(_ context.Context, e drops.QueryEvent) { queries++ })
	ask := func(db *duckdb.DB) []int64 {
		t.Helper()
		var out []int64
		if err := db.Select(drops.Raw("range")).FromExpr(drops.Raw("range(3)")).
			Cached(results, engine.TableTopic("r")).Scan(ctx, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for i, want := range []int{1, 1, 2} {
		if i == 2 {
			if err := results.InvalidateTable(ctx, "r"); err != nil {
				t.Fatal(err)
			}
		}
		if got := ask(db); !reflect.DeepEqual(got, []int64{0, 1, 2}) || queries != want {
			t.Errorf("read %d: %v after %d queries, want %d", i, got, queries, want)
		}
	}
	before := queries
	if err := db.InTx(ctx, func(tx *duckdb.DB) error { ask(tx); return nil }); err != nil {
		t.Fatal(err)
	}
	if queries == before {
		t.Error("a transaction was answered from the cache")
	}
}
