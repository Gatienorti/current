package current

import (
	"context"
	"errors"
	"slices"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/queue"
	"go.laravel.com/queue/redisqueue"
	"go.laravel.com/redis"
)

func (d *Dashboard) redisRetrySupported(ctx context.Context, job retainedFailure) bool {
	cfg := config.From(ctx)
	return !cfg.Queue.Failed.Discard && cfg.Queue.Failed.Table != "" &&
		slices.Contains(d.options.RedisRetryQueues, job.Connection) &&
		cfg.Queue.Connections[job.Connection].Driver == "redis" &&
		queueArgument.MatchString(job.Queue) && len(job.Payload) <= d.retryPayloadLimit(job.Connection) &&
		!job.FailedAt.Before(time.Now().Add(-retention))
}

func (d *Dashboard) retryPayloadLimit(connection string) int {
	if d.queueEncryption(connection) != nil {
		return maxJobCiphertext
	}
	return 1 << 20
}

// The three stock Laravel Go v0.2 Redis keys and the receipt share the queue's
// hash slot. The receipt outlives the retry eligibility window. It survives a
// lost reply and also survives a worker draining the job before SQL cleanup.
var pushRetry = goredis.NewScript(`
local state = redis.call('GET', KEYS[4])
if state == 'queued' then return 2 end
if state == 'uncertain' then return -1 end
for i, expected in ipairs({'list','hash','list'}) do
  local t = redis.call('TYPE', KEYS[i]).ok
  if t ~= 'none' and t ~= expected then return redis.error_reply('current retry queue key type mismatch') end
end
redis.call('SET', KEYS[4], 'uncertain', 'EX', 691200)
redis.call('HSET', KEYS[2], ARGV[1], ARGV[2])
redis.call('RPUSH', KEYS[1], ARGV[1])
redis.call('RPUSH', KEYS[3], 1)
redis.call('SET', KEYS[4], 'queued', 'KEEPTTL')
return 1
`)

type redisRetryDriver struct {
	*redisqueue.Driver
	client        redis.Client
	fingerprint   string
	newlyEnqueued bool
}

func (d *redisRetryDriver) Push(ctx context.Context, name string, payload []byte, delay time.Duration) error {
	if delay != 0 || !queueArgument.MatchString(name) {
		return errFailureChanged
	}
	base := "queues:{" + name + "}"
	keys := []string{base, base + ":payloads", base + ":notify", base + ":current-retry:" + d.fingerprint}
	result, err := pushRetry.Run(ctx, d.client, keys, "current-retry-"+d.fingerprint, payload).Int()
	if err != nil {
		return err
	}
	d.newlyEnqueued = result == 1
	if result != 1 && result != 2 {
		return errors.New("current: redis retry acceptance is uncertain")
	}
	return nil
}

func (d *Dashboard) retryOnRedis(ctx context.Context, expected retainedFailure) (bool, error) {
	if !d.redisRetrySupported(ctx, expected) {
		return false, errFailureChanged
	}
	cfg := config.From(ctx)
	conn := cfg.Queue.Connections[expected.Connection]
	client, err := redis.Manager(ctx).Client(conn.Connection)
	if err != nil {
		return false, err
	}
	current, exists, err := findStoredFailure(ctx, string(expected.ID))
	if err != nil {
		return false, err
	}
	fingerprint := retryFingerprint(expected)
	if !exists || retryFingerprint(current) != fingerprint {
		return false, errFailureChanged
	}
	driver := &redisRetryDriver{Driver: redisqueue.New(client, conn.BlockFor), client: client, fingerprint: fingerprint}
	// Let Laravel validate and encode the retry and reset its dispatch time.
	// The default one-record deletion by job ID is deliberately omitted.
	q, err := queue.New(queue.Config{Default: expected.Connection, Connections: map[string]queue.Connection{
		expected.Connection: {Driver: d.retryDriver(expected.Connection, driver)},
	}})
	if err != nil {
		return false, err
	}
	if err := q.Retry(ctx, expected.FailedJob); err != nil {
		return false, err
	}
	_, err = deleteFailureVersion(ctx, expected)
	return driver.newlyEnqueued, err
}

func deleteFailureVersion(ctx context.Context, job retainedFailure) (int64, error) {
	if name := config.From(ctx).Queue.Failed.Connection; name != "" {
		ctx = db.Connection(ctx, name)
	}
	return failureVersionQuery(ctx, job).Delete(ctx)
}

func failureVersionQuery(ctx context.Context, job retainedFailure) *db.Query {
	return db.Table(config.From(ctx).Queue.Failed.Table).On(db.From(ctx).Writer()).
		Where("id", "=", job.generation).
		Where("job_id", "=", string(job.ID)).
		Where("connection", "=", job.Connection).
		Where("queue", "=", job.Queue).
		Where("failed_at", "=", job.FailedAt).
		Where("payload", "=", string(job.Payload))
}
