// Run with go run ./examples/events. No network or database is required.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/bernardoforcillo/drops/events"
	"github.com/bernardoforcillo/drops/jobs"
	"github.com/bernardoforcillo/drops/plugin"
	"github.com/bernardoforcillo/drops/storage"
)

type Uploaded struct {
	Key string `json:"key"`
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() (err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var files storage.Memory
	var bus events.Bus
	topic := events.Topic[Uploaded]("report.uploaded")
	_, err = topic.Subscribe(&bus, "preview", func(ctx context.Context, id string, e Uploaded) error {
		obj, err := files.Get(ctx, e.Key)
		if err != nil {
			return err
		}
		defer obj.Close()
		data, err := io.ReadAll(obj)
		if err != nil {
			return err
		}
		fmt.Printf("%s (%s): %s\n", e.Key, obj.ContentType, data)
		return nil
	})
	if err != nil {
		return err
	}

	out := events.Queue{Jobs: jobs.Queue{Store: &jobs.Memory{}}}
	done := make(chan jobs.Job, 1)
	worker := jobs.Worker{Queue: out.Jobs, OnResult: func(j jobs.Job) {
		if j.State == jobs.Done || j.State == jobs.Dead {
			done <- j
		}
	}}
	if err := events.Register(&worker, &bus); err != nil {
		return err
	}
	var app plugin.App
	if err := app.Use(worker.Plugin("events")); err != nil {
		return err
	}
	if err = app.Start(ctx); err != nil {
		return err
	}
	defer func() {
		stop, release := context.WithTimeout(context.Background(), time.Second)
		defer release()
		err = errors.Join(err, app.Stop(stop))
	}()

	const key = "reports/today.txt"
	if err := files.Put(ctx, key, strings.NewReader("42 orders"), storage.Options{ContentType: "text/plain"}); err != nil {
		return err
	}
	if _, err := topic.Publish(ctx, out, Uploaded{Key: key}); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case j := <-done:
		if j.State == jobs.Dead {
			return errors.New(j.LastError)
		}
		return nil
	}
}
