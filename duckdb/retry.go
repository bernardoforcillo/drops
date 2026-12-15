package duckdb

import (
	"context"
	"errors"
	"math/rand"
	"strings"
	"time"
)

// ErrConflict is what DuckDB's optimistic concurrency control reports
// when two transactions write the same row: the second write fails at
// once ("TransactionContext Error: Conflict on update!") instead of
// waiting for the first to finish. The driver does not wrap a sentinel,
// so [IsConflict] recognises the message; ErrConflict is what a
// [RetryPolicy] names to retry on it.
var ErrConflict = errors.New("drops/duckdb: write-write conflict with a concurrent transaction")

// IsConflict reports whether err is a DuckDB write-write conflict —
// the error a retry of the whole transaction can cure. That includes
// the one a DuckLake catalogue raises at commit ("Transaction conflict -
// attempting to ..."), when another process committed first.
//
// A duplicate key reported at commit is not one: it is a constraint
// the data violates, and running the same transaction again violates
// it again.
func IsConflict(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrConflict) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "TransactionContext Error") &&
		(strings.Contains(msg, "Conflict on") || strings.Contains(msg, "Transaction conflict - "))
}

// RetryPolicy says how InTx reacts to a failed transaction. Without
// one, InTx runs its callback once.
//
//	db := duckdb.New(drv).WithRetry(duckdb.DefaultRetryPolicy())
//
// With one, InTx re-runs the whole callback, in a fresh transaction,
// up to MaxAttempts times while the error is retryable, sleeping
// Backoff(attempt) in between. The callback must therefore be safe to
// run more than once — which a transaction that was rolled back
// already is, as far as the database is concerned.
type RetryPolicy struct {
	// MaxAttempts caps the number of runs. Values below 1 mean 1.
	MaxAttempts int

	// Errors are the retryable errors, matched with errors.Is — and,
	// for ErrConflict, by [IsConflict]. Empty means nothing is
	// retried.
	Errors []error

	// Backoff returns the wait after the attempt-th run (1-based). Nil
	// means no wait.
	Backoff func(attempt int) time.Duration
}

func (p RetryPolicy) retryable(err error) bool {
	for _, target := range p.Errors {
		if errors.Is(err, target) || (target == ErrConflict && IsConflict(err)) {
			return true
		}
	}
	return false
}

func (p RetryPolicy) attempts() int {
	if p.MaxAttempts < 1 {
		return 1
	}
	return p.MaxAttempts
}

// DefaultRetryPolicy retries a write-write conflict up to five runs in
// all, backing off exponentially from 5ms with jitter, capped at 500ms.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts: 5,
		Errors:      []error{ErrConflict},
		Backoff:     ExponentialJitter(5*time.Millisecond, 500*time.Millisecond),
	}
}

// ExponentialJitter returns a backoff that doubles from base each
// attempt, caps at maxWait, and adds up to base of jitter so that
// transactions that conflicted together do not retry together.
func ExponentialJitter(base, maxWait time.Duration) func(attempt int) time.Duration {
	if base <= 0 {
		base = 5 * time.Millisecond
	}
	if maxWait < base {
		maxWait = base * 256
	}
	return func(attempt int) time.Duration {
		shift := attempt - 1
		if shift < 0 {
			shift = 0
		}
		if shift > 30 {
			shift = 30
		}
		d := base << shift
		if d > maxWait || d <= 0 {
			d = maxWait
		}
		return d + time.Duration(rand.Int63n(int64(base)))
	}
}

// WithRetry returns a copy of db whose InTx follows policy. The zero
// RetryPolicy removes a policy.
func (db *DB) WithRetry(policy RetryPolicy) *DB {
	cp := *db
	if policy.MaxAttempts == 0 && len(policy.Errors) == 0 && policy.Backoff == nil {
		cp.retry = nil
	} else {
		cp.retry = &policy
	}
	return &cp
}

// RetryPolicy returns the installed policy, or the zero value.
func (db *DB) RetryPolicy() RetryPolicy {
	if db.retry == nil {
		return RetryPolicy{}
	}
	return *db.retry
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
