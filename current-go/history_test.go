package current

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.laravel.com/queue"
	"go.laravel.com/web"
)

func TestRepeatedAttemptNumberKeepsIndependentHistory(t *testing.T) {
	d, err := Open(Options{HistoryPath: filepath.Join(t.TempDir(), "history.sqlite"), Authorize: func(*web.Request) *web.Response { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := context.Background()
	event := queue.JobProcessed{Job: queue.JobInfo{ID: "same-job", Attempt: 1, Name: "example"}, Outcome: queue.Failed}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := d.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, token := range []string{"first", "second"} {
		exec(`INSERT INTO job_contexts(owner, job_id, attempt, observed, args, metadata, token)
			VALUES (?, ?, 1, ?, ?, '', ?)`, d.owner, event.Job.ID, time.Now().UnixMilli(),
			snapshot(map[string]string{"label": token, "api_key": "not for storage"}), token)
		exec(`INSERT INTO steps(owner, job_id, attempt, started, name, outcome, duration, source, token)
			VALUES (?, ?, 1, ?, ?, 'completed', 0, 'test.go:1', ?)`,
			d.owner, event.Job.ID, time.Now().UnixMilli(), token, token)
		if err := d.processed(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	err = d.db.QueryRowContext(ctx, `SELECT count(*) FROM attempts a JOIN steps s ON a.id = s.observation
		WHERE a.args LIKE '%' || s.name || '%' AND a.args LIKE '%[redacted]%' AND a.args NOT LIKE '%not for storage%'`).Scan(&count)
	if err != nil || count != 2 {
		t.Fatalf("got %d correctly paired and redacted observations, want 2 (%v)", count, err)
	}
}
