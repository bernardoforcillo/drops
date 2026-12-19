package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bernardoforcillo/drops/plugin"
)

// Schedule enqueues once per matching UTC minute. Replicas sharing a Store
// deduplicate using the schedule name, kind and minute. Missed minutes during
// downtime are not backfilled.
type Schedule struct {
	queue      Queue
	name, kind string
	body       json.RawMessage
	fields     [5]uint64
	starDay    bool
}

// Cron accepts five numeric fields (minute, hour, day, month, weekday).
// Sunday is 0. Lists, ranges, wildcards and steps are supported.
func (q Queue) Cron(name, expr, kind string, payload any) (Schedule, error) {
	s := Schedule{queue: q, name: name, kind: kind}
	parts := strings.Fields(expr)
	if len(parts) != 5 || name == "" || kind == "" || q.Store == nil {
		return Schedule{}, fmt.Errorf("jobs: invalid schedule %q", expr)
	}
	for i, bounds := range [5][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 6}} {
		mask := parseField(parts[i], bounds[0], bounds[1])
		if mask == 0 {
			return Schedule{}, fmt.Errorf("jobs: invalid cron field %q", parts[i])
		}
		s.fields[i] = mask
	}
	s.starDay = strings.HasPrefix(parts[2], "*") || strings.HasPrefix(parts[4], "*")
	body, err := json.Marshal(payload)
	s.body = body
	return s, err
}

func parseField(expr string, lo, hi int) uint64 {
	var mask uint64
	for _, part := range strings.Split(expr, ",") {
		base, str, hasStep := strings.Cut(part, "/")
		step := 1
		var err error
		if hasStep {
			step, err = strconv.Atoi(str)
			if err != nil || step < 1 || step > hi-lo+1 {
				return 0
			}
		}
		first, last := lo, hi
		if base != "*" {
			left, right, isRange := strings.Cut(base, "-")
			first, err = strconv.Atoi(left)
			if err != nil {
				return 0
			}
			last = first
			if isRange {
				last, err = strconv.Atoi(right)
				if err != nil {
					return 0
				}
			} else if hasStep {
				return 0
			}
		}
		if first < lo || last > hi || last < first {
			return 0
		}
		for n := first; n <= last; n += step {
			mask |= 1 << n
		}
	}
	return mask
}

// Tick returns an empty ID outside matching minutes.
func (s Schedule) Tick(ctx context.Context, at time.Time) (string, error) {
	t := at.UTC().Truncate(time.Minute)
	match := func(i, v int) bool { return s.fields[i]&(1<<v) != 0 }
	day, weekday := match(2, t.Day()), match(4, int(t.Weekday()))
	ok := day || weekday
	if s.starDay {
		ok = day && weekday
	}
	if !ok || !match(0, t.Minute()) || !match(1, t.Hour()) || !match(3, int(t.Month())) {
		return "", nil
	}
	key := fmt.Sprintf("cron:%s:%d", s.name, t.Unix())
	return s.queue.Enqueue(ctx, s.kind, s.body, Options{Key: key, At: t})
}

// Run checks the current minute immediately, then each minute until stopped.
// On a store failure it retries within the minute and reports the error.
func (s Schedule) Run(ctx context.Context, report func(error)) {
	for ctx.Err() == nil {
		now := time.Now()
		_, err := s.Tick(ctx, now)
		wait := time.Until(now.Truncate(time.Minute).Add(time.Minute))
		if err != nil {
			if report != nil {
				report(err)
			}
			wait = min(wait, time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Plugin starts a scheduler and joins it on shutdown.
func (s Schedule) Plugin(report func(error), requires ...string) plugin.Plugin {
	return plugin.Background("cron:"+s.name, func(ctx context.Context) { s.Run(ctx, report) }, requires...)
}
