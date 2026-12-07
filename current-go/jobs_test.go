package current

import (
	"math"
	"path/filepath"
	"testing"
	"time"

	"go.laravel.com/web"
)

func openJobHistory(t *testing.T) *Dashboard {
	t.Helper()
	d, err := Open(Options{
		HistoryPath: filepath.Join(t.TempDir(), "history.sqlite"),
		Authorize:   func(*web.Request) *web.Response { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func saveJobRow(t *testing.T, d *Dashboard, id, name, connection, queue, outcome string, observed int64) {
	t.Helper()
	_, err := d.db.ExecContext(t.Context(), `INSERT INTO attempts(job_id, name, connection, queue, attempt, outcome, duration, observed)
		VALUES (?, ?, ?, ?, 1, ?, 5, ?)`, id, name, connection, queue, outcome, observed)
	if err != nil {
		t.Fatal(err)
	}
}

func TestJobFiltersOnlyMatchLatestRetainedObservation(t *testing.T) {
	d := openJobHistory(t)
	now := time.Now().UnixMilli()
	recent := now - time.Minute.Milliseconds()
	saveJobRow(t, d, "one", "Send email", "redis", "emails", "failed", recent)
	saveJobRow(t, d, "one", "Send email", "redis", "emails", "succeeded", recent+1)
	saveJobRow(t, d, "two", "Send email", "redis", "emails", "failed", recent)
	saveJobRow(t, d, "three", "Send email", "database", "emails", "failed", recent)
	saveJobRow(t, d, "four", "Send email", "redis", "backup", "failed", recent)
	saveJobRow(t, d, "five", "Invoice work", "redis", "emails", "failed", recent)
	saveJobRow(t, d, "six", "Send email", "redis", "emails", "failed", now-2*time.Hour.Milliseconds())
	saveJobRow(t, d, "seven", "Send email", "redis", "emails", "failed", now-8*24*time.Hour.Milliseconds())
	// The same job ID on a different route has its own latest observation.
	saveJobRow(t, d, "two", "Send email", "database", "emails", "succeeded", recent)
	filters := jobFilters{Query: "send EMAIL", Connection: "redis", Queue: "emails", Outcome: "failed", Window: "1h"}
	cursor, _, err := d.jobCursor(t.Context(), nil, now)
	if err != nil {
		t.Fatal(err)
	}
	results, err := d.listJobs(t.Context(), filters, cursor, now)
	if err != nil || len(results) != 1 || results[0].JobID != "two" {
		t.Fatalf("combined filters returned %+v (%v)", results, err)
	}
	filters.Window = "7d"
	results, err = d.listJobs(t.Context(), filters, cursor, now)
	if err != nil || len(results) != 2 || results[0].JobID != "six" || results[1].JobID != "two" {
		t.Fatalf("seven-day window returned %+v (%v)", results, err)
	}
}

func TestJobCursorIgnoresNewerWritesAndSkipsOlderAttempts(t *testing.T) {
	d := openJobHistory(t)
	now := time.Now().UnixMilli()
	for i := range 55 {
		id := string(rune('A' + i))
		saveJobRow(t, d, id, "Work", "redis", "default", "failed", now)
		saveJobRow(t, d, id, "Work", "redis", "default", "succeeded", now)
	}
	f := jobFilters{Connection: "redis", Window: "7d"}
	c, _, err := d.jobCursor(t.Context(), nil, now)
	if err != nil || c.before != math.MaxInt64 {
		t.Fatalf("first cursor %+v (%v)", c, err)
	}
	results, err := d.listJobs(t.Context(), f, c, now)
	if err != nil || len(results) != jobsPerPage+1 {
		t.Fatalf("first page size %d (%v)", len(results), err)
	}
	c.before = results[jobsPerPage-1].ID
	saveJobRow(t, d, "A", "Work", "redis", "default", "failed", now+1)
	saveJobRow(t, d, "new", "Work", "redis", "default", "failed", now+1)
	older, err := d.listJobs(t.Context(), f, c, now+1)
	if err != nil || len(older) != 5 || older[len(older)-1].JobID != "A" || older[len(older)-1].Outcome != "succeeded" {
		t.Fatalf("older page %+v (%v)", older, err)
	}
}
