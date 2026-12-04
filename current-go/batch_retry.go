package current

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

const maxBatchRetry = 100

// batchFailures binds all reads to one database handle. The POST calls it
// inside the same transaction used to requeue every verified failed member.
func (d *Dashboard) batchFailures(ctx context.Context, id queue.BatchID) ([]retainedFailure, string, error) {
	cfg := config.From(ctx)
	b := cfg.Queue.Batches
	conn := db.From(ctx).Writer()
	store := queue.NewBatchStore(conn, b.Table, b.JobsTable)
	batch, found, err := store.Find(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if !found || batch.Cancelled() || batch.FailedJobs < 1 || batch.FailedJobs > maxBatchRetry {
		return nil, "", errFailureChanged
	}
	ids, err := db.Table(b.JobsTable).On(conn).Where("batch_id", "=", string(id)).Where("status", "=", "failed").
		OrderBy("job_id").Limit(maxBatchRetry + 1).Pluck[queue.JobID](ctx, "job_id")
	if err != nil {
		return nil, "", err
	}
	if len(ids) != batch.FailedJobs {
		return nil, "", errFailureChanged
	}
	jobs := make([]retainedFailure, 0, len(ids))
	h := sha256.New()
	for _, jobID := range ids {
		job, found, err := readFailure(ctx, jobID)
		if err != nil {
			return nil, "", err
		}
		if !found {
			continue
		}
		if !stockDatabaseQueue(ctx, job.Connection, b.Connection) && !d.redisRetrySupported(ctx, job) {
			return nil, "", errFailureChanged
		}
		jobs = append(jobs, job)
		h.Write([]byte(retryFingerprint(job)))
	}
	if len(jobs) == 0 {
		return nil, "", errFailureChanged
	}
	return jobs, hex.EncodeToString(h.Sum(nil)), nil
}

func databaseName(cfg *config.Config, name string) string {
	if name == "" {
		return cfg.Database.Default
	}
	return name
}

func stockDatabaseQueue(ctx context.Context, name, database string) bool {
	cfg := config.From(ctx)
	conn := cfg.Queue.Connections[name]
	return conn.Driver == "database" && conn.Table != "" &&
		databaseName(cfg, conn.Connection) == databaseName(cfg, database)
}

func batchRetryContext(r *web.Request) (context.Context, bool) {
	cfg := config.From(r)
	b, f := cfg.Queue.Batches, cfg.Queue.Failed
	if f.Discard || f.Table == "" || b.Table == "" || b.JobsTable == "" ||
		databaseName(cfg, b.Connection) != databaseName(cfg, f.Connection) {
		return nil, false
	}
	var ctx context.Context = r
	if b.Connection != "" {
		ctx = db.Connection(ctx, b.Connection)
	}
	return ctx, supportedRetryDialect(db.From(ctx).Dialect())
}

func (d *Dashboard) batchRetryForm(r *web.Request, batch *queue.Batch) *retryForm {
	if batch.Cancelled() || batch.FailedJobs < 1 || d.options.AuthorizeRetry == nil || !r.HasSession() || !d.options.AuthorizeRetry(r) {
		return nil
	}
	ctx, ok := batchRetryContext(r)
	if !ok {
		return nil
	}
	_, fingerprint, err := d.batchFailures(ctx, batch.ID)
	if err != nil {
		return nil
	}
	return &retryForm{Token: r.Session().Token(), Fingerprint: fingerprint}
}

func (d *Dashboard) retryBatch(r *web.Request) *web.Response {
	var form struct {
		Token       string `json:"_token"`
		Fingerprint string `json:"failure"`
	}
	if d.options.AuthorizeRetry == nil || !d.options.AuthorizeRetry(r) || !r.HasSession() ||
		r.BindInto(&form) != nil || form.Token == "" || subtle.ConstantTimeCompare([]byte(form.Token), []byte(r.Session().Token())) != 1 {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	id := r.PathValue("id")
	if !queueArgument.MatchString(id) {
		return notFound()
	}
	ctx, ok := batchRetryContext(r)
	if !ok {
		return web.Text("Atomic retry is unavailable for this batch.").WithStatus(http.StatusConflict)
	}
	started := time.Now()
	var retried []retainedFailure
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	jobs, fingerprint, err := d.batchFailures(ctx, queue.BatchID(id))
	if err != nil || subtle.ConstantTimeCompare([]byte(fingerprint), []byte(form.Fingerprint)) != 1 {
		if err != nil && !errors.Is(err, errFailureChanged) {
			return unavailable()
		}
		return web.Text("The batch failures changed. Reload the batch page.").WithStatus(http.StatusConflict)
	}
	redisMembers := 0
	for _, job := range jobs {
		if d.redisRetrySupported(ctx, job) {
			redisMembers++
		}
	}
	if redisMembers > 0 {
		if redisMembers != len(jobs) {
			return web.Text("Retry the members individually when a batch spans queue drivers.").WithStatus(http.StatusConflict)
		}
		for _, job := range jobs {
			queued, err := d.retryOnRedis(ctx, job)
			if queued {
				d.observeRetry(r, job, started)
			} else if err == nil {
				d.observeRetryHistory(r, job, started)
			}
			if err != nil && !errors.Is(err, errFailureChanged) {
				return web.Text("Some retries may already be queued. Reload the batch to resume.").WithStatus(http.StatusBadGateway)
			}
		}
		return web.Redirect("/current/batches/" + id).WithStatus(http.StatusSeeOther)
	}
	err = db.Transaction(ctx, func(txctx context.Context) error {
		if db.From(txctx).Dialect() != db.SQLite {
			batch := db.Table(config.From(txctx).Queue.Batches.Table).Where("id", "=", id).LockForUpdate()
			if _, err := batch.Pluck[string](txctx, "id"); err != nil {
				return err
			}
			for _, job := range jobs {
				if err := lockFailure(txctx, job.ID); err != nil {
					return err
				}
			}
		}
		jobs, fingerprint, err := d.batchFailures(txctx, queue.BatchID(id))
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare([]byte(fingerprint), []byte(form.Fingerprint)) != 1 {
			return errFailureChanged
		}
		cfg := config.From(txctx)
		tx := db.From(txctx)
		connections := make(map[string]queue.Connection)
		for _, job := range jobs {
			connections[job.Connection] = queue.Connection{Driver: d.retryDriver(job.Connection, queue.NewDatabaseDriver(tx, cfg.Queue.Connections[job.Connection].Table))}
		}
		q, err := queue.New(queue.Config{Default: jobs[0].Connection, Connections: connections, Failed: queue.NewFailedJobs(tx, cfg.Queue.Failed.Table)})
		if err != nil {
			return err
		}
		for _, job := range jobs {
			if err := q.Retry(txctx, job.FailedJob); err != nil {
				return err
			}
		}
		retried = jobs
		return nil
	})
	if errors.Is(err, errFailureChanged) {
		return web.Text("The batch failures changed. Reload the batch page.").WithStatus(http.StatusConflict)
	}
	if err != nil {
		return web.Text("Batch retry could not be confirmed. Check the queue before retrying again.").WithStatus(http.StatusBadGateway)
	}
	for _, job := range retried {
		d.observeRetry(r, job, started)
	}
	return web.Redirect("/current/batches/" + id).WithStatus(http.StatusSeeOther)
}

func supportedRetryDialect(dialect db.Dialect) bool {
	switch dialect {
	case db.SQLite, db.Postgres, db.MySQL, db.MariaDB:
		return true
	default:
		return false
	}
}

func lockFailure(ctx context.Context, id queue.JobID) error {
	if db.From(ctx).Dialect() == db.SQLite {
		return nil
	}
	_, err := db.Table(config.From(ctx).Queue.Failed.Table).
		Where("job_id", "=", string(id)).LockForUpdate().Pluck[string](ctx, "job_id")
	return err
}
