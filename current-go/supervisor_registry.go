package current

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/redis"
)

type SupervisorRegistryOptions struct {
	RedisConnection, Namespace string
	// Host is required on supervisors. Dashboard-only processes may omit it.
	Host string
	// RemoteControl opts in to pause, resume, and restart over this private registry.
	RemoteControl bool
}

func (o *SupervisorRegistryOptions) validate(local bool) error {
	if o.RedisConnection == "" || !telemetryNamespace.MatchString(o.Namespace) ||
		(local || o.Host != "") && !queueArgument.MatchString(o.Host) {
		return errors.New("current: invalid supervisor registry configuration")
	}
	return nil
}

func (o *SupervisorRegistryOptions) prefix() string {
	return "current:{" + o.Namespace + "}:fleet:"
}

type fleetNode struct {
	Target       string
	Host         string
	Health       supervisorHealth
	Controllable bool
}

var publishFleet = goredis.NewScript(`
local now = tonumber(redis.call('TIME')[1])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now-75)
local owner = redis.call('GET', KEYS[3])
if owner and owner ~= ARGV[2] then return 0 end
if not redis.call('ZSCORE', KEYS[1], ARGV[1]) and redis.call('ZCARD', KEYS[1]) >= 128 then return 0 end
redis.call('SET', KEYS[2], ARGV[3], 'EX', 75)
redis.call('ZADD', KEYS[1], now, ARGV[1])
redis.call('EXPIRE', KEYS[1], 75)
redis.call('SET', KEYS[3], ARGV[2], 'EX', 8)
return 1
`)

var readFleet = goredis.NewScript(`
local now = tonumber(redis.call('TIME')[1])
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now-75)
return {now, redis.call('ZRANGE', KEYS[1], 0, 127, 'WITHSCORES')}
`)

func (o *SupervisorRegistryOptions) fleet(ctx context.Context) ([]fleetNode, bool, error) {
	client, err := redis.Manager(ctx).Client(o.RedisConnection)
	if err != nil {
		return nil, false, err
	}
	prefix := o.prefix()
	reply, err := readFleet.Run(ctx, client, []string{prefix + "index"}).Slice()
	if err != nil {
		return nil, false, err
	}
	if len(reply) != 2 {
		return nil, false, errors.New("current: invalid fleet index")
	}
	now, ok := reply[0].(int64)
	index, valid := reply[1].([]any)
	if !ok || !valid || len(index)%2 != 0 {
		return nil, false, errors.New("current: invalid fleet index")
	}
	keys := make([]string, 0, len(index)/2)
	pipe := client.Pipeline()
	var records []*goredis.StringCmd
	var ages []time.Duration
	partial := len(index) >= 256
	for i := 0; i < len(index); i += 2 {
		target, _ := index[i].(string)
		score, _ := index[i+1].(string)
		if !validFleetTarget(target) {
			partial = true
			continue
		}
		recorded, err := strconv.ParseInt(score, 10, 64)
		if err != nil {
			partial = true
			continue
		}
		keys = append(keys, target)
		records = append(records, pipe.Get(ctx, prefix+"record:"+target))
		ages = append(ages, time.Duration(now-recorded)*time.Second)
	}
	if len(records) == 0 {
		return nil, partial, nil
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, goredis.Nil) {
		return nil, false, err
	}
	var result []fleetNode
	for i, record := range records {
		data, err := record.Result()
		var node fleetNode
		if err != nil || len(data) > 64<<10 || json.Unmarshal([]byte(data), &node) != nil ||
			node.Target != keys[i] || node.Target != node.Host+"/"+node.Health.Instance ||
			!poolName.MatchString(node.Health.Instance) || !queueArgument.MatchString(node.Host) ||
			len(node.Health.Pools) > 256 {
			partial = true
			continue
		}
		if ages[i] > 6*time.Second || ages[i] < 0 {
			node.Controllable = false
			if node.Health.State != "stopped" && node.Health.State != "failed" {
				node.Health.State = "stale"
			}
		}
		result = append(result, node)
	}
	slices.SortFunc(result, func(a, b fleetNode) int { return strings.Compare(a.Target, b.Target) })
	return result, partial, nil
}

func validFleetTarget(target string) bool {
	host, instance, ok := strings.Cut(target, "/")
	return ok && queueArgument.MatchString(host) && poolName.MatchString(instance)
}

type fleetCommand struct{ ID, Owner, Pool, Action string }

var queueFleetCommand = goredis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('SET', KEYS[2], ARGV[2], 'EX', 4, 'NX') and 1 or 0
`)

var takeFleetCommand = goredis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return nil end
return redis.call('GETDEL', KEYS[2])
`)

var errFleetChanged = errors.New("current: supervisor generation changed or command already pending")

func (o *SupervisorRegistryOptions) control(ctx context.Context, target, owner, pool, action string) error {
	if !o.RemoteControl || !validFleetTarget(target) ||
		!supervisorCommandAllowed(action, pool) || !supervisorOwner.MatchString(owner) {
		return errFleetChanged
	}
	client, err := redis.Manager(ctx).Client(o.RedisConnection)
	if err != nil {
		return err
	}
	prefix := o.prefix()
	command := fleetCommand{ID: rand.Text(), Owner: owner, Pool: pool, Action: action}
	payload, err := json.Marshal(command)
	if err != nil {
		return err
	}
	accepted, err := queueFleetCommand.Run(ctx, client,
		[]string{prefix + "owner:" + target, prefix + "command:" + target}, owner, payload).Int()
	if err != nil {
		return err
	}
	if accepted != 1 {
		return errFleetChanged
	}
	ticker := time.NewTicker(75 * time.Millisecond)
	defer ticker.Stop()
	for {
		result, err := client.Get(ctx, prefix+"reply:"+command.ID).Result()
		if err == nil {
			if result == "accepted" {
				return nil
			}
			return errFleetChanged
		}
		if !errors.Is(err, goredis.Nil) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (d *Dashboard) fleetTick(parent context.Context, publish bool) {
	registry, local := d.options.SupervisorRegistry, d.options.Supervisor
	if registry == nil || local == nil {
		return
	}
	h, err := local.health()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 300*time.Millisecond)
	defer cancel()
	client, err := redis.Manager(ctx).Client(registry.RedisConnection)
	if err != nil {
		return
	}
	prefix := registry.prefix()
	target := registry.Host + "/" + h.Instance
	node := fleetNode{Target: target, Host: registry.Host, Health: *h, Controllable: registry.RemoteControl && (h.State == "running" || h.State == "paused")}
	if publish {
		payload, err := json.Marshal(node)
		if err != nil {
			return
		}
		if len(payload) > 64<<10 {
			node.Health.Pools = nil
			node.Health.State = "partial"
			node.Controllable = false
			payload, _ = json.Marshal(node)
		}
		if accepted, err := publishFleet.Run(ctx, client, []string{
			prefix + "index", prefix + "record:" + target, prefix + "owner:" + target,
		}, target, h.Owner, payload).Int(); err != nil || accepted != 1 {
			return
		}
		if h.State == "stopped" || h.State == "failed" {
			_ = releaseFleet.Run(ctx, client, []string{prefix + "owner:" + target}, h.Owner).Err()
		}
	}
	if !node.Controllable {
		return
	}
	raw, err := takeFleetCommand.Run(ctx, client, []string{
		prefix + "owner:" + target, prefix + "command:" + target,
	}, h.Owner).Text()
	if err != nil {
		return
	}
	var command fleetCommand
	if len(raw) > 1024 || json.Unmarshal([]byte(raw), &command) != nil || !telemetryNamespace.MatchString(command.ID) {
		return
	}
	reply := "rejected"
	if command.Owner == h.Owner && supervisorCommandAllowed(command.Action, command.Pool) && (command.Action == "stop" || local.hasPool(command.Pool)) {
		signalCtx, stop := context.WithTimeout(context.WithoutCancel(parent), time.Second)
		if local.signal(signalCtx, h, command.Action, command.Pool, nil) == nil {
			reply = "accepted"
		}
		stop()
	}
	replied, stop := context.WithTimeout(context.WithoutCancel(parent), 300*time.Millisecond)
	defer stop()
	_ = client.Set(replied, prefix+"reply:"+command.ID, reply, 10*time.Second).Err()
}

var releaseFleet = goredis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end
return 0
`)
