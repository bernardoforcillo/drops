package duckdb

import (
	"context"

	"github.com/bernardoforcillo/drops"
)

// Tracer is the part of a tracer drops needs to open a span around
// each statement — a subset of OpenTelemetry's trace.Tracer, declared
// here so drops imports no tracing library. Bridge it to the real one
// with a few lines of adapter. Implementations must be safe for
// concurrent use.
type Tracer interface {
	Start(ctx context.Context, name string) (context.Context, Span)
}

// Span is the handle Tracer.Start returns.
type Span interface {
	SetAttribute(key string, value any)
	RecordError(err error)
	End()
}

// Attribute keys set on every span, as constants so dashboards can
// match them.
const (
	AttrStatement    = "db.statement"
	AttrArgsCount    = "db.args.count"
	AttrSystem       = "db.system"
	AttrOperation    = "db.operation"
	AttrSystemDuckDB = "duckdb"
)

// WithTracer returns a copy of db that opens a span around each
// statement. Nil removes the tracer.
func (db *DB) WithTracer(t Tracer) *DB {
	cp := *db
	cp.tracer = t
	return &cp
}

// Tracer returns the installed tracer, or nil.
func (db *DB) Tracer() Tracer { return db.tracer }

// span opens a span for one statement, or returns a no-op one.
func (db *DB) span(ctx context.Context, op, sql string, args []any) (context.Context, Span) {
	if db.tracer == nil {
		return ctx, noopSpan{}
	}
	ctx, sp := db.tracer.Start(ctx, "duckdb."+op)
	sp.SetAttribute(AttrSystem, AttrSystemDuckDB)
	sp.SetAttribute(AttrOperation, op)
	sp.SetAttribute(AttrStatement, sql)
	sp.SetAttribute(AttrArgsCount, len(args))
	return ctx, sp
}

type noopSpan struct{}

func (noopSpan) SetAttribute(string, any) {}
func (noopSpan) RecordError(error)        {}
func (noopSpan) End()                     {}

// LoggerFunc and LoggerOptions are drops' dialect-neutral logging
// types, re-exported so every dialect installs a logger the same way.
type (
	LoggerFunc    = drops.LoggerFunc
	LoggerOptions = drops.LoggerOptions
)

// LoggerHook returns drops.LoggerHook: a hook that logs each
// statement. Install it with WithHook.
func LoggerHook(log LoggerFunc, opts ...LoggerOptions) drops.Hook {
	return drops.LoggerHook(log, opts...)
}
