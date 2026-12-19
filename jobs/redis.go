package jobs

import (
	"context"
	"encoding/json"
	"strconv"
)

// Redis accepts a caller-owned EVAL adapter returning a string reply.
// Prefix must be unique per queue. Use a common hash tag for Redis Cluster.
type Redis struct {
	Prefix string
	Eval   func(ctx context.Context, script string, keys []string, args ...any) (string, error)
}

// Two hashes hold the records and revisions. Ten sorted sets index live jobs
// by priority and due time. Scripts never decode the user's JSON payload.
func (r Redis) keys() []string {
	keys := []string{r.Prefix + ":records", r.Prefix + ":revisions"}
	for i := 0; i <= 9; i++ {
		keys = append(keys, r.Prefix+":due:"+strconv.Itoa(i))
	}
	return keys
}

func (r Redis) read(ctx context.Context, script string, arg any) (Job, error) {
	body, err := r.Eval(ctx, script, r.keys(), arg)
	if err != nil {
		return Job{}, err
	}
	if body == "" {
		return Job{}, ErrNotFound
	}
	return decode(body)
}

func (r Redis) Load(ctx context.Context, id string) (Job, error) {
	return r.read(ctx, `return redis.call('HGET',KEYS[1],ARGV[1]) or ''`, id)
}

func (r Redis) Next(ctx context.Context, now int64) (Job, error) {
	return r.read(ctx, `
 for i=#KEYS,3,-1 do
   local ids=redis.call('ZRANGEBYSCORE',KEYS[i],'-inf',ARGV[1],'LIMIT',0,1)
   if #ids>0 then return redis.call('HGET',KEYS[1],ids[1]) or '' end
 end
 return ''`, now)
}

func (r Redis) Swap(ctx context.Context, old string, j Job) error {
	body, err := json.Marshal(j)
	if err != nil {
		return err
	}
	index := 0
	if j.State == Pending || j.State == Running {
		index = j.Priority + 3
	}
	return r.write(ctx, j.ID, old, j.Revision, string(body), index, j.Due)
}

func (r Redis) Delete(ctx context.Context, id, rev string) error {
	return r.write(ctx, id, rev, "", "", 0, 0)
}

func (r Redis) write(ctx context.Context, args ...any) error {
	result, err := r.Eval(ctx, `
 local id=ARGV[1]
 local old=redis.call('HGET',KEYS[2],id) or ''
 if not (old == ARGV[2]) then return 'conflict' end
 for i=3,#KEYS do redis.call('ZREM',KEYS[i],id) end
 if ARGV[3]=='' then
   redis.call('HDEL',KEYS[1],id)
   redis.call('HDEL',KEYS[2],id)
 else
   redis.call('HSET',KEYS[1],id,ARGV[4])
   redis.call('HSET',KEYS[2],id,ARGV[3])
   local i=tonumber(ARGV[5])
   if i>0 then redis.call('ZADD',KEYS[i],ARGV[6],id) end
 end
 return 'ok'`, r.keys(), args...)
	if err != nil {
		return err
	}
	if result != "ok" {
		return ErrConflict
	}
	return nil
}
