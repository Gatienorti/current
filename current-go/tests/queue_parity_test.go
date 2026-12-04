package tests

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	current "github.com/Gatienorti/current/current-go"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

type silencedFixtureJob struct{}

func (silencedFixtureJob) JobName() string              { return "Silenced test job" }
func (silencedFixtureJob) Handle(context.Context) error { return nil }

func queueParityApp(t *testing.T, backend string, configure ...func(*current.Options, *config.Config)) (*laravel.App, *http.Client, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.App.BasePath = dir
	cfg.App.Key = "0123456789abcdef0123456789abcdef"
	cfg.App.URL = "http://127.0.0.1"
	cfg.Database.URL = "sqlite:" + filepath.Join(dir, "app.sqlite")
	driver := backend
	var tables []string
	if backend != "database" && backend != "redis" {
		dsn := os.Getenv("CURRENT_TEST_QUEUE_PARITY_" + strings.ToUpper(backend) + "_URL")
		if dsn == "" {
			t.Skip("set a disposable application database URL")
		}
		u, err := url.Parse(dsn)
		if err != nil || u.Path != "/current_queue_parity_test" {
			t.Fatal("this test requires a dedicated current_queue_parity_test database")
		}
		cfg.Database.URL = dsn
		driver = "database"
		prefix := "probe_" + strings.ToLower(rand.Text()[:8])
		conn := cfg.Queue.Connections[driver]
		conn.Table = prefix + "_jobs"
		cfg.Queue.Connections[driver] = conn
		cfg.Queue.Failed.Table = prefix + "_failures"
		cfg.Queue.Batches.Table = prefix + "_batches"
		cfg.Queue.Batches.JobsTable = prefix + "_members"
		tables = []string{cfg.Queue.Batches.JobsTable, cfg.Queue.Batches.Table, cfg.Queue.Failed.Table, conn.Table}

	}
	cfg.Queue.Default = driver
	if driver == "redis" {
		address := os.Getenv("CURRENT_TEST_QUEUE_PARITY_REDIS_URL")
		if address == "" {
			t.Skip("set CURRENT_TEST_QUEUE_PARITY_REDIS_URL to a disposable Redis service")
		}
		redis := cfg.Redis.Connections["default"]
		redis.URL = address
		cfg.Redis.Connections["default"] = redis
	}
	if backend != "database" {
		conn := cfg.Queue.Connections[driver]
		conn.Queue = "parity-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
		cfg.Queue.Connections[driver] = conn
	}
	options := current.Options{
		HistoryPath: filepath.Join(dir, "history.sqlite"), AutomaticQueues: []string{driver},
		TagPrefixes: []string{"parity:"}, JobTags: map[string][]string{"Silenced test job": {"parity:silence"}},
		SilencedTags:     []string{"parity:silence"},
		RedisRetryQueues: []string{"redis"}, Authorize: func(*web.Request) *web.Response { return nil },
		AuthorizeMaintenance: func(*web.Request) bool { return true }, AuthorizeRetry: func(*web.Request) bool { return true },
	}
	for _, fn := range configure {
		fn(&options, cfg)
	}
	dashboard, err := current.Open(options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dashboard.Close() })
	app, err := dashboard.Boot(laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver, postgres.Driver, mysql.Driver},
		Jobs: []any{failsJob{}, silencedFixtureJob{}, encryptedFixtureJob{}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	ctx := app.Context(t.Context())
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		for _, name := range tables {
			if err := db.From(cleanup).Schema().DropIfExists(cleanup, name); err != nil {
				t.Error(err)
			}
		}
	})
	if err := queue.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(app)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return app, client, server.URL
}

func parityPage(t *testing.T, client *http.Client, address string) string {
	t.Helper()
	res, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	body, err := readBody(res)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s (%v)", address, res.StatusCode, body, err)
	}
	return body
}

func parityPost(t *testing.T, client *http.Client, address string, form url.Values, want int) string {
	t.Helper()
	res, err := client.PostForm(address, form)
	if err != nil {
		t.Fatal(err)
	}
	body, err := readBody(res)
	if err != nil || res.StatusCode != want {
		t.Fatalf("POST %s: got %d, want %d: %s (%v)", address, res.StatusCode, want, body, err)
	}
	return res.Header.Get("Location")
}

func parityField(t *testing.T, pattern, markup string) string {
	t.Helper()
	match := regexp.MustCompile(pattern).FindStringSubmatch(markup)
	if len(match) != 2 {
		t.Fatalf("missing field %s", pattern)
	}
	return match[1]
}

func TestClearWaitingPreservesReservation(t *testing.T) {
	for _, backend := range []string{"database", "redis", "postgres", "mysql", "mariadb"} {
		t.Run(backend, func(t *testing.T) {
			app, client, address := queueParityApp(t, backend)
			ctx := app.Context(t.Context())
			driver := config.From(ctx).Queue.Default
			q := queue.From(ctx)
			name := config.From(ctx).Queue.Connections[driver].Queue
			t.Cleanup(func() { _, _ = q.Clear(context.WithoutCancel(ctx), driver, name) })
			if _, err := queue.Dispatch(ctx, failsJob{}); err != nil {
				t.Fatal(err)
			}
			worker, err := q.Worker(driver)
			if err != nil {
				t.Fatal(err)
			}
			reserved, err := worker.Reserve(ctx, []string{name})
			if err != nil || reserved == nil {
				t.Fatalf("reserve: %v", err)
			}
			waiting, err := queue.Dispatch(ctx, failsJob{})
			if err != nil {
				t.Fatal(err)
			}
			delayed, err := queue.Delay(time.Hour).Dispatch(ctx, failsJob{})
			if err != nil {
				t.Fatal(err)
			}
			before := parityPage(t, client, address+"/current/pending")
			if !strings.Contains(before, string(waiting)) || !strings.Contains(before, string(delayed)) {
				t.Fatal("fixture did not capture pending jobs")
			}
			path := address + "/current/maintenance"
			page := parityPage(t, client, path)
			form := url.Values{"_token": {parityField(t, `name="_token" type="hidden" value="([^"]+)"`, page)},
				"action": {"clear"}, "connection": {driver}, "queue": {name}, "confirm": {driver + ":" + name},
				"operation": {parityField(t, `name="operation" type="hidden" value="([^"]+)"`, page)}}
			parityPost(t, client, path, form, http.StatusSeeOther)
			sizes, ok, err := q.Sizes(ctx, driver, name)
			if err != nil || !ok || sizes.Pending != 0 || sizes.Delayed != 0 || sizes.Reserved != 1 {
				t.Fatalf("after clear: %+v, %v", sizes, err)
			}
			pending := parityPage(t, client, address+"/current/pending")
			if strings.Contains(pending, string(waiting)) || strings.Contains(pending, string(delayed)) {
				t.Fatal("cleared jobs still appear in Pending")
			}
			if owned, err := reserved.Release(ctx, 0); err != nil || !owned {
				t.Fatalf("release after clear: %v, %v", owned, err)
			}
			if driver == "redis" {
				parityPost(t, client, path, form, http.StatusSeeOther)
			}
			next, err := worker.Reserve(ctx, []string{name})
			if err != nil || next == nil || next.Attempts() != 2 {
				t.Fatalf("released job was lost or a cleared job returned: %v", err)
			}
			if owned, err := next.Delete(ctx); err != nil || !owned {
				t.Fatalf("settle: %v, %v", owned, err)
			}
		})
	}
}

func TestBatchRetrySelectionContinuationAndReplay(t *testing.T) {
	for _, backend := range []string{"database", "redis", "postgres", "mysql", "mariadb"} {
		t.Run(backend, func(t *testing.T) {
			app, client, address := queueParityApp(t, backend)
			ctx := app.Context(t.Context())
			driver := config.From(ctx).Queue.Default
			q := queue.From(ctx)
			name := config.From(ctx).Queue.Connections[driver].Queue
			t.Cleanup(func() { _, _ = q.Clear(context.WithoutCancel(ctx), driver, name) })
			jobs := make([]any, 105)
			for i := range jobs {
				jobs[i] = failsJob{}
			}
			batch, err := queue.NewBatch(jobs...).AllowFailures().OnQueue(name).Dispatch(ctx)
			if err != nil {
				t.Fatal(err)
			}
			worker, err := q.Worker(driver)
			if err != nil {
				t.Fatal(err)
			}
			for range jobs {
				work, err := worker.Reserve(ctx, []string{name})
				if err != nil || work == nil {
					t.Fatalf("reserve: %v", err)
				}
				if outcome, err := worker.Process(ctx, work); err != nil || outcome.Outcome != queue.Failed {
					t.Fatalf("failure fixture: %+v, %v", outcome, err)
				}
			}
			path := address + "/current/batches/" + string(batch)
			page := parityPage(t, client, path)
			token := parityField(t, `name="_token" value="([^"]+)"`, page)
			selected := parityField(t, `name="job\[\]"[^>]+value="([^"]+)"`, page)
			post := path + "/pass"
			parityPost(t, client, post, url.Values{"_token": {token}, "scope": {"selected"}, "job[]": {selected}}, http.StatusSeeOther)
			assertFailed := func(want int) {
				t.Helper()
				rows, err := q.Failed().All(ctx)
				if err != nil || len(rows) != want {
					t.Fatalf("failed rows: %d, want %d (%v)", len(rows), want, err)
				}
			}
			assertFailed(104)
			location := parityPost(t, client, post, url.Values{"_token": {token}, "scope": {"all"}}, http.StatusSeeOther)
			assertFailed(54)
			// The selected member fails again after the pass captured its upper
			// bound. Its replacement failure must survive all continuations.
			replacement, err := worker.Reserve(ctx, []string{name})
			if err != nil || replacement == nil || !strings.Contains(string(replacement.Payload()), selected) {
				t.Fatalf("reserve selected retry: %v", err)
			}
			if result, err := worker.Process(ctx, replacement); err != nil || result.Outcome != queue.Failed {
				t.Fatalf("selected replacement failure: %+v, %v", result, err)
			}
			assertFailed(55)
			resume := func(location string) string {
				t.Helper()
				next, err := url.Parse(location)
				if err != nil || next.Query().Get("pass") == "" {
					t.Fatalf("missing continuation: %q", location)
				}
				return parityPost(t, client, post, url.Values{"_token": {token}, "pass": {next.Query().Get("pass")}}, http.StatusSeeOther)
			}
			old := location
			location = resume(location)
			assertFailed(5)
			resume(location)
			assertFailed(1)
			resume(old)
			totals, ok, err := q.Sizes(ctx, driver, name)
			if err != nil || !ok || totals.Pending != 104 {
				t.Fatalf("queue after replay: %+v (%v)", totals, err)
			}
		})
	}
}

func TestClearMetricsRetainsJobHistory(t *testing.T) {
	app, client, address := queueParityApp(t, "database")
	ctx := app.Context(t.Context())
	job, err := queue.Dispatch(ctx, failsJob{})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := queue.From(ctx).Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := worker.Reserve(ctx, []string{"default"})
	if err != nil || reserved == nil {
		t.Fatalf("reserve: %v", err)
	}
	if result, err := worker.Process(ctx, reserved); err != nil || result.Outcome != queue.Failed {
		t.Fatalf("process: %+v, %v", result, err)
	}
	if !strings.Contains(parityPage(t, client, address+"/current/metrics"), "failsJob") {
		t.Fatal("fixture metrics missing")
	}
	path := address + "/current/maintenance"
	page := parityPage(t, client, path)
	form := url.Values{"_token": {parityField(t, `name="_token" type="hidden" value="([^"]+)"`, page)}, "action": {"metrics"}, "confirm": {"metrics"}}
	parityPost(t, client, path, form, http.StatusSeeOther)
	if strings.Contains(parityPage(t, client, address+"/current/metrics"), "failsJob") {
		t.Fatal("metrics survived reset")
	}
	parityPage(t, client, address+"/current/jobs/"+string(job))
	if jobs, err := queue.From(ctx).Failed().All(ctx); err != nil || len(jobs) != 1 {
		t.Fatalf("failed job was removed: %v", err)
	}
}

func TestRedisClearResumesOriginalSnapshotAfterHistoryFailure(t *testing.T) {
	app, client, address := queueParityApp(t, "redis")
	ctx := app.Context(t.Context())
	q := queue.From(ctx)
	name := config.From(ctx).Queue.Connections["redis"].Queue
	old, err := queue.Dispatch(ctx, failsJob{})
	if err != nil {
		t.Fatal(err)
	}
	history, err := sql.Open("sqlite", filepath.Join(config.From(ctx).App.BasePath, "history.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	if _, err := history.Exec(`CREATE TRIGGER block_clear BEFORE INSERT ON cleared_enqueues
 BEGIN SELECT RAISE(ABORT,'test failed projection'); END`); err != nil {
		t.Fatal(err)
	}
	path := address + "/current/maintenance"
	page := parityPage(t, client, path)
	form := url.Values{"_token": {parityField(t, `name="_token" type="hidden" value="([^"]+)"`, page)},
		"action": {"clear"}, "connection": {"redis"}, "queue": {name}, "confirm": {"redis:" + name},
		"operation": {parityField(t, `name="operation" type="hidden" value="([^"]+)"`, page)}}
	parityPost(t, client, path, form, http.StatusBadGateway)
	late, err := queue.Dispatch(ctx, failsJob{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := history.Exec("DROP TRIGGER block_clear"); err != nil {
		t.Fatal(err)
	}
	form.Set("action", "resume-clear")
	parityPost(t, client, path, form, http.StatusSeeOther)
	pending := parityPage(t, client, address+"/current/pending")
	if !strings.Contains(pending, string(late)) || strings.Contains(pending, string(old)) {
		t.Fatal("resume did not reconcile the original queue snapshot")
	}
	worker, err := q.Worker("redis")
	if err != nil {
		t.Fatal(err)
	}
	job, err := worker.Reserve(ctx, []string{name})
	if err != nil || job == nil || !strings.Contains(string(job.Payload()), string(late)) {
		t.Fatalf("work queued during an interrupted clear was lost: %v", err)
	}
	if ok, err := job.Delete(ctx); err != nil || !ok {
		t.Fatalf("settle: %v, %v", ok, err)
	}
}

func TestJobFiltersCombineQueuesUTCAndSilencedTags(t *testing.T) {
	app, client, origin := queueParityApp(t, "database")
	ctx := app.Context(t.Context())
	q := queue.From(ctx)
	first, err := q.OnQueue("first").Dispatch(ctx, silencedFixtureJob{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := q.OnQueue("second").Dispatch(ctx, silencedFixtureJob{})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := q.Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reserved, err := worker.Reserve(ctx, []string{"first", "second"})
		if err != nil || reserved == nil {
			t.Fatalf("reserve: %v", err)
		}
		if _, err := worker.Process(ctx, reserved); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	const layout = "2006-01-02T15:04"
	values := url.Values{"queue": {"first", "second"}, "from": {now.Add(-time.Hour).Format(layout)}, "to": {now.Add(time.Hour).Format(layout)}}
	page := parityPage(t, client, origin+"/current/monitoring?"+values.Encode())
	if !strings.Contains(page, string(first)) || !strings.Contains(page, string(second)) {
		t.Fatal("matching queues missing")
	}
	values.Set("to", now.Add(-time.Minute).Format(layout))
	page = parityPage(t, client, origin+"/current/monitoring?"+values.Encode())
	if strings.Contains(page, string(first)) || strings.Contains(page, string(second)) {
		t.Fatal("jobs outside observed range included")
	}
	if page = parityPage(t, client, origin+"/current/jobs/completed"); strings.Contains(page, string(first)) {
		t.Fatal("silenced job appeared in completed")
	}
	if page = parityPage(t, client, origin+"/current/jobs/silenced"); !strings.Contains(page, string(first)) {
		t.Fatal("tag did not silence successful job")
	}
}

func TestSQLClearResumesAfterHistoryFailure(t *testing.T) {
	for _, backend := range []string{"database", "postgres", "mysql", "mariadb"} {
		t.Run(backend, func(t *testing.T) {
			app, client, address := queueParityApp(t, backend)
			ctx := app.Context(t.Context())
			q := queue.From(ctx)
			route := config.From(ctx).Queue.Connections["database"].Queue
			t.Cleanup(func() { _, _ = q.Clear(context.WithoutCancel(ctx), "database", route) })
			old, err := queue.Dispatch(ctx, failsJob{})
			if err != nil {
				t.Fatal(err)
			}
			history, err := sql.Open("sqlite", filepath.Join(config.From(ctx).App.BasePath, "history.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer history.Close()
			if _, err := history.Exec(`CREATE TRIGGER block_sql_clear BEFORE INSERT ON cleared_enqueues
				BEGIN SELECT RAISE(ABORT,'test failed projection'); END`); err != nil {
				t.Fatal(err)
			}
			path := address + "/current/maintenance"
			page := parityPage(t, client, path)
			operation := parityField(t, `name="operation" type="hidden" value="([^"]+)"`, page)
			form := url.Values{"_token": {parityField(t, `name="_token" type="hidden" value="([^"]+)"`, page)},
				"action": {"clear"}, "connection": {"database"}, "queue": {route}, "confirm": {"database:" + route},
				"operation": {operation}}
			parityPost(t, client, path, form, http.StatusBadGateway)
			if sizes, ok, err := q.Sizes(ctx, "database", route); err != nil || !ok || sizes.Pending != 0 {
				t.Fatalf("broker clear did not commit: %+v (%v)", sizes, err)
			}
			late, err := queue.Dispatch(ctx, failsJob{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := history.Exec("DROP TRIGGER block_sql_clear"); err != nil {
				t.Fatal(err)
			}
			recovery := parityPage(t, client, path)
			if !strings.Contains(recovery, `name="operation" value="`+operation+`"`) {
				t.Fatal("committed recovery receipt missing after lost response")
			}
			form.Set("action", "resume-clear")
			parityPost(t, client, path, form, http.StatusSeeOther)
			// Even the original submit cannot clear later dispatches.
			form.Set("action", "clear")
			parityPost(t, client, path, form, http.StatusSeeOther)
			pending := parityPage(t, client, address+"/current/pending")
			if strings.Contains(pending, string(old)) || !strings.Contains(pending, string(late)) {
				t.Fatal("resume failed to reconcile exactly the original snapshot")
			}
			worker, err := q.Worker("database")
			if err != nil {
				t.Fatal(err)
			}
			job, err := worker.Reserve(ctx, []string{route})
			if err != nil || job == nil || !strings.Contains(string(job.Payload()), string(late)) {
				t.Fatalf("later job missing after replay: %v", err)
			}
			if ok, err := job.Delete(ctx); err != nil || !ok {
				t.Fatalf("settle: %v %v", ok, err)
			}
		})
	}
}

func TestSQLClearKeepsAReservationReleasedAfterItsSnapshot(t *testing.T) {
	app, client, address := queueParityApp(t, "database")
	ctx := app.Context(t.Context())
	q := queue.From(ctx)
	waiting := make([]any, 100)
	for i := range waiting {
		waiting[i] = failsJob{}
	}
	if _, err := q.Delay(time.Hour).Bulk(ctx, waiting...); err != nil {
		t.Fatal(err)
	}
	active, err := queue.Dispatch(ctx, failsJob{})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := q.Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	job, err := worker.Reserve(ctx, []string{"default"})
	if err != nil || job == nil || !strings.Contains(string(job.Payload()), string(active)) {
		t.Fatalf("reserve: %v", err)
	}
	if _, err := queue.Dispatch(ctx, failsJob{}); err != nil {
		t.Fatal(err)
	}
	// Deterministically model a release while a later clear page is pending.
	if _, err := db.From(ctx).Exec(ctx, `CREATE TRIGGER release_during_clear AFTER DELETE ON jobs WHEN OLD.id=1
		BEGIN UPDATE jobs SET reserved_at=NULL WHERE id=101; END`); err != nil {
		t.Fatal(err)
	}
	path := address + "/current/maintenance"
	page := parityPage(t, client, path)
	form := url.Values{"_token": {parityField(t, `name="_token" type="hidden" value="([^"]+)"`, page)},
		"action": {"clear"}, "connection": {"database"}, "queue": {"default"}, "confirm": {"database:default"},
		"operation": {parityField(t, `name="operation" type="hidden" value="([^"]+)"`, page)}}
	parityPost(t, client, path, form, http.StatusSeeOther)
	remaining, err := worker.Reserve(ctx, []string{"default"})
	if err != nil || remaining == nil || remaining.Attempts() != 2 || !strings.Contains(string(remaining.Payload()), string(active)) {
		t.Fatalf("the original reservation did not survive release: %v", err)
	}
}
