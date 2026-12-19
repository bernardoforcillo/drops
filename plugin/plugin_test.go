package plugin_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bernardoforcillo/drops/plugin"
)

func TestOrderAndChecks(t *testing.T) {
	var app plugin.App
	ctx := context.Background()
	var calls []string
	failure := errors.New("offline")
	component := func(name string, deps ...string) plugin.Plugin {
		return plugin.Plugin{Name: name, Requires: deps,
			Start: func(context.Context) error { calls = append(calls, "+"+name); return nil },
			Check: func(context.Context) error { return failure },
			Stop:  func(context.Context) error { calls = append(calls, "-"+name); return failure },
		}
	}
	for _, p := range []plugin.Plugin{component("worker", "db"), component("db"), component("cron", "db", "worker")} {
		if err := app.Use(p); err != nil {
			t.Fatal(err)
		}
	}
	if app.Use(component("db")) == nil {
		t.Fatal("duplicate accepted")
	}
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if app.Use(component("late")) == nil || app.Start(ctx) == nil {
		t.Fatal("mutated running app")
	}
	if err := app.Check(ctx); !errors.Is(err, failure) || strings.Count(err.Error(), "offline") != 3 {
		t.Fatalf("health: %v", err)
	}
	if err := app.Stop(ctx); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if err := app.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, " "); got != "+db +worker +cron -cron -worker -db" {
		t.Fatal(got)
	}
}

func TestValidationBeforeStart(t *testing.T) {
	for _, dep := range []string{"missing", "a"} {
		var app plugin.App
		if err := app.Use(plugin.Plugin{Name: "a", Requires: []string{"b"}, Start: func(context.Context) error { t.Fatal("started"); return nil }}); err != nil {
			t.Fatal(err)
		}
		if err := app.Use(plugin.Plugin{Name: "b", Requires: []string{dep}}); err != nil {
			t.Fatal(err)
		}
		if app.Start(context.Background()) == nil {
			t.Fatal("invalid graph accepted")
		}
	}
}

func TestStartupRollback(t *testing.T) {
	var app plugin.App
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stopped bool
	if err := app.Use(plugin.Plugin{Name: "one", Stop: func(ctx context.Context) error { stopped = ctx.Err() == nil; return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := app.Use(plugin.Plugin{Name: "two", Start: func(context.Context) error { cancel(); return ctx.Err() }}); err != nil {
		t.Fatal(err)
	}
	if err := app.Start(ctx); !errors.Is(err, context.Canceled) || !stopped {
		t.Fatalf("rollback: %v %v", err, stopped)
	}
}

func TestBackgroundJoin(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var app plugin.App
	exited := make(chan struct{})
	if err := app.Use(plugin.Background("worker", func(ctx context.Context) { <-ctx.Done(); close(exited) })); err != nil {
		t.Fatal(err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := app.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	default:
		t.Fatal("stop returned too early")
	}
}
