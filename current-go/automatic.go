package current

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/queue"
	"go.laravel.com/queue/redisqueue"
	"go.laravel.com/redis"
	"go.laravel.com/web"
)

type stockDriver interface {
	queue.Driver
	queue.Sizer
	queue.BulkPusher
}

// automaticDriver delegates to the same stock drivers used by Laravel Go
// v0.2. Encrypted reservations keep stock broker ownership operations.
type automaticDriver struct {
	stockDriver
	dashboard   *Dashboard
	encryption  *payloadEncryption
	failedStore *db.DB
	name        string
	config      config.QueueConnection
	err         error
}

func (d *Dashboard) registerAutomaticQueues(app *laravel.Registrar) ([]*automaticDriver, error) {
	var drivers []*automaticDriver
	seen := make(map[string]bool)
	names := d.options.AutomaticQueues
	if d.encryption != nil {
		names = slices.Concat(names, d.encryption.connections)
		cfg := app.Config()
		if !cfg.Queue.Failed.Discard && cfg.Queue.Failed.Table == "" {
			return nil, errors.New("current: encrypted queues need a failed-job table or explicit failed-job discard")
		}
		if name := cfg.Queue.Failed.Connection; !cfg.Queue.Failed.Discard && name != "" {
			if _, ok := cfg.Database.Connections[name]; !ok {
				return nil, errors.New("current: encrypted queue failed-store connection is unavailable")
			}
		}
	}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		conn, ok := app.Config().Queue.Connections[name]
		if !ok || (conn.Driver != "database" && conn.Driver != "redis") {
			return nil, fmt.Errorf("current: automatic capture needs a stock database or Redis connection, got %q", name)
		}
		if conn.Driver == "database" && conn.Table == "" {
			return nil, fmt.Errorf("current: queue connection %q has no jobs table", name)
		}
		driver := &automaticDriver{dashboard: d, encryption: d.queueEncryption(name), name: name, config: conn, err: errors.New("current: automatic queue was used before Laravel finished booting")}
		app.QueueConnection(name, queue.Connection{Driver: driver, Queue: conn.Queue})
		drivers = append(drivers, driver)
	}
	return drivers, nil
}

// Schedule setup supplies a scoped context once during Laravel boot, before
// the app can dispatch jobs or start its worker. Use it to bind the real pools.
func (q *automaticDriver) connect(ctx context.Context) {
	if q.encryption != nil && !config.From(ctx).Queue.Failed.Discard {
		q.failedStore = configuredFailedWriter(ctx)
		if err := prepareEncryptedReceipts(q.failedStore.Context(ctx)); err != nil {
			q.err = err
			return
		}
	}
	switch q.config.Driver {
	case "database":
		if q.config.Connection != "" {
			if _, ok := config.From(ctx).Database.Connections[q.config.Connection]; !ok {
				q.err = fmt.Errorf("current: unknown database connection %q", q.config.Connection)
				return
			}
			ctx = db.Connection(ctx, q.config.Connection)
		}
		q.stockDriver = queue.NewDatabaseDriver(db.From(ctx), q.config.Table)
	case "redis":
		client, err := redis.Manager(ctx).Client(q.config.Connection)
		if err != nil {
			q.err = err
			return
		}
		q.stockDriver = redisqueue.New(client, q.config.BlockFor)
	}
	q.err = nil
}

type jobEnvelope struct {
	Version int             `json:"version"`
	ID      string          `json:"id"`
	Name    string          `json:"job"`
	Data    json.RawMessage `json:"data"`
}

func envelope(payload []byte) (jobEnvelope, bool) {
	var p jobEnvelope
	if len(payload) > 96*1024 || json.Unmarshal(payload, &p) != nil || p.Version != 1 || p.ID == "" || len(p.ID) > 100 || p.Name == "" {
		return jobEnvelope{}, false
	}
	return p, true
}

func (d *Dashboard) autoArgs(p jobEnvelope) string {
	return snapshot(approvedScalarFields(p.Data, d.options.ArgumentFields[p.Name]))
}

func approvedScalarFields(raw []byte, approved []string) map[string]string {
	if len(approved) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	values := make(map[string]string)
	for _, key := range approved[:min(16, len(approved))] {
		value := fields[key]
		if len(value) == 0 {
			continue
		}
		switch first := value[0]; {
		case first == '"':
			var text string
			if json.Unmarshal(value, &text) == nil {
				values[key] = text
			}
		case first == '-' || (first >= '0' && first <= '9') || string(value) == "true" || string(value) == "false":
			values[key] = string(value)
		}
	}
	return values
}

func (q *automaticDriver) Push(ctx context.Context, name string, payload []byte, delay time.Duration) error {
	if q.err != nil {
		return q.err
	}
	start := time.Now()
	stored := payload
	if q.encryption != nil {
		var err error
		stored, err = q.encryption.seal(q.name, name, payload)
		if err != nil {
			return err
		}
	}
	if err := q.stockDriver.Push(ctx, name, stored, delay); err != nil {
		return err
	}
	q.enqueued(ctx, name, [][]byte{payload}, start, delay)
	return nil
}

func (q *automaticDriver) PushBulk(ctx context.Context, name string, payloads [][]byte) error {
	if q.err != nil {
		return q.err
	}
	start := time.Now()
	stored := payloads
	if q.encryption != nil {
		stored = make([][]byte, len(payloads))
		for i, payload := range payloads {
			var err error
			stored[i], err = q.encryption.seal(q.name, name, payload)
			if err != nil {
				return err
			}
		}
	}
	if err := q.stockDriver.PushBulk(ctx, name, stored); err != nil {
		return err
	}
	q.enqueued(ctx, name, payloads, start, 0)
	return nil
}

func (q *automaticDriver) enqueued(ctx context.Context, name string, payloads [][]byte, started time.Time, delay time.Duration) {
	// Batch inserts stay bounded. A failed bulk operation cannot establish
	// which earlier items the underlying driver stored.
	for offset := 0; offset < len(payloads); offset += 100 {
		events := make([]observation, 0, 100)
		for _, raw := range payloads[offset:min(offset+100, len(payloads))] {
			if len(raw) > 65536 {
				continue
			}
			p, ok := envelope(raw)
			if !ok {
				continue
			}
			events = append(events, observation{Kind: "enqueue", JobID: p.ID, Connection: q.name, Queue: clip(name, 100),
				Name: clip(p.Name, 200), At: started.UnixMilli(), Available: started.Add(max(0, delay)).UnixMilli()})
			q.dashboard.observeQueuedBroadcast(ctx, p, started)
		}
		q.dashboard.submit(ctx, events...)
	}
}

func (q *automaticDriver) Reserve(ctx context.Context, names []string) (queue.Reserved, error) {
	if q.err != nil {
		return nil, q.err
	}
	job, err := q.reserve(ctx, names)
	if job == nil || err != nil {
		return job, err
	}
	payload := job.Payload()
	if len(payload) > 65536 {
		return job, nil
	}
	p, ok := envelope(payload)
	if !ok {
		return job, nil
	}
	d := q.dashboard
	d.submit(ctx, observation{Kind: "reservation", Owner: d.owner, JobID: p.ID, Attempt: job.Attempts(), At: time.Now().UnixMilli(),
		Args: d.autoArgs(p), Token: rand.Text(), Name: clip(p.Name, 200), Connection: q.name, Queue: clip(job.Queue(), 100), Tags: d.tags(p.Name, nil)})
	return job, nil
}

func (q *automaticDriver) reserve(ctx context.Context, names []string) (queue.Reserved, error) {
	for range 100 {
		job, err := q.stockDriver.Reserve(ctx, names)
		if err != nil || job == nil || q.encryption == nil {
			return job, err
		}
		raw := job.Payload()
		plain, id, legacy, err := q.encryption.open(q.name, job.Queue(), raw)
		if err != nil {
			// A missing key or corrupt payload must not run, or be deleted by the
			// stock worker as malformed JSON. Let the current lease expire.
			return nil, err
		}
		wrapped := &encryptedReservation{Reserved: job, connection: q.name, id: id, plain: plain, stored: raw, store: q.failedStore}
		if !config.From(ctx).Queue.Failed.Discard {
			digest := encryptedReceipt(raw)
			n, err := receiptQuery(q.failedStore.Context(ctx), digest).Count(ctx)
			if err != nil {
				return nil, err
			}
			if n > 0 {
				held, err := wrapped.deleteTerminal(ctx, digest)
				if err != nil {
					return nil, err
				}
				if !held {
					return nil, errLostReservation
				}
				continue
			}
			if legacy {
				wrapped.stored, err = q.encryption.seal(q.name, job.Queue(), plain)
				if err != nil {
					return nil, err
				}
			}
		}
		return wrapped, nil
	}
	return nil, nil
}

func (q *automaticDriver) Clear(ctx context.Context, name string) (int64, error) {
	if q.err != nil {
		return 0, q.err
	}
	started := time.Now().UnixMilli()
	count, err := q.stockDriver.Clear(ctx, name)
	if err == nil {
		d := q.dashboard
		d.submit(ctx, observation{Kind: "clear", Connection: q.name, Queue: name, At: started})
	}
	return count, err
}

func (q *automaticDriver) Sizes(ctx context.Context, name string) (queue.Sizes, error) {
	if q.err != nil {
		return queue.Sizes{}, q.err
	}
	return q.stockDriver.Sizes(ctx, name)
}

type pendingJob struct {
	ID, Name, Connection, Queue string
	Observed, Available         int64
}

func (d *Dashboard) pending(r *web.Request) *web.Response {
	rows, err := d.db.QueryContext(r, `SELECT job_id,name,connection,queue,observed,available FROM queue_enqueues q
		WHERE observed >= ?
		AND NOT EXISTS (SELECT 1 FROM forgotten_history f WHERE f.job_id=q.job_id AND f.through_time>=q.observed)
		AND NOT EXISTS (SELECT 1 FROM cleared_enqueues c WHERE c.job_id=q.job_id AND c.connection=q.connection AND c.queue=q.queue AND c.observed>=q.observed)
		AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.job_id=q.job_id AND a.connection=q.connection AND a.queue=q.queue AND a.observed>=q.observed)
		AND NOT EXISTS (SELECT 1 FROM job_contexts a WHERE a.job_id=q.job_id AND a.connection=q.connection AND a.queue=q.queue AND a.observed>=q.observed)
		ORDER BY observed DESC LIMIT 100`, cutoff())
	if err != nil {
		return unavailable()
	}
	defer rows.Close()
	items, err := scanPending(rows)
	if err != nil {
		return unavailable()
	}
	return d.render("pending", page{Title: "Pending", Pending: items})
}

func scanPending(rows *sql.Rows) ([]pendingJob, error) {
	var items []pendingJob
	for rows.Next() {
		var item pendingJob
		if err := rows.Scan(&item.ID, &item.Name, &item.Connection, &item.Queue, &item.Observed, &item.Available); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
