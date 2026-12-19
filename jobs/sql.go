package jobs

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/bernardoforcillo/drops"
)

// SQL stores independent named queues in drops_jobs. It accepts a PostgreSQL
// or SQLite driver, including a drops.Tx for transactional enqueue.
type SQL struct {
	Driver drops.Driver
	Queue  string
}

// Ensure creates the shared table and polling index. Run once before use.
func (s SQL) Ensure(ctx context.Context) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS drops_jobs (
 queue TEXT NOT NULL, id TEXT NOT NULL, revision TEXT NOT NULL,
 priority INTEGER NOT NULL, due BIGINT, body TEXT NOT NULL,
 PRIMARY KEY (queue,id))`,
		`CREATE INDEX IF NOT EXISTS drops_jobs_due ON drops_jobs
 (queue,priority DESC,due,id) WHERE due IS NOT NULL`,
	} {
		if _, err := s.Driver.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func (s SQL) read(ctx context.Context, query string, arg any) (Job, error) {
	rows, err := s.Driver.Query(ctx, query, s.Queue, arg)
	if err != nil {
		return Job{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return Job{}, err
		}
		return Job{}, ErrNotFound
	}
	var body string
	if err := rows.Scan(&body); err != nil {
		return Job{}, err
	}
	if err := rows.Close(); err != nil {
		return Job{}, err
	}
	if err := rows.Err(); err != nil {
		return Job{}, err
	}
	return decode(body)
}

func decode(body string) (Job, error) {
	var j Job
	err := json.Unmarshal([]byte(body), &j)
	return j, err
}

func (s SQL) Load(ctx context.Context, id string) (Job, error) {
	return s.read(ctx, "SELECT body FROM drops_jobs WHERE queue=$1 AND id=$2", id)
}

func (s SQL) Next(ctx context.Context, now int64) (Job, error) {
	return s.read(ctx, `SELECT body FROM drops_jobs WHERE queue=$1 AND due <= $2
 ORDER BY priority DESC,due,id LIMIT 1`, now)
}

func (s SQL) Swap(ctx context.Context, old string, j Job) error {
	body, err := json.Marshal(j)
	if err != nil {
		return err
	}
	var due any
	if j.State == Pending || j.State == Running {
		due = j.Due
	}
	args := []any{j.Revision, j.Priority, due, string(body), s.Queue, j.ID}
	stmt := `INSERT INTO drops_jobs (revision,priority,due,body,queue,id)
 VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (queue,id) DO NOTHING`
	if old != "" {
		stmt = `UPDATE drops_jobs SET revision=$1,priority=$2,due=$3,body=$4
 WHERE queue=$5 AND id=$6 AND revision=$7`
		args = append(args, old)
	}
	return s.write(ctx, stmt, args...)
}

func (s SQL) Delete(ctx context.Context, id, rev string) error {
	return s.write(ctx, "DELETE FROM drops_jobs WHERE queue=$1 AND id=$2 AND revision=$3", s.Queue, id, rev)
}

func (s SQL) write(ctx context.Context, stmt string, args ...any) error {
	res, err := s.Driver.Exec(ctx, stmt, args...)
	if err != nil {
		return err
	}
	if res == nil {
		return errors.New("jobs: driver did not return affected row count")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrConflict
	}
	return nil
}
