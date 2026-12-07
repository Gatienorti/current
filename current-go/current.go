// Package current registers a job and workflow dashboard for Laravel Go.
package current

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/schedule"
	"go.laravel.com/web"
	_ "modernc.org/sqlite"
)

type Options struct {
	// HistoryPath names a dedicated SQLite file shared by the web and worker processes.
	HistoryPath string
	// HistoryDriver and HistoryDSN select a dedicated server history database.
	// Leave both empty to use the local SQLite history path.
	HistoryDriver, HistoryDSN string
	// Authorize returns nil to grant access or a response to deny access.
	Authorize func(*web.Request) *web.Response
	// Workflows enables read-only inspection of the configured Laravel workflow store.
	Workflows bool
	// AutomaticQueues opts stock database or Redis connections into capture
	// at the queue boundary. Application-provided drivers take precedence.
	AutomaticQueues    []string
	PayloadEncryption  *PayloadEncryptionOptions
	Supervisor         *SupervisorOptions
	SupervisorRegistry *SupervisorRegistryOptions
	Async              *AsyncOptions
	WaitAlerts         *WaitAlertOptions
	// ArgumentFields lists explicitly approved top-level scalar fields by job name.
	ArgumentFields map[string][]string
	// SourceJobs maps approved Laravel job names to their concrete job types.
	// SourceRoot is the absolute source directory available at runtime.
	SourceJobs map[string]any
	SourceRoot string
	// SilencedJobs names jobs to move from Completed to Silenced for current views.
	SilencedJobs []string
	// SilencedTags matches exact approved tags captured on successful jobs.
	SilencedTags []string
	// JobTags and TagPrefixes opt in to recording approved application tags.
	MonitoredTags bool
	JobTags       map[string][]string
	TagPrefixes   []string
	// Webhooks and Broadcasts enable their respective navigation and recording.
	Webhooks, Broadcasts bool
	// WebhookRoutes maps approved Laravel route names to safe labels.
	WebhookRoutes map[string]string
	// BroadcastEvents allowlists names for automatic queued broadcasts.
	BroadcastEvents               map[string]string
	CaptureBroadcastAuthorization bool
	AutomaticBroadcasts           bool
	BroadcastArgumentFields       map[string][]string
	BroadcastChannelPatterns      []string
	BroadcastExactChannels        bool
	BroadcastAuthorizationRoutes  []string
	// Queues lists any non-default routes to include in the queue dashboard.
	Queues []QueueRoute
	// JobRoutes names application job types explicitly assigned to queues.
	JobRoutes []JobRoute
	// AuthorizeRetry additionally authorizes retries. Leave nil to disable them.
	AuthorizeRetry func(*web.Request) bool
	// RedisRetryQueues explicitly enables dashboard retries on stock v0.2 Redis queues.
	RedisRetryQueues []string
	// Queue controls require both a separate permission and an explicit operator.
	AuthorizeQueueControl func(*web.Request) bool
	// AuthorizeMaintenance permits queue clearing and records removal.
	AuthorizeMaintenance func(*web.Request) bool
	QueueOperator        func(context.Context, QueueAction, QueueRoute) error
}

type Dashboard struct {
	encryption       *payloadEncryption
	db               *historyDB
	options          Options
	outlines         map[string][]sourceCall
	queueDefaults    map[string][]string
	owner            string
	lastWriteWarning atomic.Int64
	scheduled        atomic.Pointer[schedule.Schedule]
}

func Open(options Options) (*Dashboard, error) {
	encryption, err := newPayloadEncryption(options.PayloadEncryption)
	if err != nil {
		return nil, err
	}
	options.PayloadEncryption = nil // Resolved once into private AEAD instances.
	if options.WaitAlerts != nil {
		if err := options.WaitAlerts.validate(); err != nil {
			return nil, err
		}
	}
	if options.SupervisorRegistry != nil {
		if err := options.SupervisorRegistry.validate(options.Supervisor != nil); err != nil {
			return nil, err
		}
	}
	if len(options.SilencedJobs) > 200 {
		return nil, errors.New("current: at most 200 silenced job names are supported")
	}
	for _, name := range options.SilencedJobs {
		if name == "" || clip(name, 200) != name {
			return nil, errors.New("current: invalid silenced job name")
		}
	}
	if len(options.SilencedTags) > 100 {
		return nil, errors.New("current: at most 100 silenced tags are supported")
	}
	for _, tag := range options.SilencedTags {
		if tag == "" || clip(tag, 120) != tag {
			return nil, errors.New("current: invalid silenced tag")
		}
	}
	if options.Async != nil {
		if err := options.Async.validate(); err != nil {
			return nil, err
		}
	}
	if options.Authorize == nil {
		return nil, errors.New("current: dashboard authorization is required")
	}
	if options.HistoryDriver != "" || options.HistoryDSN != "" {
		conn, err := openServerHistory(options.HistoryDriver, options.HistoryDSN)
		if err != nil {
			return nil, err
		}
		return &Dashboard{encryption: encryption, db: conn, options: options, outlines: sourceOutlines(options), queueDefaults: sourceQueueDefaults(options), owner: rand.Text()}, nil
	}
	if strings.TrimSpace(options.HistoryPath) == "" {
		return nil, errors.New("current: history path and dashboard authorization are required")
	}
	path, err := filepath.Abs(options.HistoryPath)
	if err != nil {
		return nil, err
	}
	// Create the dedicated file with owner-only permissions before SQLite opens it.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		if err := f.Close(); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(75)&_pragma=journal_mode(WAL)"}
	conn, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	tx, err := conn.BeginTx(ctx, nil)
	if err == nil {
		defer tx.Rollback()
		if err = initializeHistory(ctx, tx); err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("current: initialize history: %w", err)
	}
	return &Dashboard{encryption: encryption, db: &historyDB{DB: conn, dialect: "sqlite"}, options: options, outlines: sourceOutlines(options), queueDefaults: sourceQueueDefaults(options), owner: rand.Text()}, nil
}

func (d *Dashboard) Close() error { return d.db.Close() }

// Schedule validation reports a boot error after Laravel Go has built its
// effective queue registry. The placeholder command can never run.
func rejectEncryptionStartup(s *schedule.Schedule, err error) {
	s.Command("current:invalid-encryption-configuration").Name(err.Error())
}

// Boot starts Laravel with Current installed. Encrypted queues require Boot
// so application overrides are checked before services can use the queue.
func (d *Dashboard) Boot(options laravel.Options) (*laravel.App, error) {
	packages := make([]laravel.Package, 0, len(options.Packages)+1)
	for _, pkg := range options.Packages {
		if dashboard, ok := pkg.(*Dashboard); !ok || dashboard != d {
			packages = append(packages, pkg)
		}
	}
	if d.encryption == nil {
		options.Packages = append(packages, d)
		return laravel.New(options)
	}
	for _, name := range d.encryption.connections {
		if _, overridden := options.QueueConnections[name]; overridden {
			return nil, fmt.Errorf("current: encrypted queue connection %q was overridden; remove its application queue driver", name)
		}
	}
	registered := &encryptedRegistration{dashboard: d}
	options.Packages = append(packages, registered)
	registerApp := options.Register
	options.Register = func(r *laravel.Registrar) error {
		if registerApp != nil {
			if err := registerApp(r); err != nil {
				return err
			}
		}
		// Finalize the reserved bindings after the application's registrar runs.
		// Laravel builds its queue before invoking application service factories.
		for _, driver := range registered.drivers {
			if driver.encryption != nil {
				r.QueueConnection(driver.name, queue.Connection{Driver: driver, Queue: driver.config.Queue})
			}
		}
		return nil
	}
	return laravel.New(options)
}

type encryptedRegistration struct {
	dashboard *Dashboard
	drivers   []*automaticDriver
}

func (r *encryptedRegistration) Register(app *laravel.Registrar) error {
	return r.dashboard.register(app, &r.drivers)
}

func (d *Dashboard) Register(app *laravel.Registrar) error {
	if d.encryption != nil {
		return errors.New("current: use Dashboard.Boot to start Laravel with encrypted queue connections")
	}
	return d.register(app, nil)
}

func (d *Dashboard) register(app *laravel.Registrar, registered *[]*automaticDriver) error {
	drivers, err := d.registerAutomaticQueues(app)
	if err != nil {
		return err
	}
	if registered != nil {
		*registered = drivers
	}
	app.Listeners(laravel.Listen(d.failed), laravel.Listen(d.processed))
	if len(d.options.WebhookRoutes) > 0 || d.options.CaptureBroadcastAuthorization || len(d.options.BroadcastAuthorizationRoutes) > 0 {
		app.Middleware(func(m *laravel.Middleware) {
			observe := d.observeNamedRoutes()
			if d.options.CaptureBroadcastAuthorization || len(d.options.BroadcastAuthorizationRoutes) > 0 {
				m.Web = append([]web.Middleware{observe}, m.Web...)
				m.API = append([]web.Middleware{observe}, m.API...)
			} else {
				m.Web = append(m.Web, observe)
				m.API = append(m.API, observe)
			}
		})
	}
	app.Commands(&pruneCommand{dashboard: d}, &resetMetricsCommand{dashboard: d}, &forgetCommand{dashboard: d})
	if d.options.WaitAlerts != nil {
		app.Commands(&checkWaitCommand{d: d})
	}
	if d.options.Async != nil {
		app.Commands(&collectCommand{dashboard: d})
	}
	if d.options.Supervisor != nil {
		app.Commands(&superviseCommand{dashboard: d}, &supervisorStatusCommand{options: d.options.Supervisor}, &supervisorControlCommand{options: d.options.Supervisor}, &purgeSupervisorCommand{options: d.options.Supervisor}, &listenCommand{options: d.options.Supervisor})
	}
	app.Ticks(laravel.Tick{Name: "current.worker-heartbeat", Every: 10 * time.Second, Jitter: time.Second,
		Immediately: true, When: laravel.Host.IsWorker, Run: d.workerHeartbeat})
	app.Schedule(func(ctx context.Context, s *schedule.Schedule) {
		for _, driver := range drivers {
			driver.connect(ctx)
			if driver.encryption != nil && driver.err != nil {
				rejectEncryptionStartup(s, driver.err)
				return
			}
		}
		s.Command("current:prune").Name("Prune Current history").Daily().WithoutOverlapping()
		if d.options.WaitAlerts != nil {
			s.Command("current:check-waits").Name("Check Current queue wait").EveryMinute().WithoutOverlapping()
		}
		d.scheduled.Store(s)
	})
	app.Web(func(router *routing.Router, _ *config.Config) {
		router.Get("/current", d.authorize(d.jobs))
		router.Get("/current/monitoring", d.authorize(d.jobs))
		if d.options.MonitoredTags {
			router.Get("/current/monitoring/tags", d.authorize(d.monitoredPage))
			if d.options.AuthorizeQueueControl != nil {
				router.Post("/current/monitoring/tags", d.authorize(d.monitoredControl))
			}
		}
		router.Get("/current/jobs/recent", d.authorize(d.jobs))
		router.Get("/current/jobs/completed", d.authorize(d.jobs))
		router.Get("/current/jobs/failed", d.authorize(d.jobs))
		router.Get("/current/jobs/silenced", d.authorize(d.jobs))
		router.Get("/current/dashboard", d.authorize(d.dashboard))
		if d.options.Async != nil {
			router.Get("/current/telemetry", d.authorize(d.telemetryPage))
		}
		router.Get("/current/queues", d.authorize(d.queueArchitecture))
		if d.options.AuthorizeQueueControl != nil && d.options.QueueOperator != nil {
			router.Post("/current/queues/control", d.authorize(d.queueControl))
		}
		router.Get("/current/processing", d.authorize(d.processing))
		router.Get("/current/pending", d.authorize(d.pending))
		router.Get("/current/schedule", d.authorize(d.schedulePage))
		if d.options.Supervisor != nil || d.options.SupervisorRegistry != nil {
			router.Get("/current/supervisors", d.authorize(d.supervisorPage))
			if d.options.AuthorizeQueueControl != nil {
				router.Post("/current/supervisors/control", d.authorize(d.supervisorControl))
			}
		}
		router.Get("/current/metrics", d.authorize(d.metrics))
		router.Get("/current/batches", d.authorize(d.batches))
		router.Get("/current/batches/{id}", d.authorize(d.batch))
		if d.options.AuthorizeQueueControl != nil {
			router.Post("/current/batches/{id}/cancel", d.authorize(d.cancelBatch))
		}
		router.Get("/current/jobs/{id}", d.authorize(d.job))
		if d.options.AuthorizeMaintenance != nil {
			router.Get("/current/maintenance", d.authorize(d.maintenancePage))
			router.Post("/current/maintenance", d.authorize(d.maintain))
			router.Post("/current/jobs/{id}/forget", d.authorize(d.forgetFailure))
		}
		router.Get("/current/style.css", d.authorize(d.css))
		router.Get("/current/refresh.js", d.authorize(d.refreshJS))
		if d.options.Webhooks {
			router.Get("/current/webhooks", d.authorize(d.webhooks))
			router.Get("/current/webhooks/dashboard", d.authorize(d.webhookDashboard))
			router.Get("/current/webhooks/{id}", d.authorize(d.webhookDetail))
		}
		if d.options.Broadcasts {
			router.Get("/current/broadcasts", d.authorize(d.broadcasts))
			router.Get("/current/broadcasts/dashboard", d.authorize(d.broadcastDashboard))
			router.Get("/current/broadcasts/{id}", d.authorize(d.broadcastDetail))
		}
		if d.options.AuthorizeRetry != nil {
			router.Post("/current/jobs/{id}/retry", d.authorize(d.retry))
			router.Post("/current/batches/{id}/retry", d.authorize(d.retryBatch))
			router.Post("/current/batches/{id}/pass", d.authorize(d.retryBatchPass))
		}
		if d.options.Workflows {
			router.Get("/current/workflows", d.authorize(d.workflows))
			router.Get("/current/workflows/{id}", d.authorize(d.workflow))
		}
	})
	return nil
}

func (d *Dashboard) authorize(next web.Handler) web.Handler {
	return func(r *web.Request) *web.Response {
		if denial := d.options.Authorize(r); denial != nil {
			return denial.WithHeader("Cache-Control", "no-store")
		}
		return next(r).WithHeader("Cache-Control", "no-store").
			WithHeader("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; style-src 'self'; form-action 'self'; frame-ancestors 'none'").
			WithHeader("X-Content-Type-Options", "nosniff")
	}
}

// Observe binds optional instrumentation to a Laravel job's context. Supply
// only fields safe to persist. No job payload or arbitrary object is inspected.
func (d *Dashboard) Observe(ctx context.Context, args, metadata map[string]string) context.Context {
	return d.observe(ctx, args, metadata, "", nil)
}

// ObserveWithSettings records supplied job settings in the same write as the
// attempt start. Pass the same options the job returns from JobOptions.
func (d *Dashboard) ObserveWithSettings(ctx context.Context, args, metadata map[string]string, opts queue.Options) context.Context {
	return d.observe(ctx, args, metadata, snapshotSettings(opts), nil)
}

// ObserveTagged records approved tags alongside the attempt's job settings.
func (d *Dashboard) ObserveTagged(ctx context.Context, args, metadata map[string]string, opts queue.Options, tags []string) context.Context {
	return d.observe(ctx, args, metadata, snapshotSettings(opts), tags)
}

func (d *Dashboard) observe(ctx context.Context, args, metadata map[string]string, settings string, tags []string) context.Context {
	a := queue.AttemptOf(ctx)
	if a.ID() == "" {
		return ctx
	}
	if capture, ok := ctx.Value(dashboardKey{}).(stepContext); ok && capture.dashboard == d {
		return ctx
	}
	token := rand.Text()
	ctx = context.WithValue(ctx, dashboardKey{}, stepContext{dashboard: d, token: token})
	d.submit(ctx, observation{Kind: "start", Owner: d.owner, JobID: string(a.ID()), Attempt: a.Number(), At: time.Now().UnixMilli(),
		Args: snapshot(args), Metadata: snapshot(metadata), Token: token, Name: clip(a.Name(), 200), Connection: clip(a.Connection(), 100),
		Queue: clip(a.Queue(), 100), Settings: settings, Tags: d.tags(a.Name(), tags)})
	return ctx
}

type dashboardKey struct{}

type stepContext struct {
	dashboard *Dashboard
	token     string
}

// Step records an explicitly named block, preserving its return value and any panic.
// The name should be a static label. The source location is the instrumentation call.
func Step(ctx context.Context, name string, run func(context.Context) error) (err error) {
	capture, ok := ctx.Value(dashboardKey{}).(stepContext)
	if !ok {
		return run(ctx)
	}
	d := capture.dashboard
	a := queue.AttemptOf(ctx)
	started := time.Now()
	_, file, line, _ := runtime.Caller(1)
	returned := false
	defer func() {
		outcome := "interrupted"
		if returned {
			outcome = "completed"
			if err != nil {
				outcome = "returned error"
			}
		}
		d.submit(ctx, observation{Kind: "step", Owner: d.owner, JobID: string(a.ID()), Attempt: a.Number(), At: started.UnixMilli(),
			Name: clip(name, 100), Outcome: outcome, Duration: time.Since(started).Milliseconds(),
			Source: fmt.Sprintf("%s:%d", filepath.Base(file), line), Token: capture.token})
	}()
	err = run(ctx)
	returned = true
	return err
}

func (d *Dashboard) record(ctx context.Context, write func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Millisecond)
	defer cancel()
	if err := write(ctx); err != nil {
		// SQL errors can contain connection details. Report the type only.
		last := d.lastWriteWarning.Load()
		now := time.Now().Unix()
		if now-last >= 5 && d.lastWriteWarning.CompareAndSwap(last, now) {
			slog.WarnContext(ctx, "current: observation not saved", "error_type", fmt.Sprintf("%T", err))
		}
	}
}
