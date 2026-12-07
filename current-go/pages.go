package current

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/queue"
	"go.laravel.com/web"
	"go.laravel.com/workflow"
)

//go:embed dashboard.html
var markup string

//go:embed dashboard.css
var styles string

//go:embed refresh.js
var refreshScript string

var pages = template.Must(template.New("dashboard").Funcs(template.FuncMap{
	"stamp": func(ms int64) string { return time.UnixMilli(ms).UTC().Format("Jan 02, 15:04:05 UTC") },
	"errorStep": func(steps []step) int {
		for i := len(steps) - 1; i >= 0; i-- {
			if steps[i].Outcome != "completed" {
				return i
			}
		}
		return -1
	},
}).Parse(markup))

type page struct {
	BatchPassToken, BatchPass, BatchRetried, BatchSkipped, BatchNameQuery, BatchNext         string
	BatchInterrupted                                                                         bool
	QueueFilters                                                                             []choice
	MemberNext                                                                               string
	RetryEvents                                                                              []retryObservation
	MaintenanceToken                                                                         string
	MaintenanceRoutes                                                                        []maintenanceRoute
	MaintenanceEnabled                                                                       bool
	Forget                                                                                   *retryForm
	ForgetToken                                                                              string
	Fleet                                                                                    []fleetNode
	FleetConfigured, FleetUnavailable, FleetPartial, FleetControl                            bool
	MonitoredEnabled, MonitorFailed                                                          bool
	MonitorTag, MonitorToken                                                                 string
	MonitorTags                                                                              []monitoredTag
	AsyncEnabled                                                                             bool
	Telemetry                                                                                *telemetryHealth
	SupervisorToken                                                                          string
	ActivityCategories                                                                       []activityCategory
	ActivityTotals                                                                           *activityTotals
	ActivityDetail, ActivityCompare                                                          *activityRow
	ActivityWindow, ActivityQuery, ActivityOutcome, ActivityJob, ActivityGroup, ActivityArea string
	BatchRetry                                                                               *retryForm
	CancelBatchToken                                                                         string
	NativeEnabled                                                                            bool
	Supervisor                                                                               *supervisorHealth
	Pending                                                                                  []pendingJob
	MetricWindow                                                                             string
	MetricDetail                                                                             string
	MetricHistory                                                                            []metricBucket
	MetricPeak                                                                               int64
	BatchMembers                                                                             []batchMember
	ControlToken, ControlNotice                                                              string
	Related                                                                                  []relatedActivity
	Summary                                                                                  *dashboardTotals
	Investigation                                                                            bool
	SourceOutline                                                                            []sourceCall
	SelectedAttempt                                                                          int64
	DebugPrompt                                                                              string
	Webhooks, Broadcasts                                                                     bool
	Activity                                                                                 []activityRow
	Direction                                                                                string
	Live                                                                                     bool
	Title                                                                                    string
	Workflows                                                                                bool
	Filters                                                                                  jobFilters
	Outcomes                                                                                 []choice
	Windows                                                                                  []choice
	FirstURL                                                                                 string
	NextURL                                                                                  string
	Attempts                                                                                 []attempt
	Runs                                                                                     []workflow.RunRecord
	Run                                                                                      *workflow.RunInfo
	Retry                                                                                    *retryForm
	RetryStatus                                                                              string
	Running                                                                                  *attempt
	Queues                                                                                   []queueSample
	WorkerState                                                                              workerStatus
	Workers                                                                                  []workerSample
	Open                                                                                     []openAttempt
	Metrics                                                                                  []metricRow
	MetricGroup                                                                              string
	Batches                                                                                  []batchRow
	Schedule                                                                                 []scheduledRow
	Batch                                                                                    *queue.Batch
	Topology                                                                                 []queueGroup
	TopologyNotice                                                                           string
}

func (d *Dashboard) render(view string, data page) *web.Response {
	data.Workflows = d.options.Workflows
	data.MonitoredEnabled = d.options.MonitoredTags
	data.MaintenanceEnabled = d.options.AuthorizeMaintenance != nil
	data.NativeEnabled = d.options.Supervisor != nil || d.options.SupervisorRegistry != nil
	data.AsyncEnabled = d.options.Async != nil
	data.Webhooks, data.Broadcasts = d.options.Webhooks, d.options.Broadcasts
	var body bytes.Buffer
	if err := pages.ExecuteTemplate(&body, view, data); err != nil {
		return unavailable()
	}
	return web.HTML(body.String())
}

func unavailable() *web.Response {
	return web.Text("Current could not load this page.").WithStatus(http.StatusServiceUnavailable)
}

func notFound() *web.Response {
	return web.Text("Observation not found.").WithStatus(http.StatusNotFound)
}

func (d *Dashboard) css(_ *web.Request) *web.Response {
	return web.Text(styles).WithHeader("Content-Type", "text/css; charset=utf-8")
}

func (d *Dashboard) refreshJS(_ *web.Request) *web.Response {
	return web.Text(refreshScript).WithHeader("Content-Type", "text/javascript; charset=utf-8")
}

func (d *Dashboard) job(r *web.Request) *web.Response {
	rows, err := d.db.QueryContext(r, `SELECT `+attemptColumns+` FROM attempts
		WHERE job_id = ? AND (observed >= ? OR EXISTS
			(SELECT 1 FROM retained_attempts r WHERE r.observation=attempts.id AND r.expires>?))
		ORDER BY id DESC LIMIT 100`, r.PathValue("id"), cutoff(), time.Now().UnixMilli())
	if err != nil {
		return unavailable()
	}
	attempts, err := scanAttempts(rows)
	if err != nil {
		return unavailable()
	}
	if len(attempts) == 0 {
		return notFound()
	}
	if err := d.loadSteps(r, attempts); err != nil {
		return unavailable()
	}
	related, err := d.relatedActivity(r, attempts[0].JobID)
	if err != nil {
		return unavailable()
	}
	selected := attempts[0].ID
	if id, err := strconv.ParseInt(r.URL.Query().Get("attempt"), 10, 64); err == nil {
		for _, a := range attempts {
			if a.ID == id {
				selected = id
				break
			}
		}
	}
	var forget *retryForm
	if token := d.maintenanceToken(r); token != "" && attempts[0].Outcome == "failed" {
		job, found, err := findStoredFailure(r, attempts[0].JobID)
		if err == nil && found && job.Queue == attempts[0].Queue && job.Connection == attempts[0].Connection {
			forget = &retryForm{JobID: attempts[0].JobID, Token: token, Fingerprint: retryFingerprint(job)}
		}
	}
	retries, err := d.retryEvents(r, attempts)
	if err != nil {
		return unavailable()
	}
	data := page{Title: attempts[0].Name, ForgetToken: d.maintenanceToken(r), Attempts: attempts, Forget: forget, RetryEvents: retries,
		SelectedAttempt: selected, SourceOutline: d.outlines[attempts[0].Name], Retry: d.retryForm(r, attempts[0]), Investigation: true, DebugPrompt: debugPrompt(attempts[0]), Related: related}
	if err := d.watchRetry(r, &data); err != nil {
		return unavailable()
	}
	return d.render("job", data)
}

func (d *Dashboard) watchRetry(r *web.Request, data *page) error {
	since, err := strconv.ParseInt(r.URL.Query().Get("watch"), 10, 64)
	previous, baselineErr := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	now := time.Now()
	if err != nil || baselineErr != nil || previous <= 0 || since <= 0 || since > now.Add(time.Minute).UnixMilli() {
		return nil
	}
	a := data.Attempts[0]
	data.RetryStatus = "Waiting for the next observed attempt"
	if a.ID > previous && a.Observed >= since && a.Outcome != "retrying" && a.Outcome != "released" {
		data.RetryStatus = "Retry attempt finished"
		return nil
	}
	if now.Sub(time.UnixMilli(since)) > 10*time.Minute {
		data.RetryStatus = "Retry watch ended. Check the attempt history for later updates."
		return nil
	}
	data.Live = true
	data.Running, err = d.runningRetry(r, a, since)
	if data.Running != nil {
		data.RetryStatus = "Retry attempt running"
		if data.Running.Outcome == "reserved" {
			data.RetryStatus = "Retry attempt reserved"
		}
	} else if a.ID > previous && a.Observed >= since {
		data.RetryStatus = "Attempt finished. Waiting for the next observed attempt."
	}
	return err
}

func (d *Dashboard) runningRetry(ctx context.Context, latest attempt, since int64) (*attempt, error) {
	a := &attempt{JobID: latest.JobID, Connection: latest.Connection, Queue: latest.Queue, Outcome: "running", ID: -1}
	var token, stage string
	err := d.db.QueryRowContext(ctx, `SELECT attempt, observed, token, stage FROM job_contexts
		WHERE job_id=? AND connection=? AND queue=? AND stage IN ('reservation','start') AND token<>'' AND observed>=?
		ORDER BY observed DESC LIMIT 1`, a.JobID, a.Connection, a.Queue, since).Scan(&a.Number, &a.Started, &token, &stage)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if stage == "reservation" {
		a.Outcome = "reserved"
		return a, nil
	}
	rows, err := d.db.QueryContext(ctx, `SELECT name,outcome,source,duration FROM steps
		WHERE token=? AND observation IS NULL ORDER BY started,id LIMIT 100`, token)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s step
		if err := rows.Scan(&s.Name, &s.Outcome, &s.Source, &s.Duration); err != nil {
			return nil, err
		}
		a.Steps = append(a.Steps, s)
	}
	return a, rows.Err()
}

func (d *Dashboard) loadSteps(r *web.Request, attempts []attempt) error {
	args := make([]any, len(attempts))
	positions := make(map[int64]int, len(attempts))
	for i, a := range attempts {
		args[i] = a.ID
		positions[a.ID] = i
	}
	params := strings.Repeat("?,", len(args)-1) + "?"
	rows, err := d.db.QueryContext(r, `SELECT observation, name, outcome, source, duration FROM steps
		WHERE observation IN (`+params+`) ORDER BY observation, started, id`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var s step
		if err := rows.Scan(&id, &s.Name, &s.Outcome, &s.Source, &s.Duration); err != nil {
			return err
		}
		a := &attempts[positions[id]]
		if len(a.Steps) < 100 {
			a.Steps = append(a.Steps, s)
		}
	}
	return rows.Err()
}

func (d *Dashboard) workflows(r *web.Request) *web.Response {
	runs, err := workflow.From(r).Store().List(r, workflow.Filter{Limit: 100})
	if err != nil {
		return unavailable()
	}
	return d.render("workflows", page{Title: "Workflows", Runs: runs})
}

func (d *Dashboard) workflow(r *web.Request) *web.Response {
	run, found, err := workflow.Find(r, workflow.RunID(r.PathValue("id")))
	if err != nil {
		return unavailable()
	}
	if !found {
		return notFound()
	}
	if len(run.Steps) > 100 {
		run.Steps = run.Steps[:100]
	}
	return d.render("workflow", page{Title: run.Workflow, Run: &run})
}

type retryObservation struct {
	At, AttemptID int64
	Number        int
}

func (d *Dashboard) retryEvents(r *web.Request, attempts []attempt) ([]retryObservation, error) {
	job := attempts[0]
	rows, err := d.db.QueryContext(r, `SELECT observed FROM retry_events e
		WHERE job_id=? AND connection=? AND queue=? AND observed>=?
		AND NOT EXISTS (SELECT 1 FROM forgotten_history f WHERE f.job_id=e.job_id AND f.through_time>=e.observed) ORDER BY observed DESC LIMIT 20`, job.JobID, job.Connection, job.Queue, cutoff())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []retryObservation
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			return nil, err
		}
		item := retryObservation{At: at}
		for i := len(attempts) - 1; i >= 0; i-- {
			a := attempts[i]
			if a.Connection == job.Connection && a.Queue == job.Queue && a.Started >= at {
				item.AttemptID, item.Number = a.ID, a.Number
				break
			}
		}
		events = append(events, item)
	}
	return events, rows.Err()
}
