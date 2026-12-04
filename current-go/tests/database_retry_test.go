package tests

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	current "github.com/Gatienorti/current/current-go"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

func TestServerDatabaseBatchRetry(t *testing.T) {
	for _, backend := range []string{"POSTGRES", "MYSQL", "MARIADB"} {
		t.Run(backend, func(t *testing.T) {
			dsn := os.Getenv("CURRENT_TEST_EMPTY_" + backend + "_URL")
			if dsn == "" {
				t.Skip("set a disposable application database URL")
			}
			// Require an explicit, temporary test schema even when a URL was supplied.
			u, err := url.Parse(dsn)
			if err != nil || u.Path != "/current_retry_test" {
				t.Fatal("this test requires the dedicated current_retry_test database")
			}
			testServerDatabaseBatchRetry(t, dsn)
		})
	}
}

func testServerDatabaseBatchRetry(t *testing.T, dsn string) {
	dir := t.TempDir()
	dashboard, err := current.Open(current.Options{
		HistoryPath:    filepath.Join(dir, "history.sqlite"),
		Authorize:      func(*web.Request) *web.Response { return nil },
		AuthorizeRetry: func(*web.Request) bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dashboard.Close() })
	cfg := config.Default()
	cfg.App.BasePath = dir
	cfg.App.Key = "0123456789abcdef0123456789abcdef"
	cfg.App.URL = "http://127.0.0.1"
	cfg.Database.URL = dsn
	cfg.Queue.Default = "database"
	prefix := "probe_" + strings.ToLower(rand.Text()[:8])
	conn := cfg.Queue.Connections["database"]
	conn.Table = prefix + "_jobs"
	cfg.Queue.Connections["database"] = conn
	cfg.Queue.Failed.Table = prefix + "_failures"
	cfg.Queue.Batches.Table = prefix + "_batches"
	cfg.Queue.Batches.JobsTable = prefix + "_members"
	app, err := laravel.New(laravel.Options{
		Config: cfg, Drivers: []db.Driver{postgres.Driver, mysql.Driver}, Packages: []laravel.Package{dashboard}, Jobs: []any{failsJob{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	ctx := app.Context(t.Context())
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		for _, table := range []string{cfg.Queue.Batches.JobsTable, cfg.Queue.Batches.Table, cfg.Queue.Failed.Table, conn.Table} {
			if err := db.From(cleanup).Schema().DropIfExists(cleanup, table); err != nil {
				t.Error(err)
			}
		}
	})
	if err := queue.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	batch, err := queue.NewBatch(failsJob{}, failsJob{}).AllowFailures().Dispatch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	q := queue.From(ctx)
	worker, err := q.Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reserved, err := worker.Reserve(ctx, []string{"default"})
		if err != nil || reserved == nil {
			t.Fatalf("reserve: %v", err)
		}
		if outcome, err := worker.Process(ctx, reserved); err != nil || outcome.Outcome != queue.Failed {
			t.Fatalf("process: %+v, %v", outcome, err)
		}
	}
	server := httptest.NewServer(app)
	t.Cleanup(server.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := server.Client()
	client.Jar = jar
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	path := server.URL + "/current/batches/" + string(batch)
	res, err := client.Get(path)
	if err != nil {
		t.Fatal(err)
	}
	body, err := readBody(res)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("batch page: %d, %v", res.StatusCode, err)
	}
	fields := url.Values{}
	for _, item := range regexp.MustCompile(`name="(_token|failure)" value="([^"]+)"`).FindAllStringSubmatch(body, -1) {
		fields.Set(item[1], item[2])
	}
	if len(fields) != 2 {
		t.Fatalf("batch retry form missing: %s", body)
	}
	for _, expected := range []int{http.StatusSeeOther, http.StatusConflict} {
		resp, err := client.PostForm(path+"/retry", fields)
		if err != nil {
			t.Fatal(err)
		}
		body, err := readBody(resp)
		if err != nil || resp.StatusCode != expected {
			t.Fatalf("batch retry: got %d, want %d: %s (%v)", resp.StatusCode, expected, body, err)
		}
	}
	if failures, err := q.Failed().All(ctx); err != nil || len(failures) != 0 {
		t.Fatalf("failure rows remain: %d, %v", len(failures), err)
	}
	for range 2 {
		reserved, err := worker.Reserve(ctx, []string{"default"})
		if err != nil || reserved == nil {
			t.Fatalf("retried job absent: %v", err)
		}
	}
	if reserved, err := worker.Reserve(ctx, []string{"default"}); err != nil || reserved != nil {
		t.Fatalf("unexpected extra job after replay: %v", err)
	}
}
