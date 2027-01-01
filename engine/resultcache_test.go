package engine

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/gob"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/cache"
	"github.com/bernardoforcillo/drops/cache/memory"
)

type inner struct {
	N *int64
	S []string
}

type base struct{ Created time.Time }

type row struct {
	base2
	ID    int64
	N     *int64
	B     *bool
	S     *string
	T     *time.Time
	Raw   []byte
	Tags  []string
	In    inner
	InP   *inner
	M     map[string]inner
	Any   any
	extra int
}

type base2 = Base

type Base struct{ Created time.Time }

func ptr[T any](v T) *T { return &v }

func roundTrip(t *testing.T, in any) reflect.Value {
	t.Helper()
	data, err := encodeResult(reflect.ValueOf(in))
	if err != nil {
		t.Fatal(err)
	}
	out := reflect.New(reflect.TypeOf(in)).Elem()
	if err := decodeResult(data, out); err != nil {
		t.Fatal(err)
	}
	return out
}

// gob drops zero values behind pointers: a nullable column holding 0,
// false or "" came back from the cache as NULL.
func TestResultsComeBackAsTheyWere(t *testing.T) {
	for name, in := range map[string]any{
		"zeros behind pointers": []row{{ID: 1, N: ptr(int64(0)), B: ptr(false), S: ptr(""), T: &time.Time{}, InP: &inner{}, Raw: []byte{}, Tags: []string{}}},
		"nils":                  []row{{ID: 1}, {}},
		"values": []row{{
			ID: 1, N: ptr(int64(7)), B: ptr(true), S: ptr("x"), Raw: []byte{0}, Tags: []string{"", "a"}, Any: "text",
			In: inner{N: ptr(int64(0)), S: []string{}},
			M:  map[string]inner{"a": {N: ptr(int64(0))}, "b": {}, "c": {S: []string{}}},
		}},
		"pointers to rows": []*row{{ID: 1, N: ptr(int64(0))}, {ID: 2}},
		"no rows":          []row(nil),
		"empty":            []row{},
		"scalar":           int64(0),
		"nullable scalars": []*string{ptr(""), ptr("a")},
		"one row":          row{ID: 3, N: ptr(int64(0))},
	} {
		if got := roundTrip(t, in).Interface(); !reflect.DeepEqual(got, in) {
			t.Errorf("%s: got %+v, want %+v", name, got, in)
		}
	}
}

func TestValuesThatWouldLoseSomethingAreRefused(t *testing.T) {
	type hidden struct{ cents int64 }
	for name, in := range map[string]any{
		"unexported field":  []row{{ID: 1, extra: 1}},
		"unexported nested": struct{ Price hidden }{hidden{5}},
		"unexported embed":  struct{ base }{base{time.Unix(1, 0)}},
		"pointer in an interface": struct{ V any }{
			struct{ N *int64 }{ptr(int64(0))}},
		"nil in an array": [2]*int64{},
	} {
		if _, err := encodeResult(reflect.ValueOf(in)); err == nil {
			t.Errorf("%s: encoded, and would come back without it", name)
		}
	}
}

func TestEntriesOfAnotherTypeAreMisses(t *testing.T) {
	type v1 struct{ ID int64 }
	type v2 struct {
		ID   int64
		Name string
	}
	data, err := encodeResult(reflect.ValueOf(v1{1}))
	if err != nil {
		t.Fatal(err)
	}
	var old bytes.Buffer
	if err := gob.NewEncoder(&old).Encode(v1{1}); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{
		"another struct": data, "before this format": old.Bytes(), "empty": nil, "cut short": data[:len(resultMagic)+32],
	} {
		out := v2{Name: "kept"}
		if err := decodeResult(raw, reflect.ValueOf(&out).Elem()); err == nil {
			t.Errorf("%s: decoded to %+v", name, out)
		}
		if out.Name != "kept" {
			t.Errorf("%s: a failed decode changed dest", name)
		}
	}
}

// secret prints the same whatever it holds, as a PII type should.
type secret string

func (secret) String() string { return "***" }

type token struct{ id *int64 }

func (token) String() string                 { return "token" }
func (v token) Value() (driver.Value, error) { return *v.id, nil }

func TestKeysFollowTheValueSent(t *testing.T) {
	same := func(a, b any) bool { return queryKey("t", "q", []any{a}) == queryKey("t", "q", []any{b}) }
	if same(secret("a"), secret("b")) {
		t.Error("two redacted arguments share a key")
	}
	if same(token{ptr(int64(1))}, token{ptr(int64(2))}) {
		t.Error("two valuers that print alike share a key")
	}
	if !same(token{ptr(int64(1))}, token{ptr(int64(1))}) {
		t.Error("equal valuers have different keys")
	}
	if !same([]*int64{ptr(int64(1))}, []*int64{ptr(int64(1))}) || same([]*int64{ptr(int64(1))}, []*int64{ptr(int64(2))}) {
		t.Error("pointers in a slice are keyed by address")
	}
	now := time.Now()
	if !same(now, now.Round(0)) || same(now, now.Add(1)) {
		t.Error("times are not keyed by their value")
	}
	if _, ok := ResultKey("t", "q", []any{map[string]int{"a": 1}}); ok {
		t.Error("a map has no order to make a key from")
	}
}

func testCache(t *testing.T) (*ResultCache, *memory.Cache) {
	m := memory.New(memory.Options{})
	t.Cleanup(func() { _ = m.Close() })
	return NewResultCache(m, time.Minute), m
}

func TestConcurrentMissesShareOneReadAndNoRows(t *testing.T) {
	c, _ := testCache(t)
	var reads atomic.Int64
	release := make(chan struct{})
	results := make([][]*row, 20)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := c.Query(context.Background(), Statement{SQL: "q"}, &results[i], func(_ context.Context, dest any) error {
				reads.Add(1)
				<-release
				*dest.(*[]*row) = []*row{{ID: 1, N: ptr(int64(0))}}
				return nil
			})
			if err != nil {
				t.Error(err)
			}
			results[i][0].ID++ // the race detector sees a shared row here
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if reads.Load() != 1 {
		t.Errorf("%d reads, want 1", reads.Load())
	}
	for i, r := range results {
		if len(r) != 1 || r[0].ID != 2 || r[0].N == nil {
			t.Errorf("caller %d got %+v", i, r[0])
		}
	}
}

// A leader that is cancelled, or panics, says nothing about the query.
func TestWaitersOutliveTheirLeader(t *testing.T) {
	for name, fail := range map[string]func(context.Context){
		"cancelled": func(ctx context.Context) { <-ctx.Done() },
		"panics":    func(context.Context) { time.Sleep(20 * time.Millisecond); panic("driver") },
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := testCache(t)
			ctx, cancel := context.WithCancel(context.Background())
			leading := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = recover() }()
				var n int64
				_ = c.Load(ctx, "t", "k", &n, func(ctx context.Context, _ any) error {
					close(leading)
					fail(ctx)
					return ctx.Err()
				})
			}()
			<-leading
			time.AfterFunc(20*time.Millisecond, cancel)
			var n int64
			wait, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			err := c.Load(wait, "t", "k", &n, func(_ context.Context, dest any) error { *dest.(*int64) = 7; return nil })
			if err != nil || n != 7 {
				t.Errorf("waiter got %d, %v", n, err)
			}
			<-done
		})
	}
}

// A read that began before a write must not put the old row back, nor
// answer anyone who asks after it.
func TestAWriteDuringAReadWins(t *testing.T) {
	c, m := testCache(t)
	ctx := context.Background()
	var n int64
	err := c.Load(ctx, "t", "k", &n, func(_ context.Context, dest any) error {
		*dest.(*int64) = 1
		c.Delete(ctx, "t", "k")
		var after int64
		if err := c.Load(ctx, "t", "k", &after, func(_ context.Context, dest any) error { *dest.(*int64) = 2; return nil }); err != nil || after != 2 {
			t.Errorf("after the write: %d, %v", after, err)
		}
		c.Delete(ctx, "t", "k")
		return nil
	})
	if err != nil || n != 1 {
		t.Fatalf("%d, %v", n, err)
	}
	if ok, _ := m.Exists(ctx, "k"); ok {
		t.Error("the older read stored its row over the write")
	}
}

type brokenCache struct {
	cache.Cache
	sets int
}

var errDown = errors.New("down")

func (b *brokenCache) Get(context.Context, string) ([]byte, error) { return nil, errDown }
func (b *brokenCache) Set(context.Context, string, []byte, time.Duration) error {
	b.sets++
	return errDown
}

func TestABrokenOrMissingBackendIsSkipped(t *testing.T) {
	b := &brokenCache{}
	for name, c := range map[string]*ResultCache{"broken": NewResultCache(b, 0), "nil": NewResultCache(nil, 0)} {
		var n int64
		for _, topics := range [][]Topic{nil, {TableTopic("t")}} {
			err := c.Query(context.Background(), Statement{SQL: "q", Topics: topics}, &n,
				func(_ context.Context, dest any) error { *dest.(*int64)++; return nil })
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
	if b.sets != 0 {
		t.Error("a backend that could not answer was written to")
	}
}

func TestNamespacesDoNotMeetAndTopicsDo(t *testing.T) {
	c, _ := testCache(t)
	a, b := c.Namespace("a"), c.Namespace("b")
	ctx := context.Background()
	reads := 0
	ask := func(c *ResultCache) {
		var n int64
		if err := c.Query(ctx, Statement{SQL: "q", Topics: []Topic{TableTopic("t")}}, &n,
			func(context.Context, any) error { reads++; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	ask(a)
	ask(b)
	ask(a)
	ask(b)
	if reads != 2 {
		t.Errorf("%d reads, want one for each namespace", reads)
	}
	if err := a.InvalidateTable(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	ask(a)
	ask(b)
	if reads != 4 {
		t.Errorf("%d reads after the invalidation, want 4", reads)
	}
}

// A nullable foreign key is a pointer in the row a write announces and a
// plain value in the query that depends on it.
func TestTopicsMatchNullableColumns(t *testing.T) {
	want := ValueTopic("orders", "customer", int64(7))
	for _, v := range []any{ptr(int64(7)), token{ptr(int64(7))}} {
		if got := ValueTopic("orders", "customer", v); got != want {
			t.Errorf("%T: %s, want %s", v, got, want)
		}
	}
	if ValueTopic("o", "c", (*int64)(nil)) != ValueTopic("o", "c", nil) {
		t.Error("a nil pointer is not NULL")
	}
}

func BenchmarkResultCacheHit(b *testing.B) {
	m := memory.New(memory.Options{})
	defer m.Close()
	c := NewResultCache(m, 0)
	rows := make([]row, 50)
	for i := range rows {
		rows[i] = row{ID: int64(i), N: ptr(int64(i)), S: ptr("name")}
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var out []row
		if err := c.Query(context.Background(), Statement{Table: "t", SQL: "SELECT", Args: []any{1, "a"}}, &out,
			func(_ context.Context, dest any) error { *dest.(*[]row) = rows; return nil }); err != nil || len(out) != 50 {
			b.Fatal(err)
		}
	}
}

// A backend that refuses a write can still hold what was there before.
func TestStoreThatFailsRemovesTheOldEntry(t *testing.T) {
	ctx := context.Background()
	backend := &fullCache{Cache: memory.New(memory.Options{})}
	t.Cleanup(func() { _ = backend.Close() })
	c := NewResultCache(backend, time.Minute)
	old, now := 1, 2
	c.Store(ctx, "t", "k", &old)
	backend.full = true
	c.Store(ctx, "t", "k", &now)
	var got int
	if err := c.Load(ctx, "t", "k", &got, func(_ context.Context, dest any) error {
		*dest.(*int) = now
		return nil
	}); err != nil || got != now {
		t.Errorf("got %d, %v; want %d", got, err, now)
	}
}

type fullCache struct {
	cache.Cache
	full bool
}

func (c *fullCache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if c.full {
		return errors.New("out of memory")
	}
	return c.Cache.Set(ctx, key, value, ttl)
}

func TestCacheStatsTellWhatHappened(t *testing.T) {
	ctx := context.Background()
	backend := &fullCache{Cache: memory.New(memory.Options{})}
	t.Cleanup(func() { _ = backend.Close() })
	var events []CacheEvent
	c := NewResultCache(backend, time.Minute).Observe(func(_ context.Context, e CacheEvent) {
		events = append(events, e)
		panic("a bad observer does not fail the query")
	})
	query := func(c *ResultCache, sql string, args ...any) {
		t.Helper()
		var out int
		if err := c.Query(ctx, Statement{Table: "a", SQL: sql, Args: args}, &out, func(_ context.Context, dest any) error {
			*dest.(*int) = 1
			return nil
		}); err != nil || out != 1 {
			t.Fatal(out, err)
		}
	}
	query(c, `SELECT 1 FROM "a"`)
	query(c, `SELECT 1 FROM "a"`)
	if err := c.InvalidateTable(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	query(c, `SELECT 1 FROM "a"`)
	query(c, `SELECT 1 FROM "a" WHERE x = $1`, map[string]int{})
	query(c.Namespace("other"), `SELECT 1 FROM read_csv('a')`)
	if got := events[len(events)-1]; got.Outcome != CacheMiss || got.Reason != ReasonTopicsUnknown {
		t.Errorf("unreadable statement: %+v", got)
	}
	backend.full = true
	query(c, `SELECT 2 FROM "a"`)
	want := CacheCounts{Hits: 1, Misses: 4, Skipped: 1, Failed: 1}
	if got := c.Stats()["a"]; got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}
