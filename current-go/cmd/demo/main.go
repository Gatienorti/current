// Command demo runs an isolated Laravel Go application with synthetic jobs.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	current "github.com/Gatienorti/current/current-go"
	laravel "go.laravel.com"
	"go.laravel.com/broadcast"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/workflow"
)

const approval = workflow.Token[string]("current-demo-approval")

type payment struct {
	Order   string
	Decline bool
	Slow    bool
}

var demo *current.Dashboard

func (payment) JobName() string           { return "Process payment" }
func (payment) JobOptions() queue.Options { return queue.Options{Tries: 2} }

func (p payment) Handle(ctx context.Context) error {
	ctx = demo.ObserveWithSettings(ctx, map[string]string{"order": p.Order}, map[string]string{"environment": "local demo"}, p.JobOptions())
	if err := current.Step(ctx, "Validate order", func(context.Context) error { return nil }); err != nil {
		return err
	}
	err := current.Step(ctx, "Charge payment", func(ctx context.Context) error {
		if p.Slow {
			select {
			case <-time.After(20 * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if p.Decline {
			return errors.New("synthetic card decline")
		}
		return nil
	})
	return current.TraceError(ctx, err)
}

type onboarding struct{}

func (onboarding) Handle(run *workflow.Run) error {
	if err := run.Do("Prepare welcome packet", func(context.Context) error { return nil }); err != nil {
		return err
	}
	if _, err := run.WaitFor(approval); err != nil {
		return err
	}
	return run.Do("Send welcome message", func(context.Context) error { return nil })
}

type sampleCommand struct{ name string }

func (c *sampleCommand) Name() string        { return "demo:" + c.name }
func (c *sampleCommand) Description() string { return "Run the synthetic Current demo" }

func (c *sampleCommand) Run(ctx context.Context, output *console.Console) error {
	if c.name == "queued-broadcast" {
		return broadcast.Send(ctx, broadcast.Public("orders"), "demo.order.updated", struct{}{})
	}
	if c.name == "activity" {
		endpoint := &url.URL{Scheme: "http", Host: "localhost:8101", Path: "/demo/webhook"}
		req, err := http.NewRequestWithContext(current.LinkActivity(ctx, "", "demo-payment-event"), http.MethodPost, endpoint.String(), nil)
		if err != nil {
			return err
		}
		req.SetBasicAuth("demo", os.Getenv("CURRENT_DEMO_PASSWORD"))
		client := &http.Client{Transport: demo.WebhookTransport(nil, endpoint, "Demo fulfillment"), Timeout: 3 * time.Second}
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode != http.StatusAccepted {
			return fmt.Errorf("demo receipt returned %d", res.StatusCode)
		}
		return demo.Broadcast(ctx, "Demo order update", func(ctx context.Context) error {
			return broadcast.SendNow(ctx, broadcast.Public("orders"), "demo.order.updated", struct{}{})
		})
	}
	if c.name == "slow" {
		id, err := queue.Dispatch(ctx, payment{Order: "demo-slow", Slow: true})
		output.Linef("Job: %s", id)
		return err
	}
	if c.name == "failed-batch" {
		id, err := queue.NewBatch(payment{Order: "batch-1", Decline: true}, payment{Order: "batch-2", Decline: true}).
			Name("Demo failed payments").AllowFailures().Dispatch(ctx)
		output.Linef("Batch: %s", id)
		return err
	}
	if c.name == "batch" {
		id, err := queue.NewBatch(payment{Order: "batch-1"}, payment{Order: "batch-2"}).Name("Demo payments").Dispatch(ctx)
		output.Linef("Batch: %s", id)
		return err
	}
	if c.name == "resume" {
		outcome, err := workflow.Resume(ctx, approval, "approved")
		if err == nil {
			output.Linef("Resume: %v", outcome)
		}
		return err
	}
	for _, job := range []payment{{Order: "demo-1001"}, {Order: "demo-1002", Decline: true}} {
		id, err := queue.Dispatch(ctx, job)
		if err != nil {
			return err
		}
		output.Linef("Job: %s", id)
	}
	id, err := workflow.Start(ctx, onboarding{})
	if err == nil {
		output.Linef("Workflow: %s", id)
	}
	return err
}

func main() {
	password := os.Getenv("CURRENT_DEMO_PASSWORD")
	state := os.Getenv("CURRENT_DEMO_STATE")
	if len(password) < 12 || state == "" {
		fmt.Fprintln(os.Stderr, "Set CURRENT_DEMO_PASSWORD (at least 12 characters) and CURRENT_DEMO_STATE (a dedicated directory).")
		os.Exit(2)
	}
	var err error
	state, err = filepath.Abs(state)
	if err != nil {
		panic(err)
	}
	if err := os.MkdirAll(state, 0700); err != nil {
		panic(err)
	}
	var app *laravel.App
	expected := sha256.Sum256([]byte(password))
	authorize := func(r *web.Request) *web.Response {
		user, pw, ok := r.BasicAuth()
		provided := sha256.Sum256([]byte(pw))
		if ok && user == "demo" && subtle.ConstantTimeCompare(provided[:], expected[:]) == 1 {
			return nil
		}
		return web.Text("Authentication required").WithStatus(http.StatusUnauthorized).
			WithHeader("WWW-Authenticate", `Basic realm="Current demo"`)
	}
	driver := os.Getenv("CURRENT_DEMO_QUEUE_DRIVER")
	if driver == "" {
		driver = "database"
	}
	opts := current.Options{
		HistoryPath: filepath.Join(state, "history.sqlite"), HistoryDriver: os.Getenv("CURRENT_DEMO_SQL_HISTORY_DRIVER"),
		HistoryDSN: os.Getenv("CURRENT_DEMO_SQL_HISTORY_DSN"), Workflows: true, Webhooks: true, Broadcasts: true,
		BroadcastEvents: map[string]string{"demo.order.updated": "Demo order update queued"},
		AutomaticQueues: []string{driver}, ArgumentFields: map[string][]string{"Process payment": {"Order"}},
		MonitoredTags: true, RedisRetryQueues: []string{"redis"},
		TagPrefixes: []string{"demo:"}, JobTags: map[string][]string{"Process payment": {"demo:payment"}},
		JobRoutes:             []current.JobRoute{{QueueRoute: current.QueueRoute{Connection: driver, Queue: "default"}, Jobs: []string{"Process payment"}}},
		AuthorizeRetry:        func(*web.Request) bool { return true }, // The demo has a single operator.
		Authorize:             authorize,
		AuthorizeQueueControl: func(*web.Request) bool { return true }, // Demo has one operator.
		QueueOperator: func(ctx context.Context, action current.QueueAction, route current.QueueRoute) error {
			return current.LaravelQueueOperator(app)(ctx, action, route)
		},
	}
	if target := os.Getenv("CURRENT_DEMO_WAIT_LOG"); target != "" {
		opts.WaitAlerts = &current.WaitAlertOptions{
			Thresholds: map[current.QueueRoute]time.Duration{{Connection: driver, Queue: "default"}: time.Second},
			Cooldown:   time.Minute,
			Notify: func(_ context.Context, alert current.QueueWaitAlert) error {
				f, err := os.OpenFile(target, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = fmt.Fprintf(f, "%s %d\n", alert.Route.Queue, alert.Pending)
				return err
			},
		}
	}
	if os.Getenv("CURRENT_DEMO_MAINTENANCE") == "1" {
		opts.AuthorizeMaintenance = func(*web.Request) bool { return true }
	}
	if namespace := os.Getenv("CURRENT_DEMO_FLEET"); namespace != "" {
		opts.SupervisorRegistry = &current.SupervisorRegistryOptions{
			Namespace: namespace, Host: os.Getenv("CURRENT_DEMO_HOST"),
			RedisConnection: "default", RemoteControl: true,
		}
	}
	if root := os.Getenv("CURRENT_DEMO_SOURCE_ROOT"); root != "" {
		opts.SourceRoot = root
		opts.SourceJobs = map[string]any{"Process payment": payment{}}
	}
	if os.Getenv("CURRENT_DEMO_ASYNC_REDIS") != "" {
		opts.Async = &current.AsyncOptions{RedisConnection: "default", Namespace: "current-demo", MaxPending: 2000}
	}
	if binary := os.Getenv("CURRENT_DEMO_SUPERVISOR"); binary != "" {
		opts.Supervisor = &current.SupervisorOptions{Binary: binary, StateDirectory: filepath.Join(state, "supervisor"),
			Instance: "current-demo", GraceSeconds: 5, Pools: []current.SupervisorPool{{Name: "default", Connection: driver, Queues: []string{"default"}, Min: 1, Max: 3, JobsPerWorker: 2}}}
		if os.Getenv("CURRENT_DEMO_SCALE_BY_TIME") == "1" {
			opts.Supervisor.Pools[0].JobsPerWorker = 0
			opts.Supervisor.Pools[0].TargetClearTime = 2 * time.Second
		}
	}
	demo, err = current.Open(opts)
	if err != nil {
		panic(err)
	}
	defer demo.Close()
	cfg := config.Default()
	cfg.App.Name = "Current demo"
	cfg.App.URL = "http://localhost:8101"
	key := sha256.Sum256([]byte("current-demo:" + password))
	cfg.App.Key = "base64:" + base64.StdEncoding.EncodeToString(key[:])
	cfg.Database.URL = "sqlite:" + filepath.Join(state, "application.sqlite")
	cfg.Queue.Default = driver
	if value := os.Getenv("CURRENT_DEMO_REDIS_URL"); value != "" {
		conn := cfg.Redis.Connections["default"]
		conn.URL = value
		cfg.Redis.Connections["default"] = conn
	}
	cfg.Workflow.Store = "database"
	cfg.Cache.Store = "database"
	cfg.Server.Host, cfg.Server.Port = "127.0.0.1", 8101
	app, err = laravel.New(laravel.Options{
		Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Packages: []laravel.Package{demo},
		Migrations: []db.Migration{
			{Name: "001_jobs", Run: queue.CreateTables},
			{Name: "002_workflows", Run: workflow.CreateTables},
			{Name: "003_cache", Run: cache.CreateTables},
		},
		Jobs: []any{payment{}}, Workflows: []any{onboarding{}},
		Routes: laravel.Routes{Bare: func(router *routing.Router, _ *config.Config) {
			auth := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
				if denial := authorize(r); denial != nil {
					return denial
				}
				return next(r)
			})
			router.Post("/demo/webhook", func(r *web.Request) *web.Response {
				current.LinkWebhook(r, "", "demo-payment-event")
				return web.Text("Accepted").WithStatus(http.StatusAccepted)
			}).Middleware(auth, demo.IncomingWebhook("Demo payment provider"))
		}},
		Commands: []laravel.Command{&sampleCommand{name: "seed"}, &sampleCommand{name: "resume"}, &sampleCommand{name: "slow"}, &sampleCommand{name: "batch"}, &sampleCommand{name: "failed-batch"}, &sampleCommand{name: "activity"}, &sampleCommand{name: "queued-broadcast"}},
	})
	if err == nil {
		err = app.Run(context.Background())
		_ = app.Close()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
