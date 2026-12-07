package current

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.laravel.com/web"
)

func TestForgottenHistoryRejectsBufferedTelemetry(t *testing.T) {
	for _, backend := range []struct {
		name, driver, env string
	}{
		{"sqlite", "", ""},
		{"postgres", "postgres", "CURRENT_TEST_HISTORY_POSTGRES_DSN"},
		{"mysql", "mysql", "CURRENT_TEST_HISTORY_MYSQL_DSN"},
		{"mariadb", "mysql", "CURRENT_TEST_HISTORY_MARIADB_DSN"},
	} {
		t.Run(backend.name, func(t *testing.T) {
			dsn := os.Getenv(backend.env)
			if backend.driver != "" && dsn == "" {
				t.Skip("set a dedicated history test DSN")
			}
			d, err := Open(Options{HistoryPath: filepath.Join(t.TempDir(), "history.sqlite"),
				HistoryDriver: backend.driver, HistoryDSN: dsn, Authorize: func(*web.Request) *web.Response { return nil }})
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			ctx := t.Context()
			job, owner, token := rand.Text(), rand.Text(), rand.Text()
			now := time.Now()
			start := observation{Kind: "start", Owner: owner, JobID: job, Attempt: 1, Token: token,
				At: now.Add(-time.Minute).UnixMilli(), Connection: "redis", Queue: "orders", Name: "Ship order"}
			step := observation{Kind: "step", Owner: owner, JobID: job, Attempt: 1, Token: token,
				At: start.At + 1, Name: "Pack items", Outcome: "completed"}
			settle := observation{Kind: "settled", Owner: owner, JobID: job, Attempt: 1,
				At: start.At + 2, Connection: "redis", Queue: "orders", Name: "Ship order", Outcome: "failed"}
			commit := func(items ...observation) {
				t.Helper()
				body, err := json.Marshal(observationPacket{Version: 1, ID: rand.Text(), Events: items})
				if err != nil {
					t.Fatal(err)
				}
				_, status, err := d.commitPacket(ctx, goredis.XMessage{Values: map[string]any{"packet": string(body)}})
				if err != nil || status != "processed" {
					t.Fatalf("project packet: %s (%v)", status, err)
				}
			}
			commit(start, step, settle)
			commit(observation{Kind: "reservation", Owner: owner, JobID: job, Attempt: 2, Token: token,
				At: start.At + 5, Connection: "redis", Queue: "orders", Name: "Ship order"})
			if err := d.forgetHistory(ctx, job, 0, now.UnixMilli()); !errors.Is(err, errHistoryChanged) {
				t.Fatalf("unfinished work must block removal: %v", err)
			}
			settle.Attempt, settle.At = 2, start.At+10
			commit(settle)
			if err := d.forgetHistory(ctx, job, 0, now.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			commit(start, step, settle)
			check := func(table string, want int) {
				t.Helper()
				var n int
				if err := d.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE job_id=?", job).Scan(&n); err != nil || n != want {
					t.Fatalf("%s count: %d, want %d (%v)", table, n, want, err)
				}
			}
			for _, table := range []string{"attempts", "steps", "job_contexts"} {
				check(table, 0)
			}
			settle.At = now.Add(time.Second).UnixMilli()
			settle.Outcome = "succeeded"
			commit(settle)
			check("attempts", 1)
		})
	}
}
