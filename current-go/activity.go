package current

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.laravel.com/broadcast"
	"go.laravel.com/config"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

type activityKey struct{}

type activityLink struct {
	jobID    string
	group    string
	snapshot string
	metadata string
}

// LinkActivity adds an explicit correlation for an incoming or outgoing
// observation. Pass an actual Laravel dispatch ID and, if applicable, a
// stable application retry-group identifier scoped to its account.
func LinkActivity(ctx context.Context, jobID, group string) context.Context {
	link, _ := ctx.Value(activityKey{}).(activityLink)
	if len(jobID) > 0 && len(jobID) <= 100 {
		link.jobID = jobID
	}
	if len(group) > 0 && len(group) <= 256 {
		link.group = group
	}
	return context.WithValue(ctx, activityKey{}, link)
}

// ActivitySnapshot includes an explicitly approved export with an outgoing
// request or a broadcast call. It does not inspect request payloads.
func ActivitySnapshot(ctx context.Context, fields, metadata map[string]string) context.Context {
	link, _ := ctx.Value(activityKey{}).(activityLink)
	link.snapshot, link.metadata = snapshot(fields), snapshot(metadata)
	return context.WithValue(ctx, activityKey{}, link)
}

type receiptKey struct{}

type receiptLink struct {
	mu    sync.Mutex
	value activityLink
}

// LinkWebhook supplies verified receipt context after the application has
// authenticated the request. Call it from an observed webhook handler.
func LinkWebhook(r *web.Request, jobID, group string) {
	receipt, ok := r.Value(receiptKey{}).(*receiptLink)
	if !ok {
		return
	}
	link, _ := LinkActivity(r, jobID, group).Value(activityKey{}).(activityLink)
	receipt.mu.Lock()
	if link.jobID != "" {
		receipt.value.jobID = link.jobID
	}
	if link.group != "" {
		receipt.value.group = link.group
	}
	receipt.mu.Unlock()
}

// WebhookSnapshot records safe, explicit fields after receipt authentication.
func WebhookSnapshot(r *web.Request, fields, metadata map[string]string) {
	receipt, ok := r.Value(receiptKey{}).(*receiptLink)
	if !ok {
		return
	}
	approved, meta := snapshot(fields), snapshot(metadata)
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	receipt.value.snapshot, receipt.value.metadata = approved, meta
}

// IncomingWebhook observes a route that explicitly installs this middleware.
// The label must be a static provider or endpoint label. Configure signature
// validation separately and attach this middleware before route-level auth if
// denied responses should be recorded.
func (d *Dashboard) IncomingWebhook(label string) web.Middleware {
	return web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		if !d.options.Webhooks {
			return next(r)
		}
		start := time.Now()
		receipt := &receiptLink{}
		res := next(r.WithContext(context.WithValue(r, receiptKey{}, receipt)))
		status := res.Status
		if status == 0 {
			status = http.StatusOK
		}
		receipt.mu.Lock()
		link := receipt.value
		receipt.mu.Unlock()
		d.storeActivity(context.WithValue(r, activityKey{}, link), "incoming", label, status, "", start)
		return res
	})
}

// WebhookTransport observes HTTP requests to exactly one approved URL origin
// and path. It does not retain URLs, query strings, headers, or bodies.
func (d *Dashboard) WebhookTransport(next http.RoundTripper, endpoint *url.URL, label string) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	if !d.options.Webhooks || endpoint == nil || endpoint.Host == "" ||
		(endpoint.Scheme != "https" && endpoint.Scheme != "http") || endpoint.User != nil {
		return next
	}
	scheme, host, path := endpoint.Scheme, endpoint.Host, endpoint.EscapedPath()
	return roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != scheme || !strings.EqualFold(r.URL.Host, host) || r.URL.EscapedPath() != path {
			return next.RoundTrip(r)
		}
		start := time.Now()
		res, err := next.RoundTrip(r)
		status, result := 0, ""
		if res != nil {
			status = res.StatusCode
		}
		if err != nil {
			result = "transport error"
		}
		d.storeActivity(r.Context(), "outgoing", label, status, result, start)
		return res, err
	})
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Broadcast records the result returned by the application's publish or queue
// call for a statically named event. Success means the call returned nil.
func (d *Dashboard) Broadcast(ctx context.Context, label string, send func(context.Context) error) error {
	if !d.options.Broadcasts {
		return send(ctx)
	}
	start := time.Now()
	err := send(ctx)
	result := "accepted"
	if err != nil {
		result = "error"
	}
	status := 0
	var rejected *broadcast.RejectedError
	if errors.As(err, &rejected) {
		status = rejected.Status
	}
	d.storeActivity(ctx, "broadcast", label, status, result, start)
	return err
}

// BroadcastAuthorization records rejected responses from an authorization
// handler that explicitly installs it. Channel names are not retained.
func (d *Dashboard) BroadcastAuthorization() web.Middleware {
	return web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		if !d.options.Broadcasts {
			return next(r)
		}
		start := time.Now()
		res := next(r)
		if res.Status >= 400 {
			ctx := r.Context()
			if len(d.options.BroadcastChannelPatterns) > 0 {
				var form struct {
					Channel string `json:"channel_name"`
				}
				if err := r.BindInto(&form); err == nil && form.Channel != "" && len(form.Channel) <= 200 {
					ctx = ActivitySnapshot(ctx, nil, d.broadcastChannels([]string{form.Channel}))
				}
			}
			label := "Channel authorization"
			if route := r.Route(); slices.Contains(d.options.BroadcastAuthorizationRoutes, route.Name) && route.Name != "" {
				label = route.Name
			}
			d.storeActivity(ctx, "broadcast-auth", label, res.Status, "", start)
		}
		return res
	})
}

func (d *Dashboard) storeActivity(ctx context.Context, kind, label string, status int, result string, start time.Time) {
	label = strings.TrimSpace(clip(label, 160))
	if label == "" {
		return
	}
	link, _ := ctx.Value(activityKey{}).(activityLink)
	if link.jobID == "" {
		if capture, ok := ctx.Value(dashboardKey{}).(stepContext); ok && capture.dashboard == d {
			link.jobID = string(queue.AttemptOf(ctx).ID())
		}
	}
	group := ""
	if link.group != "" {
		group = fmt.Sprintf("%x", sha256.Sum256([]byte(kind+"\x00"+label+"\x00"+link.group)))
	}
	elapsed := time.Since(start).Milliseconds()
	d.record(ctx, func(ctx context.Context) error {
		_, err := d.db.ExecContext(ctx, `INSERT INTO activity(kind, label, result, status, duration, observed, job_id, group_key, snapshot, metadata)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?,?,?)`, kind, label, result, status, elapsed, start.UnixMilli(), link.jobID, group, link.snapshot, link.metadata)
		return err
	})
}

type activityTotals struct{ Total, Failure int64 }

type activityCategory struct {
	Kind, Label, URL string
	activityTotals
}

const activityFailure = "status>=400 OR result IN ('error','transport error')"

func (d *Dashboard) webhookDashboard(r *web.Request) *web.Response {
	return d.activityDashboard(r, "Webhooks", []activityCategory{
		{Kind: "incoming", Label: "Incoming", URL: "/current/webhooks"},
		{Kind: "outgoing", Label: "Outgoing", URL: "/current/webhooks?direction=outgoing"},
	})
}

func (d *Dashboard) broadcastDashboard(r *web.Request) *web.Response {
	return d.activityDashboard(r, "Broadcasts", []activityCategory{
		{Kind: "broadcast", Label: "Submissions", URL: "/current/broadcasts"},
		{Kind: "broadcast-auth", Label: "Authorization failures", URL: "/current/broadcasts?direction=authorization"},
	})
}

func (d *Dashboard) activityDashboard(r *web.Request, area string, categories []activityCategory) *web.Response {
	now := time.Now().UnixMilli()
	since := now - (24 * time.Hour).Milliseconds()
	rows, err := d.db.QueryContext(r, `SELECT kind, count(*),sum(CASE WHEN `+activityFailure+` THEN 1 ELSE 0 END)
        FROM activity WHERE kind IN (?,?) AND observed BETWEEN ? AND ? GROUP BY kind`, categories[0].Kind, categories[1].Kind, since, now)
	if err != nil {
		return unavailable()
	}
	totals := make(map[string]activityTotals, len(categories))
	for rows.Next() {
		var kind string
		var total activityTotals
		if err := rows.Scan(&kind, &total.Total, &total.Failure); err != nil {
			rows.Close()
			return unavailable()
		}
		totals[kind] = total
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return unavailable()
	}
	for i := range categories {
		categories[i].activityTotals = totals[categories[i].Kind]
	}
	width := time.Hour.Milliseconds()
	trend, err := d.db.QueryContext(r, `SELECT (observed / ?) * ?, count(*),sum(CASE WHEN `+activityFailure+` THEN 1 ELSE 0 END)
        FROM activity WHERE kind IN (?,?) AND observed BETWEEN ? AND ? GROUP BY 1`, width, width, categories[0].Kind, categories[1].Kind, since, now)
	if err != nil {
		return unavailable()
	}
	defer trend.Close()
	buckets := make([]metricBucket, now/width-since/width+1)
	for i := range buckets {
		buckets[i].At = (since/width + int64(i)) * width
	}
	peak := int64(1)
	for trend.Next() {
		var bucket metricBucket
		if err := trend.Scan(&bucket.At, &bucket.Attempts, &bucket.Failed); err != nil {
			return unavailable()
		}
		buckets[bucket.At/width-since/width] = bucket
		peak = max(peak, bucket.Attempts)
	}
	if trend.Err() != nil {
		return unavailable()
	}
	return d.render("activity-dashboard", page{Title: area, ActivityArea: area,
		Direction: "dashboard", ActivityCategories: categories, MetricHistory: buckets, MetricPeak: peak})
}

type activityRow struct {
	URL, Snapshot, Metadata, Kind string
	ID                            int64
	Label, Result, JobID, Group   string
	Status                        int
	Duration, Observed            int64
}

func (d *Dashboard) webhooks(r *web.Request) *web.Response {
	kind := "incoming"
	if r.URL.Query().Get("direction") == "outgoing" {
		kind = "outgoing"
	}
	return d.activityPage(r, "Webhooks", kind)
}

func (d *Dashboard) broadcasts(r *web.Request) *web.Response {
	kind := "broadcast"
	if r.URL.Query().Get("direction") == "authorization" {
		kind = "broadcast-auth"
	}
	return d.activityPage(r, "Broadcasts", kind)
}

func (d *Dashboard) activityPage(r *web.Request, title, kind string) *web.Response {
	values := r.URL.Query()
	group := values.Get("group")
	if len(group) != 64 {
		group = ""
	}
	job := clip(values.Get("job"), 100)
	label := clip(values.Get("q"), 160)
	outcome := values.Get("outcome")
	window := "7d"
	since := cutoff()
	if values.Get("window") == "24h" {
		window = "24h"
		since = time.Now().Add(-24 * time.Hour).UnixMilli()
	}
	if outcome != "failed" && outcome != "success" {
		outcome = ""
	}

	where := ` FROM activity WHERE kind = ? AND observed >= ? AND (? = '' OR group_key = ?) AND (? = '' OR job_id = ?)
		AND (? = '' OR instr(lower(label),lower(?))>0)`
	args := []any{kind, since, group, group, job, job, label, label}
	result := page{Title: title, ActivityArea: title, Direction: kind, ActivityWindow: window, ActivityQuery: label, ActivityOutcome: outcome, ActivityJob: job, ActivityGroup: group}
	var totals activityTotals
	if err := d.db.QueryRowContext(r, `SELECT count(*),coalesce(sum(CASE WHEN `+activityFailure+` THEN 1 ELSE 0 END),0)`+where, args...).
		Scan(&totals.Total, &totals.Failure); err != nil {
		return unavailable()
	}
	result.ActivityTotals = &totals
	if outcome == "failed" {
		where += " AND (" + activityFailure + ")"
	}
	if outcome == "success" {
		where += " AND ((status>=200 AND status<400 AND result NOT IN ('error','transport error')) OR result IN ('accepted','enqueued'))"
	}
	rows, err := d.db.QueryContext(r, `SELECT id,label,result,job_id,group_key,status,duration,observed`+where+` ORDER BY id DESC LIMIT 100`, args...)
	if err != nil {
		return unavailable()
	}
	defer rows.Close()
	base := "/current/webhooks"
	if title == "Broadcasts" {
		base = "/current/broadcasts"
	}
	for rows.Next() {
		var item activityRow
		if err := rows.Scan(&item.ID, &item.Label, &item.Result, &item.JobID, &item.Group, &item.Status, &item.Duration, &item.Observed); err != nil {
			return unavailable()
		}
		item.URL = base + "/" + strconv.FormatInt(item.ID, 10)
		result.Activity = append(result.Activity, item)
	}
	if rows.Err() != nil {
		return unavailable()
	}
	return d.render("activity", result)
}

func (d *Dashboard) webhookDetail(r *web.Request) *web.Response {
	return d.activityDetail(r, "Webhooks", "incoming", "outgoing")
}
func (d *Dashboard) broadcastDetail(r *web.Request) *web.Response {
	return d.activityDetail(r, "Broadcasts", "broadcast", "broadcast-auth")
}

func (d *Dashboard) activityDetail(r *web.Request, title, first, second string) *web.Response {
	fetch := func(id int64) (activityRow, error) {
		var item activityRow
		err := d.db.QueryRowContext(r, `SELECT id,kind,label,result,job_id,group_key,status,duration,observed,snapshot,metadata
			FROM activity WHERE id=? AND (kind=? OR kind=?) AND observed>=?`, id, first, second, cutoff()).
			Scan(&item.ID, &item.Kind, &item.Label, &item.Result, &item.JobID, &item.Group, &item.Status, &item.Duration, &item.Observed, &item.Snapshot, &item.Metadata)
		return item, err
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return notFound()
	}
	item, err := fetch(id)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound()
	}
	if err != nil {
		return unavailable()
	}
	base := "/current/webhooks"
	if title == "Broadcasts" {
		base = "/current/broadcasts"
	}
	item.URL = base + "/" + strconv.FormatInt(id, 10)
	data := page{Title: item.Label, ActivityDetail: &item, ActivityArea: title}
	if compare, _ := strconv.ParseInt(r.URL.Query().Get("compare"), 10, 64); compare > 0 && compare != id {
		other, err := fetch(compare)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (other.Kind != item.Kind || other.Label != item.Label) {
			return notFound()
		}
		if err != nil {
			return unavailable()
		}
		data.ActivityCompare = &other
	}
	return d.render("activity-detail", data)
}

type relatedActivity struct {
	Label, Result, URL, Kind string
	Status                   int
	Observed                 int64
}

func (d *Dashboard) relatedActivity(ctx context.Context, jobID string) ([]relatedActivity, error) {
	if (!d.options.Webhooks && !d.options.Broadcasts) || jobID == "" {
		return nil, nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT id, kind, label, result, status, observed
		FROM activity WHERE job_id <> '' AND job_id = ? AND observed >= ?
		AND ((? AND kind IN ('incoming', 'outgoing')) OR (? AND kind IN ('broadcast', 'broadcast-auth')))
		ORDER BY id DESC LIMIT 20`, jobID, cutoff(), d.options.Webhooks, d.options.Broadcasts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []relatedActivity
	for rows.Next() {
		var item relatedActivity
		var kind string
		var id int64
		if err := rows.Scan(&id, &kind, &item.Label, &item.Result, &item.Status, &item.Observed); err != nil {
			return nil, err
		}
		switch kind {
		case "incoming":
			item.URL, item.Kind = "/current/webhooks", "Incoming webhook"
		case "outgoing":
			item.URL, item.Kind = "/current/webhooks", "Outgoing webhook"
		case "broadcast":
			item.URL, item.Kind = "/current/broadcasts", "Broadcast"
		case "broadcast-auth":
			item.URL, item.Kind = "/current/broadcasts", "Authorization failure"
		}
		item.URL += "/" + strconv.FormatInt(id, 10)
		result = append(result, item)
	}
	return result, rows.Err()
}

func (d *Dashboard) observeNamedRoutes() web.Middleware {
	return web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		route := r.Route()
		if label := d.options.WebhookRoutes[route.Name]; route.Name != "" && label != "" {
			return d.IncomingWebhook(label).Handle(r, next)
		}
		if (d.options.CaptureBroadcastAuthorization && route.URI == "/broadcasting/auth") ||
			(route.Name != "" && slices.Contains(d.options.BroadcastAuthorizationRoutes, route.Name)) {
			return d.BroadcastAuthorization().Handle(r, next)
		}
		return next(r)
	})
}

func (d *Dashboard) observeQueuedBroadcast(ctx context.Context, p jobEnvelope, started time.Time) {
	if !d.options.Broadcasts || len(d.options.BroadcastEvents) == 0 || p.Name != "laravel.broadcast.deliver" {
		return
	}
	var body struct {
		Message struct {
			Name       string `json:"name"`
			Connection string `json:"connection"`
		} `json:"message"`
	}
	if json.Unmarshal(p.Data, &body) != nil {
		return
	}
	if label := d.options.BroadcastEvents[body.Message.Name]; label != "" {
		ctx = LinkActivity(ctx, p.ID, "")
		if provider, ok := config.From(ctx).Broadcasting.Connections[body.Message.Connection]; ok {
			ctx = ActivitySnapshot(ctx, nil, map[string]string{"driver": provider.Driver, "connection": body.Message.Connection})
		}
		d.storeActivity(ctx, "broadcast", label, 0, "enqueued", started)
	}
}
