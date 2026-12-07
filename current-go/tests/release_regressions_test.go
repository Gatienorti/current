package tests

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	current "github.com/Gatienorti/current/current-go"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

func TestEncryptedPayloadFailsClosedOnStockWorker(t *testing.T) {
	for _, backend := range []string{"database", "redis"} {
		t.Run(backend, func(t *testing.T) {
			app, _, _ := queueParityApp(t, backend, encryptedFixtureOptions)
			ctx := app.Context(t.Context())
			cfg := config.From(ctx)
			q := queue.From(ctx)
			name := cfg.Queue.Connections[backend].Queue
			id, err := queue.Dispatch(ctx, encryptedFixtureJob{Secret: sealedFixture, Public: "success"})
			if err != nil {
				t.Fatal(err)
			}
			original := encryptedBrokerPayload(t, ctx)
			stock, err := laravel.New(laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Jobs: []any{encryptedFixtureJob{}}})
			if err != nil {
				t.Fatal(err)
			}
			defer stock.Close()
			stockCtx := stock.Context(t.Context())
			worker, err := queue.From(stockCtx).Worker(backend)
			if err != nil {
				t.Fatal(err)
			}
			before := undecryptedJobCalls.Load()
			job, err := worker.Reserve(stockCtx, []string{name})
			if err != nil || job == nil {
				t.Fatalf("stock reserve: %v", err)
			}
			result, err := worker.Process(stockCtx, job)
			if err != nil || result.Outcome != queue.Failed || undecryptedJobCalls.Load() != before {
				t.Fatalf("stock worker did not reject before handler: %v (%v)", result, err)
			}
			failed, found, err := q.Failed().Find(ctx, id)
			if err != nil || !found || !bytes.Equal(original, failed.Payload) || strings.Contains(failed.Error, sealedFixture) {
				t.Fatalf("quarantined job was not retained as ciphertext: %v", err)
			}
			if err := q.Retry(ctx, failed); err != nil {
				t.Fatal(err)
			}
			configured, err := q.Worker(backend)
			if err != nil {
				t.Fatal(err)
			}
			processEncrypted(t, ctx, configured, name, queue.Succeeded)
		})
	}
}

var undecryptedJobCalls atomic.Int64

func TestEncryptedConnectionRejectsApplicationDriverOverride(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.App.BasePath = dir
	cfg.App.Key = "0123456789abcdef0123456789abcdef"
	cfg.Queue.Default = "database"
	cfg.Database.URL = "sqlite:" + filepath.Join(dir, "app.sqlite")
	opts := current.Options{HistoryPath: filepath.Join(dir, "current.sqlite"), Authorize: func(*web.Request) *web.Response { return nil }}
	encryptedFixtureOptions(&opts, cfg)
	dashboard, err := current.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer dashboard.Close()
	options := laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Jobs: []any{encryptedFixtureJob{}},
		QueueConnections: map[string]queue.Connection{"database": {Driver: queue.DiscardDriver, Queue: "default"}},
		Services: func(*config.Env, *laravel.App) any {
			t.Error("startup reached the application services with an overridden encrypted connection")
			return nil
		},
	}
	app, err := dashboard.Boot(options)
	if app != nil {
		app.Close()
	}
	if err == nil || !strings.Contains(err.Error(), `encrypted queue connection "database" was overridden`) {
		t.Fatalf("expected boot error for encrypted override, got %v", err)
	}
	options.Packages = []laravel.Package{dashboard}
	app, err = laravel.New(options)
	if app != nil {
		app.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "use Dashboard.Boot") {
		t.Fatalf("direct registration should fail before any startup dispatch: %v", err)
	}
	options.QueueConnections = nil
	options.Packages = nil
	options.Register = func(r *laravel.Registrar) error {
		r.QueueConnection("database", queue.Connection{Driver: queue.DiscardDriver, Queue: "default"})
		return nil
	}
	options.Services = func(_ *config.Env, app *laravel.App) any {
		_, err := queue.Dispatch(app.Context(t.Context()), encryptedFixtureJob{Secret: sealedFixture})
		if err == nil || !strings.Contains(err.Error(), "before Laravel finished booting") {
			t.Errorf("early dispatch bypassed the reserved encrypted driver: %v", err)
		}
		return &struct{ Marker string }{"ready"}
	}
	app, err = dashboard.Boot(options)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ctx := app.Context(t.Context())
	if err := queue.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.Dispatch(ctx, encryptedFixtureJob{Secret: sealedFixture}); err != nil {
		t.Fatal(err)
	}
	assertSealed(t, encryptedBrokerPayload(t, ctx), "primary")
}

func TestForgetFailedHistoryAndResumeBulkCleanup(t *testing.T) {
	for _, backend := range []string{"database", "redis", "postgres", "mysql", "mariadb"} {
		t.Run(backend, func(t *testing.T) {
			app, client, address := queueParityApp(t, backend)
			ctx := app.Context(t.Context())
			cfg := config.From(ctx).Queue
			worker, err := queue.From(ctx).Worker(cfg.Default)
			if err != nil {
				t.Fatal(err)
			}
			fail := func() queue.JobID {
				t.Helper()
				id, err := queue.Dispatch(ctx, failsJob{})
				if err != nil {
					t.Fatal(err)
				}
				job, err := worker.Reserve(ctx, []string{cfg.Connections[cfg.Default].Queue})
				if err != nil || job == nil {
					t.Fatalf("reserve: %v", err)
				}
				result, err := worker.Process(ctx, job)
				if err != nil || result.Outcome != queue.Failed {
					t.Fatalf("process: %v (%v)", result, err)
				}
				return id
			}
			single, bulk := fail(), fail()
			path := address + "/current/jobs/" + string(single)
			page := parityPage(t, client, path)
			form := url.Values{"_token": {parityField(t, `name="_token" value="([^"]+)"`, page)},
				"history": {parityField(t, `name="history" value="([^"]+)"`, page)}}
			parityPost(t, client, path+"/forget", form, http.StatusSeeOther)
			if res, err := client.Get(path); err != nil || res.StatusCode != http.StatusNotFound {
				t.Fatalf("forgotten history was still visible: %v (%v)", res, err)
			} else {
				res.Body.Close()
			}
			failed := queue.From(ctx).Failed()
			if _, exists, err := failed.Find(ctx, single); err != nil || !exists {
				t.Fatalf("history-only action removed executable payload: %v", err)
			}
			if _, err := db.Table(cfg.Failed.Table).Update(ctx, db.Values{"failed_at": time.Now().Add(-time.Hour)}); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := app.Call(ctx, console.New(nil, &out, io.Discard), "current:forget", "--all", "--max-chunks=1", "--confirm"); err != nil {
				t.Fatal(err)
			}
			operation := parityField(t, `Forget operation ([A-Z2-7]{26})`, out.String())
			if page := parityPage(t, client, address+"/current/jobs/failed"); strings.Contains(page, string(bulk)) {
				t.Fatal("bulk history was not removed")
			}
			later := fail()
			if err := app.Call(ctx, console.New(nil, &out, io.Discard), "current:forget", "--all", "--resume="+operation, "--confirm"); err != nil {
				t.Fatal(err)
			}
			for _, id := range []queue.JobID{single, bulk} {
				if _, exists, err := failed.Find(ctx, id); err != nil || exists {
					t.Fatalf("snapshot payload survived: %v", err)
				}
			}
			if _, exists, err := failed.Find(ctx, later); err != nil || !exists {
				t.Fatalf("newer failure was removed: %v", err)
			}
		})
	}
}

type liveRetryJob struct{}

func (liveRetryJob) JobName() string { return "Review shipment" }
func (liveRetryJob) JobOptions() queue.Options {
	return queue.Options{Queue: "shipments"}
}
func (liveRetryJob) Handle(ctx context.Context) error {
	f := laravel.ServicesOf[*liveRetryFixture](ctx)
	ctx = f.dashboard.Observe(ctx, nil, nil)
	if err := current.Step(ctx, "Pack order", func(context.Context) error { return nil }); err != nil {
		return err
	}
	if f.runs.Add(1) == 1 {
		return errors.New("fixture first attempt")
	}
	close(f.started)
	select {
	case <-f.finish:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type liveRetryFixture struct {
	dashboard *current.Dashboard
	runs      atomic.Int64
	started   chan struct{}
	finish    chan struct{}
}

func TestRetryWatchFollowsRunningExecutionMapAndQueueTopology(t *testing.T) {
	dir := t.TempDir()
	source, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	f := &liveRetryFixture{started: make(chan struct{}), finish: make(chan struct{})}
	f.dashboard, err = current.Open(current.Options{
		HistoryPath: filepath.Join(dir, "history.sqlite"), AutomaticQueues: []string{"database"},
		Authorize: func(*web.Request) *web.Response { return nil }, AuthorizeRetry: func(*web.Request) bool { return true },
		SourceRoot: source, SourceJobs: map[string]any{"Review shipment": liveRetryJob{}},
		JobRoutes: []current.JobRoute{{QueueRoute: current.QueueRoute{Connection: "database", Queue: "fulfillment"}, Jobs: []string{"Validate order"}}},
		Supervisor: &current.SupervisorOptions{Instance: "shipping", StateDirectory: dir, Binary: "/unused/current-supervisor",
			Pools: []current.SupervisorPool{{Name: "fulfillment", Connection: "database", Queues: []string{"shipments", "fulfillment"}, Min: 1, Max: 70}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.dashboard.Close()
	cfg := config.Default()
	cfg.App.BasePath = dir
	cfg.App.Key = "0123456789abcdef0123456789abcdef"
	cfg.App.URL = "http://127.0.0.1"
	cfg.Queue.Default = "database"
	cfg.Database.URL = "sqlite:" + filepath.Join(dir, "app.sqlite")
	app, err := laravel.New(laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Packages: []laravel.Package{f.dashboard},
		Jobs: []any{liveRetryJob{}}, Services: func(*config.Env, *laravel.App) any { return f }})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ctx := app.Context(t.Context())
	if err := queue.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(app)
	defer server.Close()
	client := server.Client()
	client.Jar, _ = cookiejar.New(nil)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	topology := parityPage(t, client, server.URL+"/current/queues")
	for _, wanted := range []string{"shipping", "1–70 workers", "shared across queues", "shipments", "Review shipment", "Validate order"} {
		if !strings.Contains(topology, wanted) {
			t.Fatalf("topology omitted %q", wanted)
		}
	}

	id, err := queue.Dispatch(ctx, liveRetryJob{})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := queue.From(ctx).Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	job, err := worker.Reserve(ctx, []string{"shipments"})
	if err != nil || job == nil {
		t.Fatalf("reserve first attempt: %v", err)
	}
	if result, err := worker.Process(ctx, job); err != nil || result.Outcome != queue.Failed {
		t.Fatalf("fixture did not fail: %v (%v)", result, err)
	}
	path := server.URL + "/current/jobs/" + string(id)
	detail := parityPage(t, client, path)
	form := url.Values{"_token": {parityField(t, `name="_token" value="([^"]+)"`, detail)},
		"failure": {parityField(t, `name="failure" value="([^"]+)"`, detail)}}
	watch := server.URL + parityPost(t, client, path+"/retry", form, http.StatusSeeOther)
	if page := parityPage(t, client, watch); !strings.Contains(page, "Waiting for the next observed attempt") || !strings.Contains(page, "current-refresh") {
		t.Fatal("retry did not open the live view")
	}
	retry, err := worker.Reserve(ctx, []string{"shipments"})
	if err != nil || retry == nil {
		t.Fatalf("reserve retry: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		outcome, err := worker.Process(ctx, retry)
		if err == nil && outcome.Outcome != queue.Succeeded {
			err = fmt.Errorf("unexpected retry result %v", outcome)
		}
		done <- err
	}()
	defer func() {
		if f.finish != nil {
			close(f.finish)
		}
	}()
	select {
	case <-f.started:
	case <-time.After(3 * time.Second):
		t.Fatal("retry did not reach its instrumented step")
	}
	page := parityPage(t, client, watch)
	if !strings.Contains(page, "Retry attempt running") || !strings.Contains(page, "Pack order</strong>") {
		t.Fatal("running execution map did not contain the observed step")
	}
	close(f.finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.finish = nil
	page = parityPage(t, client, watch)
	if !strings.Contains(page, "Retry attempt finished") || !strings.Contains(page, "data-refresh-done") ||
		!strings.Contains(page, `data-selected-attempt open`) {
		t.Fatal("finished retry did not select the new attempt and stop polling")
	}
}
