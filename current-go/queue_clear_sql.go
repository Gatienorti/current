package current

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/db"
)

const sqlClearReceipts = "current_queue_clear_receipts"
const sqlClearSelection = "current_queue_clear_selection"
const clearReceiptRetention = 8 * 24 * time.Hour

var errClearOperation = errors.New("current: queue clear operation unavailable or out of scope")

type sqlClearReceipt struct {
	Page     int
	Scope    string
	Observed int64
	Removed  int64
	JobIDs   string `db:"job_ids"`
}

type queueClearRow struct {
	ID       int64
	Attempts int
	Payload  string
}

// The application writer owns this outbox. Its inserts and queue deletions
// commit together even when Current uses a different history database.
func prepareSQLClear(ctx context.Context) error {
	writer := db.From(ctx).Writer()
	for _, table := range []struct{ name, ddl string }{
		{sqlClearReceipts, `CREATE TABLE IF NOT EXISTS current_queue_clear_receipts (
   operation VARCHAR(26) NOT NULL, page INTEGER NOT NULL, scope VARCHAR(64) NOT NULL,
   observed BIGINT NOT NULL, removed BIGINT NOT NULL, job_ids TEXT NOT NULL,
   PRIMARY KEY (operation, page))`},
		{sqlClearSelection, `CREATE TABLE IF NOT EXISTS current_queue_clear_selection (
   operation VARCHAR(26) NOT NULL, job_row BIGINT NOT NULL, attempts INTEGER NOT NULL,
   PRIMARY KEY (operation, job_row))`},
	} {
		has, err := writer.Schema().HasTable(ctx, table.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if writer.Dialect() == db.MySQL || writer.Dialect() == db.MariaDB {
			table.ddl += " ENGINE=InnoDB"
		}
		if _, err := writer.Exec(ctx, table.ddl); err != nil {
			return err
		}
	}
	return nil
}

func sqlClearRows(ctx context.Context, operation string) *db.Query {
	return db.Table(sqlClearReceipts).On(db.From(ctx).Writer()).Where("operation", "=", operation)
}

func sqlClearScope(route QueueRoute, conn config.QueueConnection) string {
	scope := sha256.Sum256([]byte(route.Connection + "\x00" + route.Queue + "\x00" + conn.Connection + "\x00" + conn.Table))
	return hex.EncodeToString(scope[:])
}

func pendingSQLClear(ctx context.Context, route QueueRoute, conn config.QueueConnection) string {
	if conn.Connection != "" {
		ctx = db.Connection(ctx, conn.Connection)
	}
	writer := db.From(ctx).Writer()
	has, err := writer.Schema().HasTable(ctx, sqlClearReceipts)
	if err != nil || !has {
		return ""
	}
	ids, err := db.Table(sqlClearReceipts).On(writer).Where("scope", "=", sqlClearScope(route, conn)).
		Where("page", ">", 0).OrderByDesc("observed").Limit(1).Pluck[string](ctx, "operation")
	if err != nil || len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func (d *Dashboard) clearDatabaseWaiting(ctx context.Context, route QueueRoute, conn config.QueueConnection, operation string, resume bool) (clearResult, error) {
	if conn.Table == "" {
		return clearResult{}, errClearOperation
	}
	if conn.Connection != "" {
		ctx = db.Connection(ctx, conn.Connection)
	}
	key := sqlClearScope(route, conn)
	if err := prepareSQLClear(ctx); err != nil {
		return clearResult{}, err
	}
	if !resume {
		if err := snapshotSQLClear(ctx, route.Queue, conn.Table, operation, key); err != nil {
			return clearResult{}, err
		}
	}
	headers, err := sqlClearRows(ctx, operation).Where("page", "=", 0).Limit(1).Get[sqlClearReceipt](ctx)
	if err != nil {
		return clearResult{}, err
	}
	if len(headers) == 0 || headers[0].Scope != key {
		return clearResult{}, errClearOperation
	}
	header := headers[0]
	pages, err := sqlClearRows(ctx, operation).Where("page", ">", 0).OrderBy("page").Limit(21).Get[sqlClearReceipt](ctx)
	if err != nil {
		return clearResult{}, err
	}
	for _, page := range pages[:min(len(pages), 20)] {
		var ids []string
		if err := json.Unmarshal([]byte(page.JobIDs), &ids); err != nil {
			return clearResult{}, err
		}
		if err := d.projectCleared(ctx, route, header.Observed, ids); err != nil {
			return clearResult{}, err
		}
		// A lost acknowledgment only causes the same tombstones to be replayed.
		if _, err := sqlClearRows(ctx, operation).Where("page", "=", page.Page).Delete(ctx); err != nil {
			return clearResult{}, err
		}
	}
	return clearResult{Removed: header.Removed, More: len(pages) > 20}, nil
}

func snapshotSQLClear(ctx context.Context, queue, table, operation, scope string) error {
	return db.Transaction(ctx, func(txctx context.Context) error {
		writer := db.From(txctx).Writer()
		receipts := sqlClearRows(txctx, operation)
		at := time.Now().UnixMilli()
		created, err := receipts.InsertOrIgnore(txctx, db.Values{
			"operation": operation, "page": 0, "scope": scope, "observed": at, "removed": 0, "job_ids": "",
		})
		if err != nil || created == 0 {
			return err
		}
		waiting := func() *db.Query {
			return db.Table(table).On(writer).Where("queue", "=", queue).WhereNull("reserved_at")
		}
		selection := db.Table(sqlClearSelection).On(writer).Where("operation", "=", operation)
		// Select one statement snapshot. A later release or newly available retry
		// must not become an extra candidate while earlier pages are deleted.
		if _, err := selection.InsertUsing(txctx, []string{"operation", "job_row", "attempts"},
			waiting().SelectRaw("?", operation).Select("id", "attempts")); err != nil {
			return err
		}
		var after, removed int64
		for page := 1; ; page++ {
			picked, err := selection.Select("job_row as id", "attempts").Where("job_row", ">", after).
				OrderBy("job_row").Limit(clearPageSize).Get[struct {
				ID       int64
				Attempts int
			}](txctx)
			if err != nil {
				return err
			}
			if len(picked) == 0 {
				break
			}
			ids := make([]int64, 0, len(picked))
			attempts := make(map[int64]int, len(picked))
			for _, item := range picked {
				ids = append(ids, item.ID)
				attempts[item.ID] = item.Attempts
			}
			after = picked[len(picked)-1].ID
			q := waiting().Select("id", "payload", "attempts").WhereIn("id", ids).OrderBy("id")
			if writer.Dialect() != db.SQLite {
				q = q.LockForUpdate()
			}
			rows, err := q.Get[queueClearRow](txctx)
			if err != nil {
				return err
			}
			rowIDs := make([]int64, 0, len(rows))
			var jobs []string
			for _, row := range rows {
				if row.Attempts != attempts[row.ID] {
					continue
				}
				rowIDs = append(rowIDs, row.ID)
				if payload, ok := envelope([]byte(row.Payload)); ok {
					jobs = append(jobs, payload.ID)
				}
			}
			if len(rowIDs) == 0 {
				continue
			}

			count, err := waiting().WhereIn("id", rowIDs).Delete(txctx)
			if err != nil {
				return err
			}
			if count != int64(len(rows)) {
				return errors.New("current: waiting queue changed while clearing")
			}
			if len(jobs) > 0 {
				raw, err := json.Marshal(jobs)
				if err != nil {
					return err
				}
				if err := receipts.Insert(txctx, db.Values{
					"operation": operation, "page": page, "scope": scope, "observed": at, "removed": 0, "job_ids": string(raw),
				}); err != nil {
					return err
				}
			}
			removed += count
		}
		if _, err := selection.Delete(txctx); err != nil {
			return err
		}
		_, err = receipts.Where("page", "=", 0).Update(txctx, db.Values{"removed": removed})
		return err
	})
}

// Scheduled history pruning removes receipts only after the observations
// they could reconcile have also expired.
func pruneSQLClearReceipts(ctx context.Context, now time.Time) error {
	cfg := config.From(ctx).Queue
	databases := map[string]bool{}
	for _, conn := range cfg.Connections {
		if conn.Driver != "database" || databases[conn.Connection] {
			continue
		}
		databases[conn.Connection] = true
		target := ctx
		if conn.Connection != "" {
			target = db.Connection(ctx, conn.Connection)
		}
		writer := db.From(target).Writer()
		has, err := writer.Schema().HasTable(target, sqlClearReceipts)
		if err != nil {
			return err
		}
		if has {
			query := db.Table(sqlClearReceipts).On(writer).Where("observed", "<", now.Add(-clearReceiptRetention).UnixMilli())
			if _, err := query.Delete(target); err != nil {
				return err
			}
		}
	}
	return nil
}
