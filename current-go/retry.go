package current

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

type retryForm struct {
	JobID       string
	Fingerprint string
	Token       string
}

func (d *Dashboard) retryForm(r *web.Request, latest attempt) *retryForm {
	if d.options.AuthorizeRetry == nil || latest.Outcome != "failed" || !r.HasSession() || !d.options.AuthorizeRetry(r) {
		return nil
	}
	job, found, err := d.findFailure(r, latest.JobID)
	if err != nil || !found || job.Connection != latest.Connection || job.Queue != latest.Queue {
		return nil
	}
	fingerprint := retryFingerprint(job)
	if d.redisRetrySupported(r, job) {
		return &retryForm{JobID: latest.JobID, Fingerprint: fingerprint, Token: r.Session().Token()}
	}
	var claimed bool
	if err := d.db.QueryRowContext(r, `SELECT EXISTS(SELECT 1 FROM retry_claims WHERE fingerprint IN (?,?))`, fingerprint, legacyRetryFingerprint(job)).Scan(&claimed); err != nil || claimed {
		return nil
	}
	return &retryForm{JobID: latest.JobID, Fingerprint: fingerprint, Token: r.Session().Token()}
}

type retainedFailure struct {
	queue.FailedJob
	generation int64
}

type failureRow struct {
	ID                                int64
	JobID, Connection, Queue, Payload string
	FailedAt                          time.Time
}

// Laravel exposes the job ID and the failure timestamp, but omits the
// physical row ID. That row ID distinguishes identical failures recorded in
// the same second on SQL backends with second-precision timestamps.
func readFailure(ctx context.Context, id queue.JobID) (retainedFailure, bool, error) {
	table := config.From(ctx).Queue.Failed.Table
	rows, err := db.Table(table).On(db.From(ctx).Writer()).
		Select("id", "job_id", "connection", "queue", "payload", "failed_at").Where("job_id", "=", string(id)).
		Get[failureRow](ctx)
	if err != nil || len(rows) == 0 || rows[0].ID <= 0 {
		return retainedFailure{}, false, err
	}
	row := rows[0]
	return retainedFailure{generation: row.ID, FailedJob: queue.FailedJob{
		ID: queue.JobID(row.JobID), Connection: row.Connection, Queue: row.Queue, Payload: []byte(row.Payload), FailedAt: row.FailedAt,
	}}, true, nil
}

func findStoredFailure(ctx context.Context, id string) (retainedFailure, bool, error) {
	if !queueArgument.MatchString(id) || queue.From(ctx).Failed() == nil {
		return retainedFailure{}, false, nil
	}
	if conn := config.From(ctx).Queue.Failed.Connection; conn != "" {
		ctx = db.Connection(ctx, conn)
	}
	return readFailure(ctx, queue.JobID(id))
}

func (d *Dashboard) findFailure(r *web.Request, id string) (retainedFailure, bool, error) {
	job, found, err := findStoredFailure(r, id)
	if err != nil || !found {
		return job, found, err
	}
	_, supported := retryConnection(r, job.Connection)
	return job, supported || d.redisRetrySupported(r, job), nil
}

// Both tables must be on the same SQL writer. Laravel's regular Retry
// pushes before deleting the old failure, which cannot be atomic across Redis
// and SQL or across named database connections.
func retryConnection(r *web.Request, name string) (context.Context, bool) {
	cfg := config.From(r)
	jobs := cfg.Queue.Connections[name]
	failed := cfg.Queue.Failed
	if jobs.Driver != "database" || jobs.Table == "" || failed.Table == "" || failed.Discard {
		return nil, false
	}
	connection := func(name string) string {
		if name == "" {
			return cfg.Database.Default
		}
		return name
	}
	name = connection(jobs.Connection)
	if name != connection(failed.Connection) {
		return nil, false
	}
	var ctx context.Context = r
	if name != "" {
		ctx = db.Connection(ctx, name)
	}
	return ctx, supportedRetryDialect(db.From(ctx).Dialect())
}

var errFailureChanged = errors.New("current: failure changed")

func (d *Dashboard) retryOnDatabase(r *web.Request, expected retainedFailure) error {
	ctx, supported := retryConnection(r, expected.Connection)
	if !supported {
		return errFailureChanged
	}
	return d.retryOnDatabaseContext(ctx, expected, nil)
}

func (d *Dashboard) retryOnDatabaseContext(ctx context.Context, expected retainedFailure, guard func(context.Context) error) error {
	cfg := config.From(ctx)
	return db.Transaction(ctx, func(txctx context.Context) error {
		if guard != nil {
			if err := guard(txctx); err != nil {
				return err
			}
		}
		// Laravel's stores use explicit connection handles. Bind both to the
		// transaction so neither falls back to its default pool.
		tx := db.From(txctx)
		failed := queue.NewFailedJobs(tx, cfg.Queue.Failed.Table)
		if err := lockFailure(txctx, expected.ID); err != nil {
			return err
		}
		job, found, err := readFailure(txctx, expected.ID)
		if err != nil {
			return err
		}
		if !found || retryFingerprint(job) != retryFingerprint(expected) {
			return errFailureChanged
		}
		q, err := queue.New(queue.Config{
			Default: expected.Connection,
			Connections: map[string]queue.Connection{
				expected.Connection: {Driver: d.retryDriver(expected.Connection, queue.NewDatabaseDriver(tx, cfg.Queue.Connections[expected.Connection].Table))},
			},
			Failed: failed,
		})
		if err != nil {
			return err
		}
		return q.Retry(txctx, job.FailedJob)
	})
}

// Use the failed row's version, not the job ID alone. Laravel reuses the ID
// and resets the broker's attempt number when it redispatches a failed job.
func retryFingerprint(job retainedFailure) string {
	// Including a separator after the fixed numeric ID keeps old fingerprints
	// distinguishable from this generation-aware calculation.
	h := sha256.New()
	fmt.Fprintf(h, "%d\n%s", job.generation, legacyRetryFingerprint(job))
	return hex.EncodeToString(h.Sum(nil))
}

func legacyRetryFingerprint(job retainedFailure) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q\n%q\n%q\n%d\n", job.ID, job.Connection, job.Queue, job.FailedAt.UnixNano())
	h.Write(job.Payload)
	return hex.EncodeToString(h.Sum(nil))
}

func (d *Dashboard) retry(r *web.Request) *web.Response {
	if d.options.AuthorizeRetry == nil || !d.options.AuthorizeRetry(r) || !r.HasSession() {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	var form struct {
		Token       string `json:"_token"`
		Fingerprint string `json:"failure"`
	}
	// Require the token even if the host excludes this route from its CSRF middleware.
	if err := r.BindInto(&form); err != nil || form.Token == "" ||
		subtle.ConstantTimeCompare([]byte(form.Token), []byte(r.Session().Token())) != 1 {
		return web.Text("Invalid CSRF token. Reload the job page.").WithStatus(http.StatusForbidden)
	}

	id := r.PathValue("id")
	var latest attempt
	err := d.db.QueryRowContext(r, `SELECT id, job_id, connection, queue, outcome FROM attempts
		WHERE job_id = ? AND observed >= ? ORDER BY id DESC LIMIT 1`, id, cutoff()).
		Scan(&latest.ID, &latest.JobID, &latest.Connection, &latest.Queue, &latest.Outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound()
	}
	if err != nil {
		return unavailable()
	}

	job, found, err := d.findFailure(r, id)
	if err != nil {
		return unavailable()
	}
	if !found || latest.Outcome != "failed" || job.Connection != latest.Connection || job.Queue != latest.Queue ||
		retryFingerprint(job) != form.Fingerprint {
		return web.Text("The failure changed. Reload the job page.").WithStatus(http.StatusConflict)
	}
	if d.redisRetrySupported(r, job) {
		started := time.Now()
		ctx, cancel := context.WithTimeout(r, 3*time.Second)
		defer cancel()
		queued, err := d.retryOnRedis(ctx, job)
		if queued {
			d.observeRetry(r, job, started)
		} else if err == nil {
			d.observeRetryHistory(r, job, started)
		}
		if errors.Is(err, errFailureChanged) {
			return web.Text("The failure changed. Reload the job page.").WithStatus(http.StatusConflict)
		}
		if err != nil {
			return web.Text("Retry could not be confirmed. Use Current to resume the same request.").WithStatus(http.StatusBadGateway)
		}
		return web.Redirect(retryWatchURL(id, started, latest.ID)).WithStatus(http.StatusSeeOther)
	}
	result, err := d.db.ExecContext(r, `INSERT OR IGNORE INTO retry_claims(fingerprint, claimed)
		SELECT ?,? WHERE NOT EXISTS (SELECT 1 FROM retry_claims WHERE fingerprint=?)`,
		form.Fingerprint, time.Now().UnixMilli(), legacyRetryFingerprint(job))
	if err != nil {
		return unavailable()
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return web.Text("A retry has already been requested for this failure.").WithStatus(http.StatusConflict)
	}
	// Keep the claim if commit cannot be confirmed so the dashboard never
	// automatically repeats a request whose effect is uncertain.
	started := time.Now()
	if err := d.retryOnDatabase(r, job); err != nil {
		if errors.Is(err, errFailureChanged) {
			return web.Text("The failure changed. Reload the job page.").WithStatus(http.StatusConflict)
		}
		return web.Text("Retry could not be confirmed. Check the queue before retrying from the CLI.").
			WithStatus(http.StatusBadGateway)
	}
	d.observeRetry(r, job, started)
	return web.Redirect(retryWatchURL(id, started, latest.ID)).WithStatus(http.StatusSeeOther)
}

func retryWatchURL(id string, at time.Time, previous int64) string {
	return "/current/jobs/" + url.PathEscape(id) + "?watch=" + strconv.FormatInt(at.UnixMilli(), 10) + "&after=" + strconv.FormatInt(previous, 10)
}

func (d *Dashboard) observeRetryHistory(ctx context.Context, job retainedFailure, at time.Time) {
	d.submit(ctx, observation{Kind: "retry", Token: retryFingerprint(job), JobID: string(job.ID),
		Connection: job.Connection, Queue: job.Queue, At: at.UnixMilli()})
}

func (d *Dashboard) observeRetry(ctx context.Context, job retainedFailure, at time.Time) {
	d.observeRetryHistory(ctx, job, at)
	if slices.Contains(d.options.AutomaticQueues, job.Connection) || d.queueEncryption(job.Connection) != nil {
		if p, ok := envelope(job.Payload); ok {
			d.submit(ctx, observation{Kind: "enqueue", JobID: p.ID, Connection: job.Connection, Queue: job.Queue,
				Name: clip(p.Name, 200), At: at.UnixMilli(), Available: at.UnixMilli()})
		}
	}
}
