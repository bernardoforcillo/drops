package duckdb_test

import (
	"context"

	"github.com/bernardoforcillo/drops"
)

// panicDriver fails the test the moment anything reaches it: the
// statements it is used with must be refused before they are sent.
type panicDriver struct{}

func (panicDriver) Exec(context.Context, string, ...any) (drops.Result, error) {
	panic("a refused statement reached the driver")
}

func (panicDriver) Query(context.Context, string, ...any) (drops.Rows, error) {
	panic("a refused statement reached the driver")
}

func (panicDriver) Begin(context.Context) (drops.Tx, error) {
	panic("a refused statement reached the driver")
}
