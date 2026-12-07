# Current for Laravel Go

Current adds a protected `/current` dashboard to a Laravel Go app. The dashboard, event listeners, CLI command, and history drivers compile into the application's Go binary. The Laravel Go edition is standalone and targets Laravel Go v0.2.0 and Go 1.27. It uses Laravel Go’s queues and failed-job storage and can optionally manage Go workers with the Current supervisor.

## Run the local demo

From this directory, build and run a standalone Laravel Go app with synthetic data:

```sh
export CURRENT_DEMO_STATE="$(mktemp -d)"
export CURRENT_DEMO_PASSWORD='choose-a-local-demo-password'
go build -o "$CURRENT_DEMO_STATE/demo" ./cmd/demo
"$CURRENT_DEMO_STATE/demo" migrate --force
"$CURRENT_DEMO_STATE/demo" demo:seed
"$CURRENT_DEMO_STATE/demo" queue:work --stop-when-empty
"$CURRENT_DEMO_STATE/demo" serve
```

Open [Current](http://localhost:8101/current) and sign in as `demo` with the password you chose. The Monitoring page shows one successful payment and one that retries and fails. Open the failed job to see both attempts and the recorded steps. Click **Retry job**, then run the worker again. The investigation follows the retry as the worker records its attempt and execution steps. The Workflows page shows an onboarding run waiting for approval.

With the server still running, use a second terminal with the same demo environment variables to resume and process the workflow:

```sh
"$CURRENT_DEMO_STATE/demo" demo:resume
"$CURRENT_DEMO_STATE/demo" queue:work --stop-when-empty
```

Refresh the workflow page to see the completed journal. Use a fresh temporary directory for a clean demo. Run `demo:batch` to enqueue a sample batch, or `demo:slow` to enqueue a job that stays visible under Processing while the worker runs it. Run `demo:activity` while the server is running on port 8101 to record synthetic webhooks and a broadcast submission.

## Find jobs

Monitoring combines text search with exact job name, ID, queue, connection and tag, plus outcome, exception type and either a relative window or custom UTC bounds. Enter multiple queues separated by commas or pass repeated queue parameters. Each queue filter can be removed individually. Recent, Completed, Silenced and Failed have their own views. `SilencedJobs` moves successful jobs with those configured names from Completed to Silenced. `SilencedTags` applies the same rule to exact approved tags already captured on the job. Failed attempts remain visible under Failed. Results show the latest retained observation for each job on each queue connection. A successful retry therefore removes that job from the Failed filter. Open the job to inspect its earlier attempts.

**Older jobs** keeps the filters and the original view while you page. Select **Latest jobs** or apply the filters again to include new observations. Normal retention still applies while browsing.

## Queue operations and investigation

Dashboard shows the broker's ready, delayed, and reserved counts for configured or observed queue routes. Set `Options.Queues` to include additional routes. Worker entries come from Laravel's worker ticks. A heartbeat gives evidence of a recent process, with a 35-second freshness window. It does not report concurrent job slots. Queues groups routes by local or reported supervisor and pool, including configured worker ranges, targets and shared caps. Broker counts and reporting workers appear alongside job routing. Estimated clear time uses current ready jobs, recent successful runtimes, and dedicated reporting processes when available. It does not model concurrent slots, shared workers, or future traffic.

Set `Options.JobRoutes` to declare assignments for jobs with no history. When `SourceJobs` and `SourceRoot` are configured, Current can also show a literal queue from a job’s `JobOptions` on the default connection. Dispatch-level overrides and dynamic options remain application-defined.

Pending lists captured enqueues with no later reservation or settlement. Broker totals are on the Dashboard. Processing lists reservation observations and explicit starts from `Observe` or `ObserveWithSettings`. A missing finish leaves the attempt open. Metrics groups retained attempts by job or queue. Batches and Schedule read Laravel's registered records directly. Name scheduled tasks explicitly to show their names without exposing shell commands or arguments.

The dashboard, Processing, and Metrics refresh every five seconds by default. Use the interval control to slow or pause updates. Job details have an execution map with pan, zoom and step navigation, a collapsible attempt timeline with compressed and actual-time views, plus a copyable failure prompt assembled locally. Failed jobs can show Laravel Go panic stack locations. For returned errors, use `current.TraceError(ctx, err)` with an observed job context to save filename and line information while returning the original error. To include job settings, pass the effective `queue.Options` from your job to `ObserveWithSettings`. Empty settings remain unavailable. Add only application-approved fields to Args and Metadata.

## Embed it in an app

Use a pinned module version in your Laravel Go application once the beta tag is published:

```sh
go get github.com/Gatienorti/current/current-go@v0.1.0-beta.1
```

For local development before the tag is available, use a checkout:

```sh
go mod edit -replace github.com/Gatienorti/current/current-go=/absolute/path/to/current/current-go
```

Open the dashboard before starting Laravel, register it in `laravel.Options.Packages`, and call `go mod tidy` after adding the import.

```go
import (
    current "github.com/Gatienorti/current/current-go"
)

// authorizeCurrent checks your application's signed-in operator permission.
// It returns nil only for an authorized operator and a denial response otherwise.
dashboard, err := current.Open(current.Options{
    HistoryPath: "/var/lib/myapp/current/history.sqlite",
    Authorize:   authorizeCurrent,
    Workflows:   true,
    AutomaticQueues: []string{"database"},
})
if err != nil {
    return err
}
defer dashboard.Close()
// Include dashboard in the options already used to boot your app.
options.Packages = append(options.Packages, dashboard)
```

Create the history directory outside the web root and restrict it to the app user. The web and worker processes each open the same local history file. For an app with unencrypted queues, you can choose to start without Current if its history file cannot open. Keep Current required at startup on producers and workers that use encrypted queues. After a successful startup, recording failures are isolated from job execution. PostgreSQL can be selected with `HistoryDriver: "postgres"` and MySQL or MariaDB with `HistoryDriver: "mysql"`. Supply a `HistoryDSN` for a dedicated history database. Current creates its own tables and indexes there.

Set `Options.Workflows` to enable the Workflows page, which reads Laravel's configured workflow store. Give dashboard users access only if they may view all job and workflow names for this application.

Automatic queue observation supports Laravel Go’s stock database and Redis connections. Select their configured names in `AutomaticQueues`. Set `ArgumentFields` to a map from Laravel job name to approved scalar JSON field names. To opt in to tags, set `TagPrefixes` and either `JobTags` or pass tags at runtime through `ObserveTagged`. Settled attempts appear after Laravel’s worker emits its processed event. For named steps and optional context, call `dashboard.Observe(ctx, args, metadata)` once from the job's `Handle` method, then pass the returned context to `current.Step`. Use static step labels and explicitly approved string fields. Current omits raw job payloads, raw error messages, workflow wait tokens and workflow input/output. Common secret key names are redacted before persistence. The marker on a recorded step identifies the instrumentation call site. You can also set `SourceRoot` to an absolute application source directory and `SourceJobs` to a map from job names to concrete registered job values. With source available to the binary, Current shows call names and line numbers from each approved `Handle` method separately from observed steps.

Current registers `current:prune` with Laravel's daily schedule. Run your app's scheduler, or invoke the command directly, to remove expired history. The default is seven days. Monitored tags can extend retention for matching attempts. Use a shared scheduler cache when running more than one scheduler process. Laravel retains control of workflow data and its retention. Synchronous worker-event recording uses bounded best-effort writes. Attempts without a final worker event are not displayed as completed attempts.

### Retry permission and storage

A successful dashboard retry opens a live watch for up to ten minutes. It shows the next observed reservation or start, displays steps as Current records them, and selects the finished attempt. Released or automatically retried attempts remain part of the timeline. Historical or uninstrumented attempts have only their captured evidence.

The dashboard defaults to read-only. Set `Options.AuthorizeRetry` to a second operator permission callback to enable the Retry button. Keep Laravel's web session and CSRF middleware on the route. Current additionally validates the form token and checks that it still refers to the same failed record.

For Laravel's stock database queue, pending and failed jobs must share a SQL writer. Current requeues the job and removes its failed record in the same transaction. Atomic batch retry also requires the batch tables on that writer. The atomic retry option supports up to 100 failed members. The paged retry option supports larger batches and lets you retry selected members. It processes 50 failure generations per request and offers a signed continuation when more work remains.

For the Laravel Go v0.2 stock Redis driver, set `RedisRetryQueues` to the configured queue connection names you want Current to retry. This opts into the v0.2 Redis key layout. The enqueue and a receipt share the broker hash slot. Current uses the receipt to resume cleanup of the exact failed record if SQL is unavailable or the original response is lost. Keep the queue and receipt keys on a durable Redis service with eviction disabled. Use the dashboard for this retry path and avoid racing it with Laravel's retry CLI. Redis batch retry applies the same receipt per member. The page can resume remaining members after a partial failure.

### Monitored tags

Enable `MonitoredTags` and configure `TagPrefixes` to admit the tags your application can record. Monitored Tags is accessible from Monitoring. An authorized queue operator can watch an approved tag for 7 to 30 days and inspect all retained attempts or failures only. Watching starts with newly settled observations. Unwatching stops future extended retention and existing records expire according to the policy that captured them. When several watches match, an attempt remains available through the latest applicable expiry. Run the same monitored-tag setting in the workers and the collector when using async telemetry.

### Maintenance and wait alerts

Set `AuthorizeMaintenance` explicitly to let authorized operators clear a declared stock database or Redis queue, forget an individual failed job, or prune Laravel's failed and batch records by age. Clear waiting jobs removes ready and delayed records while preserving active reservations. On Redis, an interrupted clear can resume the original snapshot without deleting later dispatches. On SQL Current records the original snapshot in a small outbox on the queue writer in the same transaction as the deletion. The first SQL clear creates the `current_queue_clear_receipts` and `current_queue_clear_selection` tables if absent. The writer needs permission to create the tables once and read/write them afterward. Use **Resume SQL clear** to reconcile Current’s Pending view after a history outage. Resuming or replaying the original operation leaves later enqueues in place. Receipts are retained for eight days through scheduled pruning.

Use **Forget Current history** on a failed job, or run `current:forget --history-only --confirm JOB_ID`, to remove captured attempts and steps while keeping the job in Laravel Go’s failed store. Use `current:forget --failed-id --confirm JOB_ID` to remove just that executable failed record.

Bulk cleanup starts with `current:forget --all --confirm`. It processes saved history and Laravel Go failed-store snapshots in chunks of up to 50 records per pass. Use `--history-only` to scope a new bulk operation to Current history. Use `--max-chunks=1` to limit a run, then `current:forget --all --resume=OPERATION --confirm` to continue within 24 hours. The command reports unfinished histories it skips. Failed-store rows from the current timestamp second are excluded. Laravel Go failed payload removal and Current history removal commit in separate stores. Quiesce independent retry and failed-record commands before running bulk cleanup.

Set `WaitAlerts` with per-route thresholds, a cooldown and a notification callback. Current samples the oldest pending job through Laravel's queue driver and registers `current:check-waits` on the scheduler. The configured Current history store shares the cooldown across scheduler processes. An alert means the observed oldest pending age exceeded the threshold at the time of sampling.

### Pause and continue

To enable queue controls, supply `Options.AuthorizeQueueControl` in addition to dashboard access and set `Options.QueueOperator`. The supplied `LaravelQueueOperator(app)` helper invokes Laravel's built-in pause and continue commands. The app must be fully initialized before these controls run. See the demo for wiring that initializes the app after registering Current. Only declared queue routes are eligible. Use a cache shared with the worker processes. Laravel's in-memory and discard stores cannot propagate the signal and are rejected.

### Async telemetry and Linux worker pools

Set `Async: &current.AsyncOptions{RedisConnection: "telemetry", Namespace: "myapp"}` to write job observations through Redis 7 or later. Run the host application's `current:collect` command as a long-running service, with one active collector per namespace. It writes to the configured history store and acknowledges Redis after the SQL commit. Use a dedicated namespace for each application and environment. The Telemetry page shows collector ownership and buffer counts. Job execution continues if the buffer is full or unavailable. Webhook and broadcast observations use the configured history store directly.

To use Current’s native supervisor on Linux, supply `SupervisorOptions` with the absolute path of the Current supervisor binary, a private absolute state directory, an instance name and pool configurations. See the demo for a bounded pool. Run `current:supervise` from the application directory. The supervisor launches the same application's Laravel Go workers. `JobsPerWorker` enables queue-size scaling within the configured worker range. `TargetClearTime` uses recent successful-job durations to estimate worker demand. Set both to use queue-size scaling when there is insufficient runtime history. Single-queue pools can share a worker cap by declaring the same `Group` and `GroupLimit`. Use `MaxJobs`, `MaxSeconds`, and `SleepSeconds` to set Laravel Go's native worker lifecycle flags. Authorized queue operators can pause, resume or restart a pool or stop an instance.

Add `SupervisorRegistryOptions` through `Options.SupervisorRegistry` to see multiple Linux hosts from one dashboard. Use the same private Redis connection and namespace across the application and give each supervisor host a distinct, stable `Host` ID. A dashboard-only process can leave `Host` empty and omit its local `Supervisor` configuration. The registry marks missing heartbeats stale. To send pause, resume, restart or stop from another host, enable `RemoteControl` on both ends and grant the operator the normal queue-control permission. Stopping requires typing the exact instance name. Commands target one generation of one instance, and the dashboard reports an uncertain result if acknowledgment times out.

### Webhooks and broadcasts

Set `Options.Webhooks` or `Options.Broadcasts` to show those workspaces. Each workspace has a dashboard, history, filters and observation details. For incoming webhooks, set `WebhookRoutes` to the names and safe labels of selected Laravel Web or API routes, or use the explicit middleware below. For queued broadcasts on watched queue connections, map approved event names to safe labels in `BroadcastEvents`. `CaptureBroadcastAuthorization` observes failed responses from the default authorization route where Laravel applies the Web or API middleware. For custom routes or direct publish calls, use the explicit hooks.

- `dashboard.IncomingWebhook(label)` wraps an approved Laravel route. Call `current.LinkWebhook` after signature validation to associate a dispatched job and a verified, account-scoped delivery group.
- `dashboard.WebhookTransport(transport, endpoint, label)` wraps outgoing HTTP calls to the specified scheme, host and path. Use `current.LinkActivity` on the request context if the application has a stable retry identity or related job. Current stores the label, status, transport outcome and timing. It omits query strings, headers and bodies.
- `dashboard.Broadcast(ctx, label, send)` records the result of an explicit submission or publish callback. A successful return establishes acceptance at the wrapped boundary. Add `dashboard.BroadcastAuthorization()` to an approved authorization route to record error responses. Raw payloads, channel names and client delivery evidence are outside these hooks.

Use static safe labels. Only opted-in calls are observed. Job detail links to related activity when a job association was supplied or available in its instrumentation context.

Laravel Go’s database and Redis queue drivers have been exercised with concurrent workers, releases, timeouts, worker loss, and history lock contention. Redis retries can use the opted-in dashboard path or Laravel’s CLI. The Supervisors page reflects the configured local instance and any peers reporting to the private registry. Workflow journal entries appear in recorded order.

### Encrypt queued job payloads

Configure `Options.PayloadEncryption` on every producer, retry command, and worker for the selected stock database or Redis connections. Start Laravel with `dashboard.Boot(options)` instead of manually registering the dashboard in `options.Packages`. This lets Current validate queue ownership before application services can dispatch. Load the keys from your application’s secret store and use distinct named 32-byte random keys.

```go
opts.PayloadEncryption = &current.PayloadEncryptionOptions{
    Connections: []string{"redis"},
    ActiveKey:   "2026-12",
    Keys:        map[string][]byte{"2026-12": queueKey},
}
```

Current encrypts the serialized Go envelope with AES-256-GCM, including job arguments, carried context and any chain stored in the envelope. Job ID, registered job name and dispatch time remain visible for operations. Workers authenticate the connection, queue and job identity before opening the payload. Keep the normal Laravel Go connection configuration and use Current’s registered driver for an encrypted connection. Boot rejects entries for encrypted connections in Laravel’s `Options.QueueConnections`. Current reserves those driver names from application registrar overrides as well. A stock worker that lacks Current’s encryption setup rejects a new encrypted envelope before entering the handler. With Laravel Go failed storage enabled, it keeps the ciphertext in the failed store so a correctly configured producer can retry it. If failed storage discards jobs, use isolated queues and restart every producer and worker before dispatching encrypted jobs. Stop unconfigured workers and drain any envelopes written by the earlier experimental format before sharing the queue.

For rotation, distribute the new key alongside the old one to every process before changing `ActiveKey`. Keep previous keys until their queued and retained failed jobs are gone. Use `AllowPlaintext: true` temporarily if older jobs are still queued during rollout. New dispatches and retries are always encrypted on selected connections. With strict mode, unreadable reservations stay in the broker for recovery after the lease expires. Laravel Go’s CLI retry and Current’s single and batch retries can use encrypted failed rows.

The failed-job table stores the ciphertext and a generic failure label. Current uses the failed-job writer for small terminal receipt records and creates `current_encrypted_job_terminal` on first use when failed storage is enabled. The writer requires create permission for this first setup, plus normal read/write rights. Workers check the failed-job writer before executing an encrypted reservation. If removal is interrupted after recording a failure, a later worker can finish removing the original encrypted delivery. The receipt remains while removal is unconfirmed. Any dashboard argument exports still follow Current’s explicit allowlist and redaction policy. Logs, application data, and records maintained separately by Laravel Go (for example batch configuration) have their own storage policies.

### Automatically observe Reverb and Pusher publishes

Set `Broadcasts: true`, `AutomaticBroadcasts: true` and an exact event-name to display-label map in `BroadcastEvents`. At bootstrap, after opening Current and before starting the app or workers, wrap the standard HTTP client:

```go
client, err := dashboard.BroadcastHTTPClient(http.DefaultClient, cfg.Broadcasting)
if err != nil {
    return err
}
http.DefaultClient = client
```

The wrapper observes Laravel Go v0.2 provider requests for configured Reverb or Pusher-compatible connections, including queued and immediate publishes. It delegates unrelated HTTP requests to the previous transport. It records the actual provider HTTP outcome, connects queued publishes to the observed job, and keeps signatures, provider bodies and socket IDs out of history. A publish split by the provider into several HTTP requests produces one observation per request. A provider acknowledgment represents acceptance at that boundary. Use a process-owned default client and install the wrapper once during startup.

Use `BroadcastArgumentFields` for explicit scalar payload exports by event name. Set `BroadcastChannelPatterns` to exact channel names or approved trailing-star patterns to display classifications. Set `BroadcastExactChannels` only when approved channel identifiers may be retained. Enable `CaptureBroadcastAuthorization` for the default route or configure `BroadcastAuthorizationRoutes` for named Laravel Web or API routes. Unauthorized channel requests and CSRF failures appear under Authorization failures.

With a native supervisor configured, `current:status` prints the local supervisor status. Use `current:control --action=pause --pool=<pool>` to pause a pool. The pool also accepts `resume` and `restart`. Use `current:control --action=stop --confirm=<instance>` for graceful shutdown. `current:purge --confirm=<instance>` delegates orphan cleanup to the Linux supervisor’s PID identity checks.

`current:listen --package=./cmd/app` is a Linux development command. Run it at the Go module root with the Go toolchain available. It rebuilds after Go source or module changes and drains the running worker pools before starting a successful build. A compile failure leaves the previous worker generation running.

Authorized operators can reset Current's dashboard totals and metrics in Maintenance or run `current:clear-metrics --confirm`. Job investigations and broker workload remain available.


## Maintainer release checks

Run the [Go workflow](../.github/workflows/current-go.yml) against the candidate commit. It runs race tests with SQLite, PostgreSQL, MySQL, MariaDB, and Redis, and installs the candidate from a temporary submodule tag in a clean module. After approval, tag the exact tested commit as `current-go/v0.1.0-beta.1` and push that tag. The tag workflow verifies the same install from the public repository. Keep the Go tag separate from the Composer release tags. Wait for the public-install check before announcing the version.
