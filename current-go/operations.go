package current

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

const workerFreshness = 35 * time.Second

type QueueRoute struct {
	Connection string
	Queue      string
}

type workerSample struct {
	PID        int
	Connection string
	Queues     []string
	Observed   int64
}

func (d *Dashboard) workerHeartbeat(ctx context.Context) error {
	host, ok := laravel.CurrentHost(ctx)
	if !ok || !host.IsWorker() {
		return nil
	}
	names := host.Queues[:min(len(host.Queues), 100)]
	encoded, err := json.Marshal(names)
	if err != nil || len(encoded) > 8192 {
		return nil
	}
	d.record(ctx, func(ctx context.Context) error {
		_, err := d.db.ExecContext(ctx, `INSERT INTO workers(id, pid, connection, queues, observed)
			VALUES (?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET observed = excluded.observed`,
			d.owner, os.Getpid(), clip(host.Connection, 100), string(encoded), time.Now().UnixMilli())
		return err
	})
	return nil
}

func (d *Dashboard) workers(ctx context.Context) ([]workerSample, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT pid, connection, queues, observed FROM workers
		WHERE observed >= ? ORDER BY observed DESC LIMIT 100`, time.Now().Add(-workerFreshness).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []workerSample
	for rows.Next() {
		var item workerSample
		var encoded string
		if err := rows.Scan(&item.PID, &item.Connection, &encoded, &item.Observed); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(encoded), &item.Queues); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

type queueSample struct {
	QueueRoute
	Sizes   queue.Sizes
	Known   bool
	Workers int
	Age     string
}

type dashboardTotals struct {
	CompletedMinute int64
	CompletedHour   int64
	FailedWeek      int64
}

func (d *Dashboard) totals(ctx context.Context, now time.Time) (*dashboardTotals, error) {
	var totals dashboardTotals
	reset, err := d.metricsSince(ctx)
	if err != nil {
		return nil, err
	}
	err = d.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM attempts WHERE observed >= ? AND outcome = 'succeeded'),
		(SELECT count(*) FROM attempts WHERE observed >= ? AND outcome = 'succeeded'),
		(SELECT count(*) FROM attempts WHERE observed >= ? AND outcome = 'failed')`,
		max(reset, now.Add(-time.Minute).UnixMilli()), max(reset, now.Add(-time.Hour).UnixMilli()), max(reset, now.Add(-retention).UnixMilli()),
	).Scan(&totals.CompletedMinute, &totals.CompletedHour, &totals.FailedWeek)
	return &totals, err
}

func (d *Dashboard) dashboard(r *web.Request) *web.Response {
	workers, err := d.workers(r)
	if err != nil {
		return unavailable()
	}
	totals, err := d.totals(r, time.Now())
	if err != nil {
		return unavailable()
	}
	cfg := config.From(r)
	routes := make(map[QueueRoute]bool)
	add := func(route QueueRoute) {
		if route.Connection != "" && route.Queue != "" && len(route.Connection) <= 100 && len(route.Queue) <= 100 {
			routes[route] = true
		}
	}
	for _, route := range d.options.Queues {
		add(route)
	}
	for _, route := range d.options.JobRoutes {
		add(route.QueueRoute)
	}
	for _, worker := range workers {
		for _, name := range worker.Queues {
			add(QueueRoute{worker.Connection, name})
		}
	}
	for name, conn := range cfg.Queue.Connections {
		if conn.Driver != "sync" && conn.Driver != "discard" && conn.Queue != "" {
			add(QueueRoute{name, conn.Queue})
		}
	}
	keys := sortedRoutes(routes, cfg.Queue.Default)
	// Keep slow queue services from tying up a dashboard refresh.
	ctx, cancel := context.WithTimeout(r, 700*time.Millisecond)
	defer cancel()
	samples := make([]queueSample, 0, min(len(keys), 50))
	for _, route := range keys[:min(len(keys), 50)] {
		item := queueSample{QueueRoute: route}
		for _, worker := range workers {
			if route.Connection == worker.Connection && slices.Contains(worker.Queues, route.Queue) {
				item.Workers++
			}
		}
		if ctx.Err() == nil {
			queryCtx, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			item.Sizes, item.Known, _ = queue.From(r).Sizes(queryCtx, route.Connection, route.Queue)
			stop()
		}
		if item.Known && !item.Sizes.OldestPending.IsZero() {
			item.Age = max(0, time.Since(item.Sizes.OldestPending)).Round(time.Second).String()
		}
		samples = append(samples, item)
	}
	return d.render("dashboard", page{Title: "Dashboard", Live: true, Queues: samples, Workers: workers, WorkerState: d.workerStatus(workers), Summary: totals})
}

type workerStatus struct {
	Label, Detail, Tone string
}

func (d *Dashboard) workerStatus(workers []workerSample) workerStatus {
	if len(workers) > 0 {
		return workerStatus{"Workers active", "Worker heartbeats received in the last 35 seconds.", "online"}
	}
	if supervisor := d.options.Supervisor; supervisor != nil && d.options.SupervisorRegistry == nil {
		if health, err := supervisor.health(); err == nil {
			switch health.State {
			case "stopped":
				return workerStatus{"Supervisor stopped", "No recent worker heartbeats.", "offline"}
			case "paused":
				return workerStatus{"Supervisor paused", "No recent worker heartbeats.", "waiting"}
			case "failed":
				return workerStatus{"Supervisor failed", "No recent worker heartbeats.", "offline"}
			}
		}
	}
	return workerStatus{"No recent worker heartbeat", "No worker has reported in the last 35 seconds.", "waiting"}
}

func sortedRoutes[V any](routes map[QueueRoute]V, preferred string) []QueueRoute {
	keys := make([]QueueRoute, 0, len(routes))
	for route := range routes {
		keys = append(keys, route)
	}
	slices.SortFunc(keys, func(a, b QueueRoute) int {
		if a.Connection == b.Connection {
			return cmp.Compare(a.Queue, b.Queue)
		}
		if a.Connection == preferred {
			return -1
		}
		if b.Connection == preferred {
			return 1
		}
		return cmp.Compare(a.Connection, b.Connection)
	})
	return keys
}

func (r QueueRoute) SupportsControl() bool { return r.supportsControl() }

type JobRoute struct {
	QueueRoute
	Jobs []string
}

func (d *Dashboard) declaredRoutes(cfg *config.Config) map[QueueRoute][]string {
	routes := make(map[QueueRoute][]string)
	for _, route := range d.options.Queues {
		routes[route] = nil
	}
	for name, conn := range cfg.Queue.Connections {
		if conn.Driver != "sync" && conn.Driver != "discard" && conn.Queue != "" {
			routes[QueueRoute{name, conn.Queue}] = nil
		}
	}
	if supervisor := d.options.Supervisor; supervisor != nil {
		for _, pool := range supervisor.Pools {
			for _, name := range pool.Queues {
				routes[QueueRoute{pool.Connection, name}] = nil
			}
		}
	}
	for _, route := range d.options.JobRoutes {
		routes[route.QueueRoute] = append(routes[route.QueueRoute], route.Jobs...)
	}
	return routes
}

type openAttempt struct {
	Stage string
	attempt
	Age   string
	Stale bool
}

func (d *Dashboard) processing(r *web.Request) *web.Response {
	rows, err := d.db.QueryContext(r, `SELECT job_id, name, connection, queue, attempt, observed, stage
		FROM job_contexts c WHERE token <> '' AND connection <> '' AND observed >= ?
		AND NOT EXISTS (SELECT 1 FROM forgotten_history f WHERE f.job_id=c.job_id AND f.through_time>=c.observed)
		ORDER BY observed DESC LIMIT 100`, cutoff())
	if err != nil {
		return unavailable()
	}
	defer rows.Close()
	now := time.Now()
	var open []openAttempt
	for rows.Next() {
		var a openAttempt
		if err := rows.Scan(&a.JobID, &a.Name, &a.Connection, &a.Queue, &a.Number, &a.Observed, &a.Stage); err != nil {
			return unavailable()
		}
		age := max(0, now.Sub(time.UnixMilli(a.Observed)))
		a.Age, a.Stale = age.Round(time.Second).String(), age >= 5*time.Minute
		open = append(open, a)
	}
	if rows.Err() != nil {
		return unavailable()
	}
	return d.render("processing", page{Title: "Open attempts", Live: true, Open: open})
}

type metricRow struct {
	Name                                  string
	Attempts, Succeeded, Failed, Retrying int64
	Mean                                  float64
	URL                                   string
}

type metricBucket struct {
	At               int64
	Attempts, Failed int64
}

func (d *Dashboard) metrics(r *web.Request) *web.Response {
	values := r.URL.Query()
	group, mode, title := "name", "job", "Jobs"
	if values.Get("group") == "queue" {
		group, mode, title = "connection || ' / ' || queue", "queue", "Queues"
	}
	window, duration, width := "1h", time.Hour, time.Minute
	switch values.Get("window") {
	case "24h":
		window, duration, width = "24h", 24*time.Hour, time.Hour
	case "7d":
		window, duration, width = "7d", retention, 24*time.Hour
	}
	now := time.Now().UTC()
	reset, err := d.metricsSince(r)
	if err != nil {
		return unavailable()
	}
	from := max(reset, now.Add(-duration).UnixMilli())
	data := page{Title: "Metrics", MetricGroup: title, MetricWindow: window, Live: true}
	if focus := clip(values.Get("name"), 250); focus != "" {
		buckets, peak, err := d.metricHistory(r, group, focus, from, now.UnixMilli(), width.Milliseconds())
		if err != nil {
			return unavailable()
		}
		data.MetricDetail, data.MetricHistory, data.MetricPeak = focus, buckets, peak
	}
	rows, err := d.db.QueryContext(r, `SELECT `+group+`, count(*),
		sum(CASE WHEN outcome='succeeded' THEN 1 ELSE 0 END), sum(CASE WHEN outcome='failed' THEN 1 ELSE 0 END), sum(CASE WHEN outcome='retrying' THEN 1 ELSE 0 END), round(avg(duration), 1)
		FROM attempts WHERE observed >= ? AND observed <= ? GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT 100`, from, now.UnixMilli())
	if err != nil {
		return unavailable()
	}
	defer rows.Close()
	for rows.Next() {
		var item metricRow
		if err := rows.Scan(&item.Name, &item.Attempts, &item.Succeeded, &item.Failed, &item.Retrying, &item.Mean); err != nil {
			return unavailable()
		}
		item.URL = "/current/metrics?" + (url.Values{"group": {mode}, "window": {window}, "name": {item.Name}}).Encode()
		data.Metrics = append(data.Metrics, item)
	}
	if rows.Err() != nil {
		return unavailable()
	}
	return d.render("metrics", data)
}

// metricHistory groups actual settled observations into UTC-aligned buckets.
// The caller chooses the SQL identity expression from two internal constants.
func (d *Dashboard) metricHistory(ctx context.Context, group, focus string, from, through, width int64) ([]metricBucket, int64, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT (observed / ?) * ?, count(*), sum(CASE WHEN outcome='failed' THEN 1 ELSE 0 END)
		FROM attempts WHERE observed >= ? AND observed <= ? AND `+group+` = ?
		GROUP BY 1 ORDER BY 1 DESC`, width, width, from, through, focus)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	result := make([]metricBucket, (through/width-from/width)+1)
	for i := range result {
		result[i].At = (through/width - int64(i)) * width
	}
	peak := int64(1)
	for rows.Next() {
		var b metricBucket
		if err := rows.Scan(&b.At, &b.Attempts, &b.Failed); err != nil {
			return nil, 0, err
		}
		result[(through-b.At)/width] = b
		peak = max(peak, b.Attempts)
	}
	return result, peak, rows.Err()
}

type batchRow struct {
	ID          string
	Name        string
	TotalJobs   int
	PendingJobs int
	FailedJobs  int
	CreatedAt   time.Time
	FinishedAt  *time.Time
	CancelledAt *time.Time
}

func (d *Dashboard) batches(r *web.Request) *web.Response {
	cfg := config.From(r).Queue.Batches
	if cfg.Table == "" {
		return d.render("batches", page{Title: "Batches"})
	}
	var ctx context.Context = r
	if cfg.Connection != "" {
		ctx = db.Connection(ctx, cfg.Connection)
	}
	values := r.URL.Query()
	name := strings.TrimSpace(clip(values.Get("q"), 100))
	query := db.Table(cfg.Table).Select("id", "name", "total_jobs", "pending_jobs", "failed_jobs", "created_at", "finished_at", "cancelled_at")
	if name != "" {
		literal := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(name)
		query = query.WhereRaw("(name LIKE ? ESCAPE '!' OR id LIKE ? ESCAPE '!')", "%"+literal+"%", "%"+literal+"%")
	}
	if at, err := time.Parse(time.RFC3339Nano, values.Get("at")); err == nil && queueArgument.MatchString(values.Get("before")) {
		query = query.WhereGroup(func(q *db.Query) *db.Query {
			return q.Where("created_at", "<", at).OrWhereGroup(func(q *db.Query) *db.Query {
				return q.Where("created_at", "=", at).Where("id", "<", values.Get("before"))
			})
		})
	}
	rows, err := query.OrderByDesc("created_at").OrderByDesc("id").Limit(51).Get[batchRow](ctx)
	if err != nil {
		return unavailable()
	}
	data := page{Title: "Batches", BatchNameQuery: name, Batches: rows}
	if len(rows) > 50 {
		last := rows[49]
		data.Batches = rows[:50]
		data.BatchNext = "/current/batches?" + (url.Values{"q": {name}, "at": {last.CreatedAt.UTC().Format(time.RFC3339Nano)}, "before": {last.ID}}).Encode()
	}
	return d.render("batches", data)
}

type batchMember struct {
	JobID  string
	Status string
}

func (d *Dashboard) batch(r *web.Request) *web.Response {
	id := r.PathValue("id")
	if id == "" || len(id) > 100 {
		return notFound()
	}
	batch, found, err := queue.FindBatch(r, queue.BatchID(id))
	if err != nil {
		return unavailable()
	}
	if !found {
		return notFound()
	}
	cfg := config.From(r).Queue.Batches
	var ctx context.Context = r
	if cfg.Connection != "" {
		ctx = db.Connection(ctx, cfg.Connection)
	}
	var members []batchMember
	if cfg.JobsTable != "" {
		query := db.Table(cfg.JobsTable).Select("job_id", "status").Where("batch_id", "=", id)
		if after := r.URL.Query().Get("member_after"); queueArgument.MatchString(after) {
			query = query.Where("job_id", ">", after)
		}
		members, err = query.OrderBy("job_id").Limit(batchPassSize + 1).Get[batchMember](ctx)
		if err != nil {
			return unavailable()
		}
	}
	token := ""
	if !batch.Cancelled() && !batch.Finished() {
		token = d.batchControlToken(r)
	}
	data := page{Title: cmp.Or(batch.Name, "Batch"), Batch: batch, BatchMembers: members, CancelBatchToken: token, BatchRetry: d.batchRetryForm(r, batch)}
	if len(members) > batchPassSize {
		data.BatchMembers = members[:batchPassSize]
		data.MemberNext = "/current/batches/" + id + "?" + (url.Values{"member_after": {members[batchPassSize-1].JobID}}).Encode()
	}
	if !batch.Cancelled() && batch.FailedJobs > 0 {
		if _, ok := batchRetryContext(r); ok {
			data.BatchPassToken = d.batchPassToken(r)
		}
	}
	query := r.URL.Query()
	if raw := query.Get("pass"); raw != "" {
		if _, ok := decodeBatchPass(r, raw, id); ok {
			data.BatchPass = raw
		}
	}
	// Progress values are display-only. The signed continuation controls behavior.
	if _, err := strconv.ParseInt(query.Get("retried"), 10, 64); err == nil {
		data.BatchRetried = query.Get("retried")
	}
	if _, err := strconv.ParseInt(query.Get("skipped"), 10, 64); err == nil {
		data.BatchSkipped = query.Get("skipped")
	}
	data.BatchInterrupted = query.Get("interrupted") == "1"
	return d.render("batch", data)
}

type scheduledRow struct {
	Name   string
	Cron   string
	Repeat string
	Next   time.Time
	Locked bool
}

func (d *Dashboard) schedulePage(r *web.Request) *web.Response {
	s := d.scheduled.Load()
	if s == nil {
		return unavailable()
	}
	ctx, cancel := context.WithTimeout(r, time.Second)
	defer cancel()
	tasks, err := s.List(ctx, time.Now())
	if err != nil {
		return unavailable()
	}
	items := make([]scheduledRow, 0, len(tasks))
	for i, task := range tasks {
		// Unnamed command labels can contain shell text or arguments.
		name := fmt.Sprintf("Scheduled task %d", i+1)
		if task.Named {
			name = clip(task.Name, 200)
		}
		repeat := ""
		if task.Repeat > 0 {
			repeat = task.Repeat.String()
		}
		items = append(items, scheduledRow{Name: name, Cron: task.Expression, Repeat: repeat, Next: task.Next, Locked: task.Locked})
	}
	return d.render("schedule", page{Title: "Schedule", Schedule: items})
}
