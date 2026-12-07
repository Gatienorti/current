package tests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	current "github.com/Gatienorti/current/current-go"
	goredis "github.com/redis/go-redis/v9"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/queue"
	"go.laravel.com/redis"
	"go.laravel.com/web"
)

const sealedFixture = "fixture-secret-queue-body"
const sealedJobName = "Encrypted test job"

type encryptedFixtureJob struct {
	Secret string `json:"secret"`
	Public string `json:"public"`
}

func (encryptedFixtureJob) JobName() string           { return sealedJobName }
func (encryptedFixtureJob) JobOptions() queue.Options { return queue.Options{Tries: 2} }
func (j encryptedFixtureJob) Handle(ctx context.Context) error {
	if j.Secret != sealedFixture {
		undecryptedJobCalls.Add(1)
		return errors.New("test payload was not decrypted")
	}
	switch j.Public {
	case "success":
		return nil
	case "release":
		if queue.AttemptOf(ctx).Number() == 1 {
			return queue.Release(0)
		}
	}
	return errors.New("fixture job failed with " + j.Secret)
}

func encryptedFixtureOptions(opts *current.Options, cfg *config.Config) {
	opts.PayloadEncryption = &current.PayloadEncryptionOptions{
		Connections: []string{cfg.Queue.Default}, ActiveKey: "primary",
		Keys: map[string][]byte{"primary": bytes.Repeat([]byte{9}, 32)},
	}
	opts.ArgumentFields = map[string][]string{sealedJobName: {"public", "secret"}}
}

func assertSealed(t *testing.T, raw []byte, key string) {
	t.Helper()
	if bytes.Contains(raw, []byte(sealedFixture)) {
		t.Fatal("broker payload contains plaintext")
	}
	var doc struct {
		Data struct {
			Encrypted struct {
				Key        string
				Ciphertext string
			} `json:"_current_encrypted"`
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil ||
		doc.Data.Encrypted.Key != key || doc.Data.Encrypted.Ciphertext == "" {
		t.Fatalf("missing or invalid ciphertext envelope: %v", err)
	}
}

func encryptedBrokerPayload(t *testing.T, ctx context.Context) []byte {
	t.Helper()
	cfg := config.From(ctx).Queue
	c := cfg.Connections[cfg.Default]
	if c.Driver == "redis" {
		client, err := redis.Manager(ctx).Client(c.Connection)
		if err != nil {
			t.Fatal(err)
		}
		values, err := client.HVals(ctx, "queues:{"+c.Queue+"}:payloads").Result()
		if err != nil || len(values) != 1 {
			t.Fatalf("Redis payload count: %d (%v)", len(values), err)
		}
		return []byte(values[0])
	}
	values, err := db.Table(c.Table).Where("queue", "=", c.Queue).Pluck[string](ctx, "payload")
	if err != nil || len(values) != 1 {
		t.Fatalf("SQL payload count: %d (%v)", len(values), err)
	}
	return []byte(values[0])
}

func processEncrypted(t *testing.T, ctx context.Context, worker *queue.Worker, route string, want queue.Outcome) {
	t.Helper()
	job, err := worker.Reserve(ctx, []string{route})
	if err != nil || job == nil {
		t.Fatalf("reserve: %v", err)
	}
	if !bytes.Contains(job.Payload(), []byte(sealedFixture)) {
		t.Fatal("worker could not decode the job")
	}
	outcome, err := worker.Process(ctx, job)
	if err != nil || outcome.Outcome != want {
		t.Fatalf("process: %s, want %s (%v)", outcome.Outcome, want, err)
	}
}

func TestEncryptedJobDispatchReleaseFailureAndBothRetryEntrypoints(t *testing.T) {
	for _, backend := range []string{"database", "redis", "postgres", "mysql", "mariadb"} {
		t.Run(backend, func(t *testing.T) {
			app, client, address := queueParityApp(t, backend, encryptedFixtureOptions)
			ctx := app.Context(t.Context())
			driver := config.From(ctx).Queue.Default
			name := config.From(ctx).Queue.Connections[driver].Queue
			q := queue.From(ctx)
			t.Cleanup(func() { _, _ = q.Clear(context.WithoutCancel(ctx), driver, name) })
			job := encryptedFixtureJob{Secret: sealedFixture, Public: "release"}
			ids, err := q.Bulk(ctx, job)
			if err != nil || len(ids) != 1 {
				t.Fatalf("bulk enqueue: %v", err)
			}
			pending := parityPage(t, client, address+"/current/pending")
			if !strings.Contains(pending, string(ids[0])) || strings.Contains(pending, sealedFixture) {
				t.Fatal("incorrect pending observation")
			}
			initial := encryptedBrokerPayload(t, ctx)
			assertSealed(t, initial, "primary")
			worker, err := q.Worker(driver)
			if err != nil {
				t.Fatal(err)
			}
			processEncrypted(t, ctx, worker, name, queue.Released)
			if !bytes.Equal(initial, encryptedBrokerPayload(t, ctx)) {
				t.Fatal("release changed ciphertext")
			}
			processEncrypted(t, ctx, worker, name, queue.Failed)
			found, has, err := q.Failed().Find(ctx, ids[0])
			if err != nil || !has {
				t.Fatalf("missing encrypted failure: %v", err)
			}
			assertSealed(t, found.Payload, "primary")
			if !bytes.Equal(initial, found.Payload) || strings.Contains(found.Error, sealedFixture) {
				t.Fatal("failed storage changed payload or leaked error data")
			}
			path := address + "/current/jobs/" + string(ids[0])
			detail := parityPage(t, client, path)
			if strings.Contains(detail, sealedFixture) || !strings.Contains(detail, "[redacted]") {
				t.Fatal("job details exposed encrypted arguments")
			}
			request := url.Values{"_token": {parityField(t, `name="_token" value="([^"]+)"`, detail)},
				"failure": {parityField(t, `name="failure" value="([^"]+)"`, detail)}}
			parityPost(t, client, path+"/retry", request, http.StatusSeeOther)
			retry := encryptedBrokerPayload(t, ctx)
			assertSealed(t, retry, "primary")
			if bytes.Equal(initial, retry) {
				t.Fatal("retry reused the old encrypted delivery")
			}
			processEncrypted(t, ctx, worker, name, queue.Released)
			processEncrypted(t, ctx, worker, name, queue.Failed)
			found, has, err = q.Failed().Find(ctx, ids[0])
			if err != nil || !has {
				t.Fatalf("new failed generation: %v", err)
			}
			// This is the same stock API used by Laravel Go's queue:retry command.
			if err := q.Retry(ctx, found); err != nil {
				t.Fatal(err)
			}
			assertSealed(t, encryptedBrokerPayload(t, ctx), "primary")
			maintenance := address + "/current/maintenance"
			page := parityPage(t, client, maintenance)
			form := url.Values{"_token": {parityField(t, `name="_token" type="hidden" value="([^"]+)"`, page)},
				"action": {"clear"}, "connection": {driver}, "queue": {name}, "confirm": {driver + ":" + name},
				"operation": {parityField(t, `name="operation" type="hidden" value="([^"]+)"`, page)}}
			parityPost(t, client, maintenance, form, http.StatusSeeOther)
			if page := parityPage(t, client, address+"/current/pending"); strings.Contains(page, string(ids[0])) {
				t.Fatal("cleared encrypted job still appears in Pending")
			}
		})
	}
}

func TestEncryptedFailureRecoveryDoesNotRepeatHandler(t *testing.T) {
	app, _, _ := queueParityApp(t, "database", encryptedFixtureOptions)
	ctx := app.Context(t.Context())
	q := queue.From(ctx)
	id, err := q.Dispatch(ctx, encryptedFixtureJob{Secret: sealedFixture, Public: "failure"})
	if err != nil {
		t.Fatal(err)
	}
	w, err := q.Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	processEncrypted(t, ctx, w, "default", queue.Retrying)
	if _, err := db.From(ctx).Exec(ctx, `CREATE TRIGGER hold_encrypted_terminal BEFORE DELETE ON jobs
		BEGIN SELECT RAISE(ABORT,'test lost broker acknowledgment'); END`); err != nil {
		t.Fatal(err)
	}
	reserved, err := w.Reserve(ctx, []string{"default"})
	if err != nil || reserved == nil {
		t.Fatalf("reserve: %v", err)
	}
	if _, err := w.Process(ctx, reserved); err == nil {
		t.Fatal("expected an interrupted terminal settlement")
	}
	failed, ok, err := q.Failed().Find(ctx, id)
	if err != nil || !ok {
		t.Fatalf("missing durable encrypted failure: %v", err)
	}
	assertSealed(t, failed.Payload, "primary")
	if _, err := db.From(ctx).Exec(ctx, "DROP TRIGGER hold_encrypted_terminal"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Table("jobs").Where("queue", "=", "default").Update(ctx, db.Values{"reserved_at": time.Now().Add(-2 * queue.Lease)}); err != nil {
		t.Fatal(err)
	}
	if work, err := w.Reserve(ctx, []string{"default"}); err != nil || work != nil {
		t.Fatalf("exhausted job offered for execution again: %v", err)
	}
	if _, ok, err := q.Failed().Find(ctx, id); err != nil || !ok {
		t.Fatalf("failure lost during recovery: %v", err)
	}
}

func TestEncryptedQueueRejectsTamperingAndSupportsKeyRotation(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.App.BasePath = dir
	cfg.App.Key = "0123456789abcdef0123456789abcdef"
	cfg.Database.URL = "sqlite:" + filepath.Join(dir, "app.sqlite")
	cfg.Queue.Default = "database"
	oldKey, newKey := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	open := func(active string, keys map[string][]byte) (*laravel.App, *current.Dashboard) {
		t.Helper()
		d, err := current.Open(current.Options{HistoryPath: filepath.Join(dir, "history.sqlite"),
			Authorize:         func(*web.Request) *web.Response { return nil },
			PayloadEncryption: &current.PayloadEncryptionOptions{Connections: []string{"database"}, ActiveKey: active, Keys: keys}})
		if err != nil {
			t.Fatal(err)
		}
		a, err := d.Boot(laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Jobs: []any{encryptedFixtureJob{}}})
		if err != nil {
			_ = d.Close()
			t.Fatal(err)
		}
		return a, d
	}
	first, history := open("old", map[string][]byte{"old": oldKey})
	ctx := first.Context(t.Context())
	if err := queue.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.Dispatch(ctx, encryptedFixtureJob{Secret: sealedFixture, Public: "success"}); err != nil {
		t.Fatal(err)
	}
	raw := encryptedBrokerPayload(t, ctx)
	assertSealed(t, raw, "old")
	_ = first.Close()
	_ = history.Close()
	wrong, wrongHistory := open("new", map[string][]byte{"new": newKey})
	wrongCtx := wrong.Context(t.Context())
	missing, err := queue.From(wrongCtx).Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	if job, err := missing.Reserve(wrongCtx, []string{"default"}); err == nil || job != nil {
		t.Fatal("worker without the previous key accepted the job")
	}
	if !bytes.Equal(encryptedBrokerPayload(t, wrongCtx), raw) {
		t.Fatal("missing a key changed the original encrypted delivery")
	}
	if _, err := db.Table("jobs").Update(wrongCtx, db.Values{"reserved_at": time.Now().Add(-2 * queue.Lease)}); err != nil {
		t.Fatal(err)
	}
	_ = wrong.Close()
	_ = wrongHistory.Close()
	second, history := open("new", map[string][]byte{"old": oldKey, "new": newKey})
	defer history.Close()
	defer second.Close()
	ctx = second.Context(t.Context())
	w, err := queue.From(ctx).Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	processEncrypted(t, ctx, w, "default", queue.Succeeded)
	if _, err := queue.Dispatch(ctx, encryptedFixtureJob{Secret: sealedFixture, Public: "success"}); err != nil {
		t.Fatal(err)
	}
	raw = encryptedBrokerPayload(t, ctx)
	assertSealed(t, raw, "new")
	var header map[string]json.RawMessage
	if err := json.Unmarshal(raw, &header); err != nil {
		t.Fatal(err)
	}
	header["job"] = json.RawMessage(`"changed-job"`)
	tampered, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Table("jobs").Where("queue", "=", "default").Update(ctx, db.Values{"payload": string(tampered)}); err != nil {
		t.Fatal(err)
	}
	if job, err := w.Reserve(ctx, []string{"default"}); err == nil || job != nil {
		t.Fatal("tampered payload was returned to the worker")
	}
	if sizes, ok, err := queue.From(ctx).Sizes(ctx, "database", "default"); err != nil || !ok || sizes.Reserved != 1 {
		t.Fatalf("tampered job was removed or lost: %+v (%v)", sizes, err)
	}
}

func TestEncryptedBatchRetryAndChainedJobs(t *testing.T) {
	for _, backend := range []string{"database", "redis"} {
		t.Run(backend, func(t *testing.T) {
			app, client, address := queueParityApp(t, backend, encryptedFixtureOptions)
			ctx := app.Context(t.Context())
			cfg := config.From(ctx).Queue
			route := cfg.Connections[cfg.Default].Queue
			q := queue.From(ctx)
			t.Cleanup(func() { _, _ = q.Clear(context.WithoutCancel(ctx), cfg.Default, route) })
			w, err := q.Worker(cfg.Default)
			if err != nil {
				t.Fatal(err)
			}
			failure := encryptedFixtureJob{Secret: sealedFixture, Public: "release"}
			batch, err := queue.NewBatch(failure, failure).AllowFailures().OnQueue(route).Dispatch(ctx)
			if err != nil {
				t.Fatal(err)
			}
			sequence := []queue.Outcome{queue.Released, queue.Failed, queue.Released, queue.Failed}
			if backend == "redis" {
				sequence = []queue.Outcome{queue.Released, queue.Released, queue.Failed, queue.Failed}
			}

			for _, status := range sequence {
				processEncrypted(t, ctx, w, route, status)
			}
			before, err := q.Failed().All(ctx)
			if err != nil || len(before) != 2 {
				t.Fatalf("want two encrypted failures: %v", err)
			}
			for _, member := range before {
				assertSealed(t, member.Payload, "primary")
			}
			path := address + "/current/batches/" + string(batch)
			detail := parityPage(t, client, path)
			form := url.Values{"_token": {parityField(t, `name="_token" value="([^"]+)"`, detail)},
				"failure": {parityField(t, `name="failure" value="([^"]+)"`, detail)}}
			parityPost(t, client, path+"/retry", form, http.StatusSeeOther)
			for _, status := range sequence {
				processEncrypted(t, ctx, w, route, status)
			}
			// The paged retry action also needs to use the encrypted writer.
			detail = parityPage(t, client, path)
			pass := url.Values{"_token": {parityField(t, `name="_token" value="([^"]+)"`, detail)}, "scope": {"all"}}
			parityPost(t, client, path+"/pass", pass, http.StatusSeeOther)
			for _, status := range sequence {
				processEncrypted(t, ctx, w, route, status)
			}

			success := encryptedFixtureJob{Secret: sealedFixture, Public: "success"}
			if _, err := queue.NewChain(success, success).OnQueue(route).Dispatch(ctx); err != nil {
				t.Fatal(err)
			}
			assertSealed(t, encryptedBrokerPayload(t, ctx), "primary")
			processEncrypted(t, ctx, w, route, queue.Succeeded)
			assertSealed(t, encryptedBrokerPayload(t, ctx), "primary")
			processEncrypted(t, ctx, w, route, queue.Succeeded)
		})
	}
}

func TestEncryptedQueueRolloutSealsLegacyFailures(t *testing.T) {
	for _, allow := range []bool{false, true} {
		label := "strict"
		if allow {
			label = "migration"
		}
		t.Run(label, func(t *testing.T) {
			app, _, _ := queueParityApp(t, "database", func(o *current.Options, cfg *config.Config) {
				encryptedFixtureOptions(o, cfg)
				o.PayloadEncryption.AllowPlaintext = allow
			})
			ctx := app.Context(t.Context())
			cfg := config.From(ctx).Queue.Connections["database"]
			id := queue.JobID(queue.NewID())
			legacy, err := json.Marshal(map[string]any{"version": 1, "id": id, "job": sealedJobName, "dispatched_at": time.Now().Unix(), "data": encryptedFixtureJob{Secret: sealedFixture, Public: "failure"}})
			if err != nil {
				t.Fatal(err)
			}
			stock := queue.NewDatabaseDriver(db.From(ctx), cfg.Table)
			if err := stock.Push(ctx, cfg.Queue, legacy, 0); err != nil {
				t.Fatal(err)
			}
			q := queue.From(ctx)
			w, err := q.Worker("database")
			if err != nil {
				t.Fatal(err)
			}
			if !allow {
				if job, err := w.Reserve(ctx, []string{cfg.Queue}); err == nil || job != nil {
					t.Fatal("strict mode offered an unencrypted job")
				}
				if !bytes.Equal(encryptedBrokerPayload(t, ctx), legacy) {
					t.Fatal("strict mode removed a legacy delivery")
				}
				return
			}
			processEncrypted(t, ctx, w, cfg.Queue, queue.Retrying)
			processEncrypted(t, ctx, w, cfg.Queue, queue.Failed)
			failed, ok, err := q.Failed().Find(ctx, id)
			if err != nil || !ok {
				t.Fatalf("missing migrated failure: %v", err)
			}
			assertSealed(t, failed.Payload, "primary")
		})
	}
}

func TestEncryptedRedisRecoveryFencesOriginalDeliveryAfterRetry(t *testing.T) {
	app, _, _ := queueParityApp(t, "redis", encryptedFixtureOptions)
	ctx := app.Context(t.Context())
	q := queue.From(ctx)
	cfg := config.From(ctx).Queue
	conn := cfg.Connections["redis"]
	t.Cleanup(func() { _, _ = q.Clear(context.WithoutCancel(ctx), "redis", conn.Queue) })
	id, err := q.Dispatch(ctx, encryptedFixtureJob{Secret: sealedFixture, Public: "success"})
	if err != nil {
		t.Fatal(err)
	}
	raw := encryptedBrokerPayload(t, ctx)
	w, err := q.Worker("redis")
	if err != nil {
		t.Fatal(err)
	}
	old, err := w.Reserve(ctx, []string{conn.Queue})
	if err != nil || old == nil {
		t.Fatalf("reserve old delivery: %v", err)
	}
	// Model a process exit immediately after the durable SQL commit and
	// before the Redis acknowledgment. The original remains reserved.
	sum := sha256.Sum256(raw)
	if err := db.Transaction(ctx, func(tx context.Context) error {
		if err := db.Table("current_encrypted_job_terminal").Insert(tx, db.Values{"digest": hex.EncodeToString(sum[:])}); err != nil {
			return err
		}
		return db.Table(cfg.Failed.Table).Insert(tx, db.Values{"job_id": string(id), "connection": "redis",
			"queue": conn.Queue, "payload": string(raw), "error": "synthetic terminal failure", "failed_at": time.Now()})
	}); err != nil {
		t.Fatal(err)
	}
	failed, ok, err := q.Failed().Find(ctx, id)
	if err != nil || !ok {
		t.Fatalf("failed receipt: %v", err)
	}
	if err := q.Retry(ctx, failed); err != nil {
		t.Fatal(err)
	}
	broker, err := redis.Manager(ctx).Client(conn.Connection)
	if err != nil {
		t.Fatal(err)
	}
	reserved := "queues:{" + conn.Queue + "}:reserved"
	members, err := broker.ZRange(ctx, reserved, 0, -1).Result()
	if err != nil || len(members) != 1 {
		t.Fatalf("original delivery missing: %v", err)
	}
	if err := broker.ZAdd(ctx, reserved, goredis.Z{Member: members[0], Score: float64(time.Now().Add(-time.Second).UnixMilli())}).Err(); err != nil {
		t.Fatal(err)
	}
	fresh, err := w.Reserve(ctx, []string{conn.Queue})
	if err != nil || fresh == nil || fresh.Attempts() != 1 {
		t.Fatalf("original delivery was offered instead of the explicitly retried delivery: %v", err)
	}
	if outcome, err := w.Process(ctx, fresh); err != nil || outcome.Outcome != queue.Succeeded {
		t.Fatalf("process retried job: %v, %v", outcome, err)
	}
	if leftover, err := w.Reserve(ctx, []string{conn.Queue}); err != nil || leftover != nil {
		t.Fatalf("old delivery was not acknowledged: %v", err)
	}
}
