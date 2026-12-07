package current

import (
	"context"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/web"
)

const jobsPerPage = 50

type jobFilters struct {
	Query            string
	Queue            string
	Queues           []string
	From, To         string
	FromTime, ToTime int64
	InvalidRange     bool
	Connection       string
	Outcome          string
	Window           string
	Tag              string
	JobID            string
	JobName          string
	Failure          string
	Fixed            bool
	Silence          string
	Path             string
}

type choice struct{ Value, Label string }

var outcomeChoices = []choice{
	{"succeeded", "Succeeded"}, {"failed", "Failed"}, {"retrying", "Retrying"},
	{"released", "Released"}, {"deleted", "Deleted"}, {"debounced", "Debounced"},
	{"missing models", "Missing models"},
}

var windowChoices = []choice{
	{"5m", "Last 5 minutes"}, {"15m", "Last 15 minutes"}, {"30m", "Last 30 minutes"},
	{"1h", "Last hour"}, {"12h", "Last 12 hours"}, {"24h", "Last 24 hours"}, {"7d", "Last 7 days"},
}

type jobCursor struct {
	head   int64
	before int64
	at     int64
}

func parseJobFilters(values url.Values) jobFilters {
	value := func(key string, limit int) string { return strings.TrimSpace(clip(values.Get(key), limit)) }
	filters := jobFilters{
		Query: value("q", 200), Queue: value("queue", 100), Connection: value("connection", 100),
		Outcome: value("outcome", 32), Window: value("window", 3), Tag: value("tag", 120), Path: "/current",
		JobID: value("job_id", 100), JobName: value("job", 200), Failure: value("failure", 200),
	}
	switch filters.Window {
	case "5m", "15m", "30m", "1h", "12h", "24h", "7d":
	default:
		filters.Window = "7d"
	}
	for _, field := range []string{"queue", "queue[]"} {
		for _, list := range values[field] {
			for _, entry := range strings.Split(list, ",") {
				entry = strings.TrimSpace(clip(entry, 100))
				if entry != "" && len(filters.Queues) < 32 && !slices.Contains(filters.Queues, entry) {
					filters.Queues = append(filters.Queues, entry)
				}
			}
		}
	}
	filters.Queue = strings.Join(filters.Queues, ", ")
	filters.From, filters.To = value("from", 35), value("to", 35)
	for _, bound := range []struct {
		raw *string
		ms  *int64
	}{{&filters.From, &filters.FromTime}, {&filters.To, &filters.ToTime}} {
		if *bound.raw == "" {
			continue
		}
		parsed, err := time.Parse("2006-01-02T15:04", *bound.raw)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, *bound.raw)
		}
		if err != nil {
			filters.InvalidRange = true
			continue
		}
		*bound.raw = parsed.UTC().Format("2006-01-02T15:04")
		*bound.ms = parsed.UnixMilli()
	}
	filters.InvalidRange = filters.InvalidRange || (filters.FromTime != 0 && filters.ToTime != 0 && filters.FromTime > filters.ToTime)
	return filters
}

func (f jobFilters) lowerBound(at, now int64) int64 {
	if f.FromTime != 0 || f.ToTime != 0 {
		return max(f.FromTime, now-retention.Milliseconds())
	}
	window := retention
	if parsed, err := time.ParseDuration(f.Window); err == nil && parsed > 0 {
		window = parsed
	}
	return max(at-window.Milliseconds(), now-retention.Milliseconds())
}

func (f jobFilters) query() url.Values {
	values := url.Values{}
	for key, value := range map[string]string{
		"q": f.Query, "from": f.From, "to": f.To, "connection": f.Connection, "window": f.Window, "tag": f.Tag,
		"job_id": f.JobID, "job": f.JobName, "failure": f.Failure,
	} {
		if value != "" && (key != "window" || value != "7d") {
			values.Set(key, value)
		}
	}
	for _, queue := range f.Queues {
		values.Add("queue", queue)
	}
	if len(f.Queues) == 0 && f.Queue != "" {
		values.Add("queue", f.Queue)
	}
	if !f.Fixed && f.Outcome != "" {
		values.Set("outcome", f.Outcome)
	}
	return values
}

func (f jobFilters) listURL(q url.Values) string {
	if len(q) == 0 {
		return f.Path
	}
	return f.Path + "?" + q.Encode()
}

func (d *Dashboard) jobs(r *web.Request) *web.Response {
	values := r.URL.Query()
	filters := parseJobFilters(values)
	title := "Recent jobs"
	filters.Path = r.URL.Path
	switch filters.Path {
	case "/current/monitoring":
		title = "Monitoring"
	case "/current/jobs/completed":
		title, filters.Outcome, filters.Fixed = "Completed", "succeeded", true
		filters.Silence = "exclude"
	case "/current/jobs/silenced":
		title, filters.Outcome, filters.Fixed = "Silenced", "succeeded", true
		filters.Silence = "include"
	case "/current/jobs/failed":
		title, filters.Outcome, filters.Fixed = "Failed", "failed", true
	}
	if filters.InvalidRange {
		return web.Text("Choose a valid observed time range in UTC.").WithStatus(422)
	}
	now := time.Now().UnixMilli()
	cursor, first, err := d.jobCursor(r, values, now)
	if err != nil {
		return unavailable()
	}
	attempts, err := d.listJobs(r, filters, cursor, now)
	if err != nil {
		return unavailable()
	}
	data := page{Title: title, Filters: filters, Attempts: attempts, Outcomes: outcomeChoices, Windows: windowChoices}
	for _, name := range filters.Queues {
		q := filters.query()
		q.Del("queue")
		for _, other := range filters.Queues {
			if other != name {
				q.Add("queue", other)
			}
		}
		data.QueueFilters = append(data.QueueFilters, choice{filters.listURL(q), name})
	}
	if !first {
		data.FirstURL = filters.listURL(filters.query())
	}
	if len(attempts) > jobsPerPage {
		data.Attempts = attempts[:jobsPerPage]
		next := filters.query()
		next.Set("before", strconv.FormatInt(attempts[jobsPerPage-1].ID, 10))
		next.Set("head", strconv.FormatInt(cursor.head, 10))
		next.Set("at", strconv.FormatInt(cursor.at, 10))
		data.NextURL = filters.listURL(next)
	}
	return d.render("jobs", data)
}

func (d *Dashboard) jobCursor(ctx context.Context, values url.Values, now int64) (jobCursor, bool, error) {
	head, headErr := strconv.ParseInt(values.Get("head"), 10, 64)
	before, beforeErr := strconv.ParseInt(values.Get("before"), 10, 64)
	at, atErr := strconv.ParseInt(values.Get("at"), 10, 64)
	if headErr == nil && beforeErr == nil && atErr == nil &&
		before > 0 && before <= head && at <= now && at > now-retention.Milliseconds() {
		return jobCursor{head: head, before: before, at: at}, false, nil
	}
	err := d.db.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM attempts`).Scan(&head)
	return jobCursor{head: head, before: math.MaxInt64, at: now}, true, err
}

func (d *Dashboard) listJobs(ctx context.Context, f jobFilters, c jobCursor, now int64) ([]attempt, error) {
	// Start from newest observations. The covering identity index lets each
	// matching candidate test for a newer observation without grouping history.
	// The page cursor narrows candidates, but never changes which row is latest.
	query := `SELECT ` + attemptListColumns + ` FROM attempts a
		WHERE a.id <= ? AND a.id < ? AND a.observed >= ? AND a.observed <= ?`
	args := []any{c.head, c.before, f.lowerBound(c.at, now), c.at}
	if f.ToTime != 0 {
		query += " AND a.observed <= ?"
		args = append(args, f.ToTime)
	}
	if f.Silence != "" {
		var matches []string
		names := d.options.SilencedJobs
		if len(names) > 0 {
			matches = append(matches, "a.name IN ("+placeholders(len(names))+")")
			for _, name := range names {
				args = append(args, name)
			}
		}
		for _, tag := range d.options.SilencedTags {
			matches = append(matches, "EXISTS (SELECT 1 FROM json_each(nullif(a.tags, '')) WHERE value = ?)")
			args = append(args, tag)
		}
		if len(matches) > 0 {
			query += " AND "
			if f.Silence == "exclude" {
				query += "NOT "
			}
			query += "(" + strings.Join(matches, " OR ") + ")"
		} else if f.Silence == "include" {
			return nil, nil
		}
	}
	if len(f.Queues) > 0 {
		query += " AND a.queue IN (" + placeholders(len(f.Queues)) + ")"
		for _, name := range f.Queues {
			args = append(args, name)
		}
	} else if f.Queue != "" {
		query += " AND a.queue = ?"
		args = append(args, f.Queue)
	}
	if f.Connection != "" {
		query += " AND a.connection = ?"
		args = append(args, f.Connection)
	}
	if f.JobID != "" {
		query += " AND a.job_id = ?"
		args = append(args, f.JobID)
	}
	if f.JobName != "" {
		query += " AND a.name = ?"
		args = append(args, f.JobName)
	}
	if f.Failure != "" {
		query += " AND instr(lower(a.failure), lower(?)) > 0"
		args = append(args, f.Failure)
	}
	if f.Outcome != "" {
		query += " AND a.outcome = ?"
		args = append(args, f.Outcome)
	}
	if f.Tag != "" {
		query += " AND EXISTS (SELECT 1 FROM json_each(nullif(a.tags, '')) WHERE value = ?)"
		args = append(args, f.Tag)
	}
	if f.Query != "" {
		query += " AND instr(lower(a.job_id || ' ' || a.name || ' ' || a.queue), lower(?)) > 0"
		args = append(args, f.Query)
	}
	query += ` AND NOT EXISTS (
		SELECT 1 FROM attempts newer
		WHERE newer.job_id = a.job_id AND newer.connection = a.connection AND newer.queue = a.queue
		AND newer.id > a.id AND newer.id <= ? AND newer.observed >= ? AND newer.observed <= ?
	) ORDER BY a.id DESC LIMIT ?`
	args = append(args, c.head, now-retention.Milliseconds(), c.at, jobsPerPage+1)
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return scanAttempts(rows)
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }
