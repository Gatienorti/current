package current

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/queue"
)

var errHistoryChanged = errors.New("current: failed history changed or has unfinished work")

// Settlement and deletion acquire this job's row in the same history
// transaction. This closes the race where an older async settlement arrives
// while the operator is deleting the job.
func historyFence(ctx context.Context, tx *historyTx, job string, at int64) (int64, error) {
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO forgotten_history(job_id,through_time,expires) VALUES(?,0,?)`,
		job, at+retention.Milliseconds()+int64(24*time.Hour/time.Millisecond)); err != nil {
		return 0, err
	}
	query := `SELECT through_time FROM forgotten_history WHERE job_id=?`
	if tx.Dialect() != "sqlite" {
		query += " FOR UPDATE"
	}
	var through int64
	err := tx.QueryRowContext(ctx, query, job).Scan(&through)
	return through, err
}

func (d *Dashboard) forgetHistory(ctx context.Context, job string, expected, upperBound int64) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	previous, err := historyFence(ctx, tx, job, upperBound)
	if err != nil {
		return err
	}
	var id, observed int64
	var outcome string
	err = tx.QueryRowContext(ctx, `SELECT id, observed, outcome FROM attempts WHERE job_id=? ORDER BY id DESC LIMIT 1`, job).
		Scan(&id, &observed, &outcome)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (outcome != "failed" || observed > upperBound || expected != 0 && id != expected) {
		return errHistoryChanged
	}
	if err != nil {
		return err
	}
	through := observed
	var unfinished bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM job_contexts
		WHERE job_id=? AND token<>'' AND observed>? AND observed>=?)
		OR EXISTS(SELECT 1 FROM queue_enqueues WHERE job_id=? AND observed>?)
		OR EXISTS(SELECT 1 FROM retry_events WHERE job_id=? AND observed>?)`,
		job, previous, cutoff(), job, observed, job, observed).Scan(&unfinished); err != nil {
		return err
	}
	if unfinished {
		return errHistoryChanged
	}
	for _, statement := range []string{
		`DELETE FROM retained_attempts WHERE observation IN (SELECT id FROM attempts WHERE job_id=? AND observed<=?)`,
		`DELETE FROM steps WHERE job_id=? AND started<=?`,
		`DELETE FROM job_contexts WHERE job_id=? AND observed<=?`,
		`DELETE FROM retry_events WHERE job_id=? AND observed<=?`,
		`DELETE FROM queue_enqueues WHERE job_id=? AND observed<=?`,
		`DELETE FROM attempts WHERE job_id=? AND observed<=?`,
		`UPDATE activity SET job_id='' WHERE job_id=? AND observed<=?`,
	} {
		if _, err := tx.ExecContext(ctx, statement, job, through); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE forgotten_history SET through_time=?,expires=? WHERE job_id=?`,
		max(through, previous), time.Now().Add(retention+24*time.Hour).UnixMilli(), job); err != nil {
		return err
	}
	return tx.Commit()
}

type forgetCommand struct {
	dashboard                           *Dashboard
	all, historyOnly, failedID, confirm bool
	resume                              string
	chunks                              int
}

func (*forgetCommand) Name() string { return "current:forget" }
func (*forgetCommand) Description() string {
	return "Forget failed Current history or run a resumable cleanup"
}
func (c *forgetCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&c.all, "all", false, "Clean retained failed history and Laravel Go failed storage")
	flags.BoolVar(&c.historyOnly, "history-only", false, "Leave Laravel Go failed jobs available")
	flags.BoolVar(&c.failedID, "failed-id", false, "Remove only the given Laravel Go failed record")
	flags.BoolVar(&c.confirm, "confirm", false, "Confirm deleting the selected records")
	flags.StringVar(&c.resume, "resume", "", "Continue a saved bulk operation")
	flags.IntVar(&c.chunks, "max-chunks", 10, "Maximum chunks of 50 records per invocation")
}

func (c *forgetCommand) Run(ctx context.Context, output *console.Console) error {
	if !c.confirm || c.chunks < 1 || c.chunks > 100 {
		return errors.New("current: use --confirm and choose 1 to 100 chunks")
	}
	if !c.all {
		if c.resume != "" || c.failedID == c.historyOnly || len(output.Args) != 1 || !queueArgument.MatchString(output.Args[0]) {
			return errors.New("current: use --history-only or --failed-id with a job ID, or --all; add --confirm")
		}
		if c.failedID {
			stored, found, err := findStoredFailure(ctx, output.Args[0])
			if err != nil {
				return err
			}
			if !found {
				return errFailureChanged
			}
			n, err := deleteFailureVersion(ctx, stored)
			if err != nil {
				return err
			}
			if n != 1 {
				return errFailureChanged
			}
			output.Line("Laravel Go failed record removed.")
			return nil
		}
		if err := c.dashboard.forgetHistory(ctx, output.Args[0], 0, time.Now().UnixMilli()); err != nil {
			return err
		}
		output.Line("Current failed history removed.")
		return nil
	}
	if c.failedID || len(output.Args) != 0 || c.resume != "" && (!queueClearOperation.MatchString(c.resume) || c.historyOnly) {
		return errors.New("current: resume using --all --resume=OPERATION --confirm; the original scope is saved")
	}
	return c.bulk(ctx, output)
}

type forgetPass struct {
	Store                                                         string
	ID                                                            string
	Started, HistoryHead, FailedHead, HistoryCursor, FailedCursor int64
}

func (c *forgetCommand) bulk(ctx context.Context, output *console.Console) error {
	d := c.dashboard
	var pass forgetPass
	if c.resume == "" {
		pass.ID, pass.Started = rand.Text(), time.Now().UnixMilli()
		if err := d.db.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM attempts`).Scan(&pass.HistoryHead); err != nil {
			return err
		}
		if !c.historyOnly && queue.From(ctx).Failed() != nil {
			pass.Store = failedCleanupStore(ctx)
			if pass.Store == "" {
				return errors.New("current: could not identify the Laravel Go failed-job store")
			}
			table, failedCtx := failedCleanupTable(ctx)
			head, err := table.Where("failed_at", "<", failedCleanupTime(pass.Started)).Max[*int64](failedCtx, "id")
			if err != nil {
				return err
			}
			if head != nil {
				pass.FailedHead = *head
			}
		}
		if _, err := d.db.ExecContext(ctx, `INSERT INTO forget_passes
			(operation,started,history_head,failed_head,history_cursor,failed_cursor,failed_store) VALUES(?,?,?,?,0,0,?)`,
			pass.ID, pass.Started, pass.HistoryHead, pass.FailedHead, pass.Store); err != nil {
			return err
		}
	} else {
		pass.ID = c.resume
		err := d.db.QueryRowContext(ctx, `SELECT started,history_head,failed_head,history_cursor,failed_cursor,failed_store
			FROM forget_passes WHERE operation=? AND started>=?`, pass.ID, time.Now().Add(-24*time.Hour).UnixMilli()).
			Scan(&pass.Started, &pass.HistoryHead, &pass.FailedHead, &pass.HistoryCursor, &pass.FailedCursor, &pass.Store)
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("current: bulk forget operation does not exist or expired")
		}
		if err != nil {
			return err
		}
	}
	if pass.FailedCursor < pass.FailedHead && (queue.From(ctx).Failed() == nil || pass.Store != failedCleanupStore(ctx)) {
		return errors.New("current: the failed-job store differs from the saved operation")
	}
	output.Linef("Forget operation %s", pass.ID)
	for range c.chunks {
		var changed, skipped int
		var err error
		switch {
		case pass.HistoryCursor < pass.HistoryHead:
			changed, skipped, err = d.forgetHistoryChunk(ctx, &pass)
		case pass.FailedCursor < pass.FailedHead:
			changed, err = d.forgetFailedChunk(ctx, &pass)
		default:
			output.Line("Forget operation complete.")
			return nil
		}
		if err != nil {
			return fmt.Errorf("current: forget operation %s interrupted: %w", pass.ID, err)
		}
		output.Linef("Removed %d records. Skipped %d changed or unfinished histories.", changed, skipped)
	}
	if pass.HistoryCursor >= pass.HistoryHead && pass.FailedCursor >= pass.FailedHead {
		output.Line("Forget operation complete.")
	} else {
		output.Linef("Resume with current:forget --all --resume=%s --confirm", pass.ID)
	}
	return nil
}

func (d *Dashboard) forgetHistoryChunk(ctx context.Context, pass *forgetPass) (int, int, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id,job_id FROM attempts a
		WHERE id>? AND id<=? AND observed<=? AND outcome='failed'
			AND NOT EXISTS (SELECT 1 FROM attempts newer WHERE newer.job_id=a.job_id AND newer.id>a.id)
		ORDER BY id LIMIT 50`, pass.HistoryCursor, pass.HistoryHead, pass.Started)
	if err != nil {
		return 0, 0, err
	}
	var items []attempt
	for rows.Next() {
		var a attempt
		if err := rows.Scan(&a.ID, &a.JobID); err != nil {
			rows.Close()
			return 0, 0, err
		}
		items = append(items, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	next := pass.HistoryHead
	removed, skipped := 0, 0
	for _, a := range items {
		err := d.forgetHistory(ctx, a.JobID, a.ID, pass.Started)
		if errors.Is(err, errHistoryChanged) {
			skipped++
		} else if err != nil {
			return removed, skipped, err
		} else {
			removed++
		}
		next = a.ID
	}
	_, err = d.db.ExecContext(ctx, `UPDATE forget_passes SET history_cursor=? WHERE operation=? AND history_cursor<?`, next, pass.ID, next)
	pass.HistoryCursor = next
	return removed, skipped, err
}

func failedCleanupStore(ctx context.Context) string {
	cfg := config.From(ctx)
	name := cfg.Queue.Failed.Connection
	if name == "" {
		name = cfg.Database.Default
	}
	connection := cfg.Database.Connection
	if name != "" {
		connection = cfg.Database.Connections[name]
	}
	dsn := connection.WriteURL
	if dsn == "" {
		dsn = connection.URL
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return ""
	}
	u.User = nil
	query := u.Query()
	u.RawQuery = ""
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q %q %q", name, u.String(), query.Get("search_path"), cfg.App.BasePath, cfg.Queue.Failed.Table)
	return hex.EncodeToString(h.Sum(nil))
}

func failedCleanupTable(ctx context.Context) (*db.Query, context.Context) {
	cfg := config.From(ctx).Queue.Failed
	if cfg.Connection != "" {
		ctx = db.Connection(ctx, cfg.Connection)
	}
	return db.Table(cfg.Table).On(db.From(ctx).Writer()), ctx
}

func failedCleanupTime(ms int64) time.Time {
	// Use a strict second boundary for Laravel SQL stores with second precision.
	return time.UnixMilli(ms).Truncate(time.Second)
}

func (d *Dashboard) forgetFailedChunk(ctx context.Context, pass *forgetPass) (int, error) {
	if queue.From(ctx).Failed() == nil {
		return 0, errors.New("current: the failed-job store is no longer configured")
	}
	table, failedCtx := failedCleanupTable(ctx)
	items, err := table.Select("id", "job_id", "connection", "queue", "failed_at").
		Where("id", ">", pass.FailedCursor).Where("id", "<=", pass.FailedHead).
		Where("failed_at", "<", failedCleanupTime(pass.Started)).OrderBy("id").Limit(50).Get[failureRow](failedCtx)
	if err != nil {
		return 0, err
	}
	next, removed := pass.FailedHead, 0
	for _, row := range items {
		// Laravel Go replaces failures with a new physical row. Keep this
		// pass fenced to the selected generation without reading raw payloads.
		n, err := table.Where("id", "=", row.ID).Where("job_id", "=", row.JobID).
			Where("connection", "=", row.Connection).Where("queue", "=", row.Queue).
			Where("failed_at", "=", row.FailedAt).Delete(failedCtx)
		if err != nil {
			return removed, err
		}
		removed += int(n)
		next = row.ID
	}
	_, err = d.db.ExecContext(ctx, `UPDATE forget_passes SET failed_cursor=? WHERE operation=? AND failed_cursor<?`, next, pass.ID, next)
	pass.FailedCursor = next
	return removed, err
}
