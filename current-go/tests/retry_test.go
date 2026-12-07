package tests

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"testing"

	current "github.com/Gatienorti/current/current-go"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

type failsJob struct{}

func (failsJob) Handle(context.Context) error { return errors.New("fixture failure") }

func TestRetryRollsBackIfLaravelCannotRemoveTheFailure(t *testing.T) {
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
	cfg.Database.URL = "sqlite:" + filepath.Join(dir, "app.sqlite")
	cfg.Queue.Default = "database"
	app, err := laravel.New(laravel.Options{
		Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Packages: []laravel.Package{dashboard},
		Jobs: []any{failsJob{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	ctx := app.Context(t.Context())
	if err := queue.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := queue.Dispatch(ctx, failsJob{})
	if err != nil {
		t.Fatal(err)
	}
	q := queue.From(ctx)
	worker, err := q.Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := worker.Reserve(ctx, []string{"default"})
	if err != nil || reservation == nil {
		t.Fatalf("reserve: %v", err)
	}
	if outcome, err := worker.Process(ctx, reservation); err != nil || outcome.Outcome != queue.Failed {
		t.Fatalf("process: %+v, %v", outcome, err)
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
	path := server.URL + "/current/jobs/" + string(id)
	page, err := client.Get(path)
	if err != nil {
		t.Fatal(err)
	}
	body, err := readBody(page)
	if err != nil || page.StatusCode != http.StatusOK {
		t.Fatalf("job page: %d, %v; %s", page.StatusCode, err, body)
	}
	fields := url.Values{}
	for _, item := range regexp.MustCompile(`name="(_token|failure)" value="([^"]+)"`).FindAllStringSubmatch(body, -1) {
		fields.Set(item[1], item[2])
	}
	if len(fields) != 2 {
		t.Fatalf("missing retry fields: %s", body)
	}

	_, err = db.From(ctx).Exec(ctx, `CREATE TRIGGER decline_delete BEFORE DELETE ON failed_jobs
		BEGIN SELECT RAISE(ABORT, 'test refused to remove failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{http.StatusBadGateway, http.StatusConflict} {
		res, err := client.PostForm(path+"/retry", fields)
		if err != nil {
			t.Fatal(err)
		}
		body, err := readBody(res)
		if err != nil || res.StatusCode != want {
			t.Fatalf("retry: got %d, want %d; body %s (%v)", res.StatusCode, want, body, err)
		}
	}
	if job, err := worker.Reserve(ctx, []string{"default"}); err != nil || job != nil {
		t.Fatalf("rolled-back retry should leave no pending work: %v, %v", job, err)
	}
	if _, found, err := q.Failed().Find(ctx, id); err != nil || !found {
		t.Fatalf("original failure lost: %v", err)
	}
}

func readBody(response *http.Response) (string, error) {
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}
