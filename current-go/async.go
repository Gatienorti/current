package current

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/console"
	"go.laravel.com/redis"
	"go.laravel.com/web"
)

type AsyncOptions struct {
	// RedisConnection must point at a dedicated telemetry key space. Use Redis 7+.
	RedisConnection string
	Namespace       string
	MaxPending      int
}

var telemetryNamespace = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,48}$`)

func (o *AsyncOptions) validate() error {
	if o.RedisConnection == "" || !telemetryNamespace.MatchString(o.Namespace) || o.MaxPending < 0 || o.MaxPending > 50000 {
		return errors.New("current: invalid async telemetry configuration")
	}
	return nil
}

func (o *AsyncOptions) client(ctx context.Context) (redis.Client, error) {
	return redis.Manager(ctx).Client(o.RedisConnection)
}

func (o *AsyncOptions) keys() (stream, lease, health string) {
	prefix := "current:{" + o.Namespace + "}:"
	return prefix + "observations", prefix + "collect", prefix + "health"
}

type observationPacket struct {
	Version int           `json:"version"`
	ID      string        `json:"id"`
	Events  []observation `json:"events"`
}

const maxPacketBytes = 128 * 1024
const collectorGroup = "current-v1"

var enqueuePacket = goredis.NewScript(`
if redis.call('XLEN',KEYS[1]) >= tonumber(ARGV[1]) then
  redis.call('HINCRBY',KEYS[2],'dropped',tonumber(ARGV[3])); return 0
end
redis.call('XADD',KEYS[1],'*','packet',ARGV[2])
redis.call('HINCRBY',KEYS[2],'accepted',tonumber(ARGV[3])); return 1
`)

func (d *Dashboard) publish(ctx context.Context, events []observation) {
	o := d.options.Async
	stream, _, health := o.keys()
	limit := o.MaxPending
	if limit == 0 {
		limit = 2000
	}
	packet, err := json.Marshal(observationPacket{Version: 1, ID: rand.Text(), Events: events})
	if err != nil || len(packet) > maxPacketBytes {
		d.record(ctx, func(context.Context) error { return errors.New("current: oversized observation packet") })
		return
	}
	d.record(ctx, func(ctx context.Context) error {
		client, err := o.client(ctx)
		if err != nil {
			return err
		}
		saved, err := enqueuePacket.Run(ctx, client, []string{stream, health}, limit, string(packet), len(events)).Int()
		if err == nil && saved == 0 {
			return errors.New("current: async telemetry queue is full")
		}
		return err
	})
}

type collectCommand struct{ dashboard *Dashboard }

func (*collectCommand) Name() string        { return "current:collect" }
func (*collectCommand) Description() string { return "Persist queued Current telemetry" }
func (*collectCommand) LongRunning() bool   { return true }

var renewCollector = goredis.NewScript(`
if redis.call('GET',KEYS[1]) ~= ARGV[1] then return 0 end
redis.call('PEXPIRE',KEYS[1],12000); return 1
`)
var releaseCollector = goredis.NewScript(`
if redis.call('GET',KEYS[1]) == ARGV[1] then return redis.call('DEL',KEYS[1]) end
return 0
`)
var completePacket = goredis.NewScript(`
if redis.call('GET',KEYS[2]) ~= ARGV[1] then return 0 end
if redis.call('XACK',KEYS[1],ARGV[2],ARGV[3]) == 0 then return 0 end
redis.call('XDEL',KEYS[1],ARGV[3])
redis.call('HINCRBY',KEYS[3],ARGV[4],tonumber(ARGV[5]))
return 1
`)

func (c *collectCommand) Run(ctx context.Context, output *console.Console) error {
	o := c.dashboard.options.Async
	client, err := o.client(ctx)
	if err != nil {
		return err
	}
	stream, lease, health := o.keys()
	owner := rand.Text()
	got, err := client.SetNX(ctx, lease, owner, 12*time.Second).Result()
	if err != nil {
		return err
	}
	if !got {
		return errors.New("current: another collector holds ownership")
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = releaseCollector.Run(shutdown, client, []string{lease}, owner).Err()
	}()
	if err := client.XGroupCreateMkStream(ctx, stream, collectorGroup, "0").Err(); err != nil && !goredis.HasErrorPrefix(err, "BUSYGROUP") {
		return err
	}
	output.Line("Current telemetry collector running.")
	renew := func(ctx context.Context) error {
		active, err := renewCollector.Run(ctx, client, []string{lease}, owner).Int()
		if err != nil {
			return err
		}
		if active != 1 {
			return errors.New("current: collector ownership lost")
		}
		return nil
	}
	for ctx.Err() == nil {
		if err := renew(ctx); err != nil {
			return err
		}
		// Reclaim prior pending messages before reading newer entries, including
		// those left after SQL committed but before Redis acknowledged them.
		pending, _, err := client.XAutoClaim(ctx, &goredis.XAutoClaimArgs{
			Stream: stream, Group: collectorGroup, Consumer: owner, Start: "0-0", Count: 20,
		}).Result()
		if err != nil && err != goredis.Nil {
			return err
		}
		messages := pending
		if len(messages) == 0 {
			newStreams, err := client.XReadGroup(ctx, &goredis.XReadGroupArgs{
				Group: collectorGroup, Consumer: owner, Streams: []string{stream, ">"}, Count: 20, Block: 500 * time.Millisecond,
			}).Result()
			if ctx.Err() != nil {
				break
			}
			if err != nil && err != goredis.Nil {
				return err
			}
			if len(newStreams) > 0 {
				messages = newStreams[0].Messages
			}
		}
		for _, msg := range messages {
			if ctx.Err() != nil {
				return nil
			}
			work, stop := context.WithTimeout(ctx, 3*time.Second)
			err := renew(work)
			if err == nil {
				var count int
				var outcome string
				count, outcome, err = c.dashboard.commitPacket(work, msg)
				if err == nil {
					n, e := completePacket.Run(work, client, []string{stream, lease, health}, owner, collectorGroup, msg.ID, outcome, count).Int()
					if e != nil {
						err = e
					} else if n != 1 {
						err = errors.New("current: telemetry acknowledgment not confirmed")
					}
				}
			}
			stop()
			if err != nil {
				return fmt.Errorf("current: telemetry remains unacknowledged: %w", err)
			}
		}
	}
	return nil
}

func (d *Dashboard) commitPacket(ctx context.Context, msg goredis.XMessage) (int, string, error) {
	body, ok := msg.Values["packet"].(string)
	var packet observationPacket
	if !ok || len(body) > maxPacketBytes || json.Unmarshal([]byte(body), &packet) != nil || packet.Version != 1 ||
		len(packet.ID) < 12 || len(packet.ID) > 100 || len(packet.Events) == 0 || len(packet.Events) > 100 {
		return 1, "rejected", nil
	}
	for _, event := range packet.Events {
		if !validObservation(event) {
			return len(packet.Events), "rejected", nil
		}
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO telemetry_receipts(packet,observed) VALUES(?,?)`, packet.ID, time.Now().UnixMilli())
	if err != nil {
		return 0, "", err
	}
	added, err := result.RowsAffected()
	if err != nil {
		return 0, "", err
	}
	if added == 1 {
		floor := cutoff()
		inBounds := make([]observation, 0, len(packet.Events))
		for _, event := range packet.Events {
			if event.At >= floor {
				inBounds = append(inBounds, event)
			}
		}
		if len(inBounds) > 0 {
			if allEnqueues(inBounds) {
				if err := projectEnqueues(ctx, tx, inBounds); err != nil {
					return 0, "", err
				}
			} else {
				for _, event := range inBounds {
					if err := d.project(ctx, tx, event); err != nil {
						return 0, "", err
					}
				}
			}
		}
	}
	return len(packet.Events), "processed", tx.Commit()
}

func allEnqueues(items []observation) bool {
	for _, item := range items {
		if item.Kind != "enqueue" {
			return false
		}
	}
	return true
}

func validObservation(e observation) bool {
	if e.At <= 0 || e.Duration < 0 || len(e.JobID) > 100 || len(e.Connection) > 100 || len(e.Queue) > 100 ||
		len(e.Owner) > 100 || len(e.Token) > 100 || len(e.Name) > 800 || len(e.Source) > 800 || len(e.Failure) > 4096 ||
		len(e.Args) > 4096 || len(e.Metadata) > 4096 || len(e.Settings) > 4096 || len(e.Tags) > 4096 {
		return false
	}
	switch e.Kind {
	case "enqueue":
		return e.JobID != "" && e.Connection != "" && e.Queue != "" && e.Available >= e.At
	case "retry":
		return len(e.Token) == 64 && e.JobID != "" && e.Connection != "" && e.Queue != ""
	case "clear":
		return e.Connection != "" && e.Queue != ""
	case "reservation", "start", "step", "failure", "settled":
		return e.Owner != "" && e.JobID != "" && e.Attempt > 0
	default:
		return false
	}
}

type telemetryHealth struct {
	Pending                                int64
	Accepted, Processed, Dropped, Rejected int64
	Collector                              bool
}

func (d *Dashboard) telemetryPage(r *web.Request) *web.Response {
	o := d.options.Async
	ctx, cancel := context.WithTimeout(r, 400*time.Millisecond)
	defer cancel()
	client, err := o.client(ctx)
	if err != nil {
		return unavailable()
	}
	stream, lease, health := o.keys()
	pipe := client.Pipeline()
	pending := pipe.XLen(ctx, stream)
	owner := pipe.Exists(ctx, lease)
	counts := pipe.HMGet(ctx, health, "accepted", "processed", "dropped", "rejected")
	if _, err := pipe.Exec(ctx); err != nil {
		return unavailable()
	}
	values := counts.Val()
	counter := func(i int) int64 {
		if value, ok := values[i].(string); ok {
			n, _ := strconv.ParseInt(value, 10, 64)
			return n
		}
		return 0
	}
	return d.render("telemetry", page{Title: "Telemetry", Telemetry: &telemetryHealth{
		Pending: pending.Val(), Collector: owner.Val() == 1, Accepted: counter(0), Processed: counter(1), Dropped: counter(2), Rejected: counter(3),
	}})
}
