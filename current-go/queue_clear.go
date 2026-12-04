package current

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/config"
	"go.laravel.com/redis"
)

const clearPageSize = 100

type clearResult struct {
	Removed int64
	More    bool
}

// Detach ready and delayed lists atomically. Workers never read the staged
// keys, and newly dispatched or subsequently released jobs stay in live lists.
// The hash retains one unacknowledged page until history projection commits.
var redisClearWaiting = goredis.NewScript(`
local live, delayed, reserved, payloads, attempts, notify, stage, later, state, receipt = unpack(KEYS)
local command, operation = ARGV[1], ARGV[2]
local active = redis.call('HGET',state,'id')
if command=='start' or command=='continue' then
  local done=redis.call('GET',receipt)
  if done then return {operation,tonumber(done),'0',0,'[]',0} end
  if command=='continue' and active~=operation then return {} end
  if active and active~=operation then return redis.error_reply('resume the active clear') end
end
if command=='start' and not active then
  if redis.call('EXISTS',stage,later)>0 then return redis.error_reply('unexpected staged work') end
  if redis.call('EXISTS',live)==1 then redis.call('RENAME',live,stage) end
  if redis.call('EXISTS',delayed)==1 then redis.call('RENAME',delayed,later) end
  redis.call('DEL',notify)
  local clock=redis.call('TIME')
  redis.call('HSET',state,'id',operation,'count',0,'seq',0,'at',clock[1]*1000+math.floor(clock[2]/1000))
  active=operation
end
if not active or (command=='ack' and active~=operation) then return {} end
if command=='ack' and redis.call('HGET',state,'seq')==ARGV[3] then
  redis.call('HDEL',state,'page')
end
local page=redis.call('HGET',state,'page')
if not page and command~='ack' then
  local ids=redis.call('LPOP',stage,100) or {}
  local delayedIDs=redis.call('ZPOPMIN',later,100-#ids)
  for i=1,#delayedIDs,2 do table.insert(ids,delayedIDs[i]) end
  if #ids>0 then
    local jobs={}
    for _,id in ipairs(ids) do
      if not redis.call('ZSCORE',reserved,id) then
        local size=redis.call('HSTRLEN',payloads,id)
        if size>0 and size<=98304 then
          local ok,event=pcall(cjson.decode,redis.call('HGET',payloads,id))
          if ok and type(event)=='table' and event.version==1 and type(event.id)=='string'
            and #event.id>0 and #event.id<=100 then table.insert(jobs,event.id) end
        end
        redis.call('HDEL',payloads,id)
        redis.call('HDEL',attempts,id)
      end
    end
    page=cjson.encode(jobs)
    redis.call('HSET',state,'page',page)
    redis.call('HINCRBY',state,'seq',1)
    redis.call('HINCRBY',state,'count',#ids)
  end
end
local count=tonumber(redis.call('HGET',state,'count'))
local seq=redis.call('HGET',state,'seq')
local more=redis.call('EXISTS',stage,later)
local at=tonumber(redis.call('HGET',state,'at'))
if more==0 and not page then
  if command=='ack' then
    redis.call('SET',receipt,count,'EX',86400)
    redis.call('DEL',state)
  end
end
return {active,count,seq,more,page or '[]',at}
`)

func redisClearKeys(name, operation string) []string {
	base := "queues:{" + name + "}"
	return []string{base, base + ":delayed", base + ":reserved", base + ":payloads", base + ":attempts", base + ":notify",
		base + ":current-clear:ready", base + ":current-clear:delayed", base + ":current-clear:state", base + ":current-clear:receipt:" + operation}
}

func (d *Dashboard) clearWaiting(ctx context.Context, route QueueRoute, operation string, resume bool) (clearResult, error) {
	conn := config.From(ctx).Queue.Connections[route.Connection]
	switch conn.Driver {
	case "database":
		return d.clearDatabaseWaiting(ctx, route, conn, operation, resume)
	case "redis":
		return d.clearRedisWaiting(ctx, route, conn.Connection, operation, resume)
	default:
		return clearResult{}, errors.New("current: unsupported queue clear connection")
	}
}

func (d *Dashboard) clearRedisWaiting(ctx context.Context, route QueueRoute, name, operation string, resume bool) (clearResult, error) {
	client, err := redis.Manager(ctx).Client(name)
	if err != nil {
		return clearResult{}, err
	}
	command := "start"
	if resume {
		command = "resume"
	}
	for range 20 {
		page, err := redisClearWaiting.Run(ctx, client, redisClearKeys(route.Queue, operation), command, operation).Slice()
		if err != nil || len(page) == 0 {
			return clearResult{}, err
		}
		if len(page) != 6 {
			return clearResult{}, errors.New("current: invalid queue clear page")
		}
		op, ok1 := page[0].(string)
		count, ok2 := page[1].(int64)
		seq, ok3 := page[2].(string)
		more, ok4 := page[3].(int64)
		raw, ok5 := page[4].(string)
		at, ok6 := page[5].(int64)
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
			return clearResult{}, errors.New("current: invalid queue clear receipt")
		}
		var ids []string
		if raw != "{}" {
			if err := json.Unmarshal([]byte(raw), &ids); err != nil {
				return clearResult{}, err
			}
		}
		if len(ids) > 0 {
			if err := d.projectCleared(ctx, route, at, ids); err != nil {
				return clearResult{}, err
			}
		}
		if err := redisClearWaiting.Run(ctx, client, redisClearKeys(route.Queue, op), "ack", op, seq).Err(); err != nil {
			return clearResult{}, err
		}
		if more == 0 {
			return clearResult{Removed: count}, nil
		}
		command, operation = "continue", op
	}
	return clearResult{More: true}, nil
}

func (d *Dashboard) projectCleared(ctx context.Context, route QueueRoute, at int64, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO cleared_enqueues(job_id,connection,queue,observed) VALUES(?,?,?,?)
			ON CONFLICT(job_id,connection,queue) DO UPDATE SET observed=excluded.observed WHERE excluded.observed>=cleared_enqueues.observed`,
			id, route.Connection, route.Queue, at); err != nil {
			return fmt.Errorf("current: project queue clear: %w", err)
		}
	}
	return tx.Commit()
}
