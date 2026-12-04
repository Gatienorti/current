package current

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

const batchPassSize = 50

type batchPass struct {
	Batch            string
	High, After      int64
	At, Expires      int64
	Retried, Skipped int64
	Selected         []string `json:",omitempty"`
}

func batchPassMAC(r *web.Request, data string) []byte {
	h := hmac.New(sha256.New, []byte(config.From(r).App.Key))
	h.Write([]byte("current:batch-pass:v1:" + data))
	return h.Sum(nil)
}

func encodeBatchPass(r *web.Request, p batchPass) string {
	data, _ := json.Marshal(p)
	s := base64.RawURLEncoding.EncodeToString(data)
	return s + "." + base64.RawURLEncoding.EncodeToString(batchPassMAC(r, s))
}

func decodeBatchPass(r *web.Request, token, id string) (batchPass, bool) {
	var pass batchPass
	if config.From(r).App.Key == "" || len(token) > 8192 {
		return pass, false
	}
	body, signature, ok := strings.Cut(token, ".")
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	if !ok || err != nil || !hmac.Equal(sig, batchPassMAC(r, body)) {
		return pass, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || json.Unmarshal(raw, &pass) != nil {
		return pass, false
	}
	return pass, pass.Batch == id && pass.High >= pass.After && time.Now().UnixMilli() < pass.Expires
}

type batchFailurePointer struct {
	ID    int64
	JobID string
}

func beginBatchPass(r *web.Request, ctx context.Context, id string, selected []string) (batchPass, error) {
	var pass batchPass
	b := config.From(ctx).Queue.Batches
	if config.From(r).App.Key == "" {
		return pass, errFailureChanged
	}
	store := queue.NewBatchStore(db.From(ctx).Writer(), b.Table, b.JobsTable)
	batch, found, err := store.Find(ctx, queue.BatchID(id))
	if err != nil {
		return pass, err
	}
	if !found || batch.Cancelled() || batch.FailedJobs == 0 {
		return pass, errFailureChanged
	}
	if len(selected) > batchPassSize {
		return pass, errFailureChanged
	}
	for _, job := range selected {
		if !queueArgument.MatchString(job) {
			return pass, errFailureChanged
		}
	}
	high, err := db.Table(config.From(ctx).Queue.Failed.Table).On(db.From(ctx).Writer()).OrderByDesc("id").Limit(1).Pluck[int64](ctx, "id")
	if err != nil {
		return pass, err
	}
	if len(high) == 0 {
		return pass, errFailureChanged
	}
	now := time.Now()
	return batchPass{Batch: id, High: high[0], At: now.UnixMilli(), Expires: now.Add(24 * time.Hour).UnixMilli(), Selected: selected}, nil
}

func batchPassPage(ctx context.Context, p batchPass) ([]batchFailurePointer, error) {
	cfg := config.From(ctx).Queue
	// The failed store's physical ID identifies each failure generation and
	// provides a stable walk. A newer failure for the same job gets a new ID.
	members := db.Table(cfg.Batches.JobsTable).Select("job_id").Where("batch_id", "=", p.Batch).Where("status", "=", "failed")
	query := db.Table(cfg.Failed.Table).On(db.From(ctx).Writer()).Select("id", "job_id").
		Where("id", ">", p.After).Where("id", "<=", p.High).Where("failed_at", "<=", time.UnixMilli(p.At)).
		WhereIn("job_id", members).OrderBy("id").Limit(batchPassSize + 1)
	if len(p.Selected) > 0 {
		query = query.WhereIn("job_id", p.Selected)
	}
	return query.Get[batchFailurePointer](ctx)
}

func (d *Dashboard) advanceBatchPass(r *web.Request, ctx context.Context, pass batchPass) (batchPass, bool, error) {
	b := config.From(ctx).Queue.Batches
	store := queue.NewBatchStore(db.From(ctx).Writer(), b.Table, b.JobsTable)
	batch, ok, err := store.Find(ctx, queue.BatchID(pass.Batch))
	if err != nil {
		return pass, true, err
	}
	if !ok || batch.Cancelled() {
		return pass, false, errFailureChanged
	}
	rows, err := batchPassPage(ctx, pass)
	if err != nil {
		return pass, true, err
	}
	more := len(rows) > batchPassSize
	for _, row := range rows[:min(len(rows), batchPassSize)] {
		job, found, err := readFailure(ctx, queue.JobID(row.JobID))
		if err != nil {
			return pass, true, err
		}
		if !found || job.generation != row.ID || !d.batchMemberCanRetry(ctx, b.Connection, job) {
			pass.After = row.ID
			pass.Skipped++
			continue
		}
		at := time.Now()
		if d.redisRetrySupported(ctx, job) {
			queued, err := d.retryOnRedis(ctx, job)
			if queued {
				d.observeRetry(r, job, at)
			}
			if err != nil && !errors.Is(err, errFailureChanged) {
				return pass, true, err
			}
			if err == nil && !queued {
				d.observeRetryHistory(r, job, at)
			}
			if errors.Is(err, errFailureChanged) {
				pass.Skipped++
			} else {
				pass.Retried++
			}
		} else {
			// The database requeue and deletion commit together. Replaying an
			// earlier cursor cannot find the deleted physical failure again.
			err = d.retryOnDatabaseContext(ctx, job, func(txctx context.Context) error {
				writer := db.From(txctx).Writer()
				record := db.Table(b.Table).On(writer).Where("id", "=", pass.Batch).WhereNull("cancelled_at")
				if writer.Dialect() != db.SQLite {
					record = record.LockForUpdate()
				}
				ids, err := record.Limit(1).Pluck[string](txctx, "id")
				if err != nil {
					return err
				}
				if len(ids) == 0 {
					return errFailureChanged
				}
				return nil
			})
			if err != nil && !errors.Is(err, errFailureChanged) {
				return pass, true, err
			}
			if errors.Is(err, errFailureChanged) {
				pass.Skipped++
			} else {
				pass.Retried++
				d.observeRetry(r, job, at)
			}
		}
		pass.After = row.ID
	}
	return pass, more, nil
}

func (d *Dashboard) batchMemberCanRetry(ctx context.Context, database string, job retainedFailure) bool {
	return stockDatabaseQueue(ctx, job.Connection, database) || d.redisRetrySupported(ctx, job)
}

func (d *Dashboard) retryBatchPass(r *web.Request) *web.Response {
	var form struct {
		Token string   `json:"_token"`
		Pass  string   `json:"pass"`
		Scope string   `json:"scope"`
		Job   []string `json:"job"`
	}
	token := d.batchPassToken(r)
	if token == "" || r.BindInto(&form) != nil || subtle.ConstantTimeCompare([]byte(token), []byte(form.Token)) != 1 {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	id := r.PathValue("id")
	if !queueArgument.MatchString(id) {
		return notFound()
	}
	ctx, ok := batchRetryContext(r)
	if !ok {
		return unavailable()
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var pass batchPass
	var err error
	if form.Pass != "" {
		var valid bool
		pass, valid = decodeBatchPass(r, form.Pass, id)
		if !valid {
			return web.Text("The retry pass expired or changed. Reload the batch page.").WithStatus(http.StatusConflict)
		}
	} else {
		switch form.Scope {
		case "selected":
			if len(form.Job) == 0 {
				return web.Text("Select at least one failed member.").WithStatus(http.StatusUnprocessableEntity)
			}
		case "all":
			form.Job = nil
		default:
			return web.Text("Invalid batch retry scope.").WithStatus(http.StatusBadRequest)
		}
		pass, err = beginBatchPass(r, ctx, id, form.Job)
		if errors.Is(err, errFailureChanged) {
			return web.Text("The batch has no eligible failures.").WithStatus(http.StatusConflict)
		}
		if err != nil {
			return unavailable()
		}
	}
	pass, more, err := d.advanceBatchPass(r, ctx, pass)
	if errors.Is(err, errFailureChanged) {
		return web.Text("The batch changed. Reload the batch page.").WithStatus(http.StatusConflict)
	}
	next := url.Values{"retried": {strconv.FormatInt(pass.Retried, 10)}, "skipped": {strconv.FormatInt(pass.Skipped, 10)}}
	if more {
		next.Set("pass", encodeBatchPass(r, pass))
	}
	if err != nil {
		next.Set("interrupted", "1")
	}
	return web.Redirect("/current/batches/" + id + "?" + next.Encode()).WithStatus(http.StatusSeeOther)
}

func (d *Dashboard) batchPassToken(r *web.Request) string {
	if config.From(r).App.Key == "" || d.options.AuthorizeRetry == nil || !r.HasSession() || !d.options.AuthorizeRetry(r) {
		return ""
	}
	return r.Session().Token()
}
