package current

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.laravel.com/console"
	"go.laravel.com/queue"
)

const retention = 7 * 24 * time.Hour
const schema = `
CREATE TABLE IF NOT EXISTS attempts (
	id INTEGER PRIMARY KEY, job_id TEXT NOT NULL, name TEXT NOT NULL, connection TEXT NOT NULL,
	queue TEXT NOT NULL, attempt INTEGER NOT NULL, outcome TEXT NOT NULL,
	duration INTEGER NOT NULL, observed INTEGER NOT NULL, args TEXT NOT NULL DEFAULT '',
	metadata TEXT NOT NULL DEFAULT '', failure TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS attempts_job ON attempts(job_id, id DESC);
CREATE INDEX IF NOT EXISTS attempts_route_latest ON attempts(job_id, connection, queue, id DESC, observed);
CREATE INDEX IF NOT EXISTS attempts_time ON attempts(observed);
CREATE TABLE IF NOT EXISTS queue_enqueues (
	job_id TEXT NOT NULL, connection TEXT NOT NULL, queue TEXT NOT NULL, name TEXT NOT NULL,
	observed INTEGER NOT NULL, available INTEGER NOT NULL,
	PRIMARY KEY(job_id, connection, queue)
);
CREATE INDEX IF NOT EXISTS queue_enqueues_time ON queue_enqueues(observed DESC);
CREATE INDEX IF NOT EXISTS attempts_failures ON attempts(observed) WHERE outcome = 'failed';
CREATE TABLE IF NOT EXISTS forgotten_history (
	job_id TEXT PRIMARY KEY, through_time BIGINT NOT NULL, expires BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS forgotten_history_expiry ON forgotten_history(expires);
CREATE TABLE IF NOT EXISTS forget_passes (
	operation TEXT PRIMARY KEY, started BIGINT NOT NULL,
	history_head BIGINT NOT NULL, failed_head BIGINT NOT NULL,
	history_cursor BIGINT NOT NULL, failed_cursor BIGINT NOT NULL, failed_store VARCHAR(64) NOT NULL
);
CREATE TABLE IF NOT EXISTS metrics_reset (
 slot INTEGER PRIMARY KEY, observed BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS cleared_enqueues (
	job_id TEXT NOT NULL, connection TEXT NOT NULL, queue TEXT NOT NULL, observed BIGINT NOT NULL,
	PRIMARY KEY(job_id,connection,queue)
);
CREATE TABLE IF NOT EXISTS monitored_tags (
	slot INTEGER PRIMARY KEY, tag TEXT NOT NULL UNIQUE, since INTEGER NOT NULL, days INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS retained_attempts (
	observation INTEGER NOT NULL, tag TEXT NOT NULL, expires INTEGER NOT NULL, PRIMARY KEY(observation,tag)
);
CREATE INDEX IF NOT EXISTS retained_attempts_tag ON retained_attempts(tag,expires,observation);
CREATE INDEX IF NOT EXISTS retained_attempts_expiry ON retained_attempts(expires);
CREATE TABLE IF NOT EXISTS wait_alerts (
	connection TEXT NOT NULL, queue TEXT NOT NULL, next_at BIGINT NOT NULL, PRIMARY KEY(connection,queue)
);
CREATE TABLE IF NOT EXISTS retry_events (
	fingerprint TEXT PRIMARY KEY, job_id TEXT NOT NULL, connection TEXT NOT NULL, queue TEXT NOT NULL, observed INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS retry_events_job ON retry_events(job_id,connection,queue,observed);
CREATE INDEX IF NOT EXISTS retry_events_time ON retry_events(observed);
CREATE TABLE IF NOT EXISTS retry_claims (fingerprint TEXT PRIMARY KEY, claimed INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS retry_claims_time ON retry_claims(claimed);
CREATE TABLE IF NOT EXISTS workers (
	id TEXT PRIMARY KEY, pid INTEGER NOT NULL, connection TEXT NOT NULL,
	queues TEXT NOT NULL, observed INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS telemetry_receipts (packet TEXT PRIMARY KEY, observed INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS telemetry_receipts_time ON telemetry_receipts(observed);
CREATE INDEX IF NOT EXISTS workers_time ON workers(observed);
CREATE TABLE IF NOT EXISTS activity (
	id INTEGER PRIMARY KEY, kind TEXT NOT NULL, label TEXT NOT NULL,
	result TEXT NOT NULL, status INTEGER NOT NULL, duration INTEGER NOT NULL,
	observed INTEGER NOT NULL, job_id TEXT NOT NULL, group_key TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS activity_recent ON activity(kind, id DESC);
CREATE INDEX IF NOT EXISTS activity_time ON activity(observed);
CREATE INDEX IF NOT EXISTS activity_job ON activity(job_id, id DESC) WHERE job_id <> '';
CREATE TABLE IF NOT EXISTS job_contexts (
	owner TEXT NOT NULL, job_id TEXT NOT NULL, attempt INTEGER NOT NULL, observed INTEGER NOT NULL,
	args TEXT NOT NULL, metadata TEXT NOT NULL, failure TEXT NOT NULL DEFAULT '', token TEXT NOT NULL DEFAULT '', PRIMARY KEY(owner, job_id, attempt)
);
CREATE TABLE IF NOT EXISTS steps (
	id INTEGER PRIMARY KEY, owner TEXT NOT NULL, job_id TEXT NOT NULL, attempt INTEGER NOT NULL,
	started INTEGER NOT NULL, name TEXT NOT NULL, outcome TEXT NOT NULL, duration INTEGER NOT NULL,
	source TEXT NOT NULL, token TEXT NOT NULL, observation INTEGER
);
CREATE INDEX IF NOT EXISTS steps_pending ON steps(token) WHERE observation IS NULL;
CREATE INDEX IF NOT EXISTS steps_observation ON steps(observation, started, id);
`

func initializeHistory(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return err
	}
	// Existing prototype histories keep their records. An empty route on an
	// older context does not establish evidence of an open attempt.
	for _, table := range []struct {
		name    string
		columns []string
	}{
		{"job_contexts", []string{"name", "connection", "queue", "settings", "tags"}},
		{"attempts", []string{"settings", "started", "tags"}},
		{"activity", []string{"snapshot", "metadata"}},
	} {
		for _, column := range table.columns {
			var exists int
			err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table.name, column).Scan(&exists)
			if err != nil {
				return err
			}
			if exists == 0 {
				if _, err := tx.ExecContext(ctx, `ALTER TABLE `+table.name+` ADD COLUMN `+column+` TEXT NOT NULL DEFAULT ''`); err != nil {
					return err
				}
			}
		}
	}
	var stage int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('job_contexts') WHERE name = 'stage'`).Scan(&stage); err != nil {
		return err
	}
	if stage == 0 {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE job_contexts ADD COLUMN stage TEXT NOT NULL DEFAULT 'start'`); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS job_contexts_started ON job_contexts(observed DESC) WHERE token <> '' AND connection <> '';
        CREATE INDEX IF NOT EXISTS job_contexts_route ON job_contexts(job_id, connection, queue, observed)`)
	return err
}

func cutoff() int64 { return time.Now().Add(-retention).UnixMilli() }

func (d *Dashboard) failed(ctx context.Context, event queue.JobFailed) error {
	if event.Job.ID != "" && event.Err != nil {
		// Error strings can include secrets and are deliberately omitted.
		d.submit(ctx, observation{Kind: "failure", Owner: d.owner, JobID: string(event.Job.ID),
			Attempt: event.Job.Attempt, At: time.Now().UnixMilli(), Failure: encodeFailure(event.Err, panicFrames(event.Err))})
	}
	return nil
}

func (d *Dashboard) processed(ctx context.Context, event queue.JobProcessed) error {
	job := event.Job
	if job.ID != "" {
		d.submit(ctx, observation{Kind: "settled", Owner: d.owner, JobID: string(job.ID), Name: clip(job.Name, 200),
			Connection: clip(job.Connection, 100), Queue: clip(job.Queue, 100), Attempt: job.Attempt, Outcome: event.Outcome.String(),
			Duration: event.Duration.Milliseconds(), At: time.Now().UnixMilli()})
	}
	return nil
}

func clip(value string, limit int) string {
	// Bound work before converting to runes, even for oversized fields.
	if len(value) > limit*4 {
		value = value[:limit*4]
	}
	runes := []rune(value)
	return string(runes[:min(len(runes), limit)])
}

func snapshot(fields map[string]string) string {
	if len(fields) == 0 || len(fields) > 16 {
		return ""
	}
	safe := make(map[string]string, len(fields))
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		key := clip(name, 80)
		value := clip(fields[name], 160)
		for _, secret := range []string{"password", "secret", "token", "authorization", "cookie", "credential", "apikey", "api_key", "api-key"} {
			if strings.Contains(strings.ToLower(key), secret) {
				value = "[redacted]"
				break
			}
		}
		safe[key] = value
	}
	encoded, err := json.MarshalIndent(safe, "", "  ")
	if err != nil || len(encoded) > 4096 {
		return ""
	}
	return string(encoded)
}

type pruneCommand struct{ dashboard *Dashboard }

func (*pruneCommand) Name() string        { return "current:prune" }
func (*pruneCommand) Description() string { return "Delete Current observations older than seven days" }

func (p *pruneCommand) Run(ctx context.Context, _ *console.Console) error {
	tx, err := p.dashboard.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now()
	before := now.Add(-retention).UnixMilli()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM retained_attempts WHERE expires <= ?`, []any{now.UnixMilli()}},
		{`DELETE FROM steps WHERE observation IN (SELECT id FROM attempts a WHERE a.observed < ?
			AND NOT EXISTS (SELECT 1 FROM retained_attempts r WHERE r.observation=a.id)) OR (observation IS NULL AND started < ?)`, []any{before, before}},
		{`DELETE FROM job_contexts WHERE observed < ?`, []any{before}},
		{`DELETE FROM attempts WHERE observed < ? AND NOT EXISTS (SELECT 1 FROM retained_attempts r WHERE r.observation=attempts.id)`, []any{before}},
		{`DELETE FROM forgotten_history WHERE expires < ?`, []any{now.UnixMilli()}},
		{`DELETE FROM forget_passes WHERE started < ?`, []any{now.Add(-24 * time.Hour).UnixMilli()}},
		{`DELETE FROM retry_claims WHERE claimed < ?`, []any{before}},
		{`DELETE FROM retry_events WHERE observed < ?`, []any{before}},
		{`DELETE FROM wait_alerts WHERE next_at < ?`, []any{before}},
		{`DELETE FROM workers WHERE observed < ?`, []any{time.Now().Add(-24 * time.Hour).UnixMilli()}},
		{`DELETE FROM activity WHERE observed < ?`, []any{before}},
		{`DELETE FROM queue_enqueues WHERE observed < ?`, []any{before}},
		{`DELETE FROM cleared_enqueues WHERE observed < ?`, []any{before}},
		{`DELETE FROM telemetry_receipts WHERE observed < ?`, []any{before}},
	} {
		if _, err := tx.ExecContext(ctx, statement.query, statement.args...); err != nil {
			return fmt.Errorf("current: prune history: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if p.dashboard.options.AuthorizeMaintenance != nil {
		return pruneSQLClearReceipts(ctx, now)
	}
	return nil
}

type attempt struct {
	ID             int64
	JobID          string
	Name           string
	Connection     string
	Queue          string
	Number         int
	Outcome        string
	Duration       int64
	Observed       int64
	Args           string
	Metadata       string
	Failure        string
	Frames         []string
	ProviderStatus int
	Settings       string
	Started        int64
	Tags           []string
	Steps          []step
}

type step struct {
	Name     string
	Outcome  string
	Source   string
	Duration int64
}

const attemptListColumns = "id, job_id, name, connection, queue, attempt, outcome, duration, observed, '', '', '', '', 0, ''"
const attemptColumns = "id, job_id, name, connection, queue, attempt, outcome, duration, observed, args, metadata, failure, settings, coalesce(cast(nullif(started, '') as integer), 0), tags"

func scanAttempts(rows *sql.Rows) ([]attempt, error) {
	defer rows.Close()
	var result []attempt
	for rows.Next() {
		var a attempt
		var tags string
		if err := rows.Scan(&a.ID, &a.JobID, &a.Name, &a.Connection, &a.Queue, &a.Number, &a.Outcome, &a.Duration, &a.Observed, &a.Args, &a.Metadata, &a.Failure, &a.Settings, &a.Started, &tags); err != nil {
			return nil, err
		}
		if strings.HasPrefix(a.Failure, "{") {
			var detail failureDetails
			if json.Unmarshal([]byte(a.Failure), &detail) == nil {
				a.Failure, a.Frames, a.ProviderStatus = detail.Type, detail.Frames, detail.Status
			}
		}
		if tags != "" {
			_ = json.Unmarshal([]byte(tags), &a.Tags)
		}
		result = append(result, a)
	}
	return result, rows.Err()
}
