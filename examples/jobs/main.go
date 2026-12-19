// Run with go run ./examples/jobs. No database or external service needed.
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/bernardoforcillo/drops/jobs"
	"github.com/bernardoforcillo/drops/plugin"
)

type Report struct{ Project string }

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	q := jobs.Queue{Store: &jobs.Memory{}}
	completed := make(chan jobs.Job, 1)
	worker := jobs.Worker{
		Queue: q, Concurrency: 2,
		OnError:  func(err error) { log.Print(err) },
		OnResult: func(j jobs.Job) { completed <- j },
	}
	err = jobs.Register(&worker, "report", func(_ context.Context, id string, r Report) error {
		fmt.Println("Building report for", r.Project)
		return nil
	})
	if err != nil {
		return err
	}
	var app plugin.App
	if err = app.Use(worker.Plugin("reports")); err != nil {
		return err
	}
	if _, err = q.Enqueue(ctx, "report", Report{"drops"}, jobs.Options{Key: "weekly"}); err != nil {
		return err
	}
	if err = app.Start(ctx); err != nil {
		return err
	}
	defer func() {
		shutdown, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if stopErr := app.Stop(shutdown); err == nil {
			err = stopErr
		}
	}()
	if err = app.Check(ctx); err != nil {
		return err
	}
	select {
	case result := <-completed:
		fmt.Println(result.Kind, result.State)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
