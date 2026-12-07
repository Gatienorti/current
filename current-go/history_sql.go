package current

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	mysql "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
)

type historyDB struct {
	*sql.DB
	dialect string
}

func (d *historyDB) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return d.DB.ExecContext(ctx, sqlDialect(d.dialect, q), args...)
}
func (d *historyDB) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return d.DB.QueryContext(ctx, sqlDialect(d.dialect, q), args...)
}
func (d *historyDB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return d.DB.QueryRowContext(ctx, sqlDialect(d.dialect, q), args...)
}
func (d *historyDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*historyTx, error) {
	tx, err := d.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &historyTx{Tx: tx, dialect: d.dialect}, nil
}
func (d *historyDB) Dialect() string { return d.dialect }

type historyTx struct {
	*sql.Tx
	dialect string
}

func (tx *historyTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return tx.Tx.ExecContext(ctx, sqlDialect(tx.dialect, q), args...)
}
func (tx *historyTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return tx.Tx.QueryRowContext(ctx, sqlDialect(tx.dialect, q), args...)
}
func (tx *historyTx) Dialect() string { return tx.dialect }

// sqlDialect translates only Current's fixed SQL templates. Filter and history
// values are bound as parameters, never included in statement text.
func sqlDialect(dialect, q string) string {
	switch dialect {
	case "pgx":
		if strings.HasPrefix(q, "INSERT OR IGNORE INTO ") {
			q = strings.Replace(q, "INSERT OR IGNORE", "INSERT", 1) + " ON CONFLICT DO NOTHING"
		}
		q = strings.ReplaceAll(q, "coalesce(cast(nullif(started, '') as integer), 0)", "started")
		q = strings.ReplaceAll(q, "SELECT 1 FROM json_each(nullif(a.tags, '')) WHERE value = ?",
			"SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(a.tags, ''), '[]')::jsonb) WHERE value = ?")
		q = strings.ReplaceAll(q, monitoredMembership,
			"EXISTS (SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(a.tags, ''), '[]')::jsonb) WHERE value = mt.tag)")
		q = strings.ReplaceAll(q, "instr(", "strpos(")
		var b strings.Builder
		index := 0
		for _, ch := range q {
			if ch == '?' {
				index++
				b.WriteByte('$')
				b.WriteString(strconv.Itoa(index))
			} else {
				b.WriteRune(ch)
			}
		}
		return b.String()
	case "mysql":
		q = strings.Replace(q, "INSERT OR IGNORE INTO ", "INSERT IGNORE INTO ", 1)
		q = strings.ReplaceAll(q, "coalesce(cast(nullif(started, '') as integer), 0)", "started")
		q = strings.ReplaceAll(q, "connection || ' / ' || queue", "concat(connection, ' / ', queue)")
		q = strings.ReplaceAll(q, "a.job_id || ' ' || a.name || ' ' || a.queue", "concat(a.job_id, ' ', a.name, ' ', a.queue)")
		q = strings.ReplaceAll(q, "(observed / ?) * ?", "(observed DIV ?) * ?")
		q = strings.ReplaceAll(q, "EXISTS (SELECT 1 FROM json_each(nullif(a.tags, '')) WHERE value = ?)",
			"JSON_CONTAINS(COALESCE(NULLIF(a.tags, ''), '[]'), JSON_QUOTE(?))")
		q = strings.ReplaceAll(q, monitoredMembership,
			"JSON_CONTAINS(COALESCE(NULLIF(a.tags, ''), '[]'), JSON_QUOTE(mt.tag))")
		if index := strings.Index(q, " ON CONFLICT("); index >= 0 {
			end := strings.Index(q[index:], ") DO UPDATE SET ")
			if end >= 0 {
				updates := q[index+end+len(") DO UPDATE SET "):]
				if strings.Contains(updates, "WHERE excluded.observed>=cleared_enqueues.observed") ||
					strings.Contains(updates, "WHERE excluded.observed>=metrics_reset.observed") {
					updates = "observed=GREATEST(VALUES(observed),observed)"
				} else if strings.Contains(updates, "WHERE excluded.observed >= queue_enqueues.observed") {
					updates = "available=IF(VALUES(observed)>=observed,VALUES(available),available),observed=GREATEST(VALUES(observed),observed)"
				} else {
					// Column names in this conversion are from fixed projection statements.
					for _, field := range []string{"observed", "args", "metadata", "token", "name", "connection", "queue", "tags", "settings", "failure"} {
						updates = strings.ReplaceAll(updates, "excluded."+field, "VALUES("+field+")")
					}
					updates = strings.ReplaceAll(updates, "job_contexts.", "")
				}
				q = q[:index] + " ON DUPLICATE KEY UPDATE " + updates
			}
		}
		return q
	default:
		return q
	}
}

const serverSchema = `
CREATE TABLE IF NOT EXISTS attempts (
	id IDENTITY, job_id VARCHAR(100) NOT NULL, name TEXT NOT NULL, connection VARCHAR(100) NOT NULL,
	queue VARCHAR(100) NOT NULL, attempt BIGINT NOT NULL, outcome VARCHAR(32) NOT NULL,
	duration BIGINT NOT NULL, observed BIGINT NOT NULL, args TEXT NOT NULL,
	metadata TEXT NOT NULL, failure TEXT NOT NULL, settings TEXT NOT NULL, started BIGINT NOT NULL, tags TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS queue_enqueues (
	job_id VARCHAR(100) NOT NULL, connection VARCHAR(100) NOT NULL, queue VARCHAR(100) NOT NULL,
	name TEXT NOT NULL, observed BIGINT NOT NULL, available BIGINT NOT NULL, PRIMARY KEY(job_id,connection,queue)
);
CREATE TABLE IF NOT EXISTS forgotten_history (
	job_id VARCHAR(100) PRIMARY KEY, through_time BIGINT NOT NULL, expires BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS forget_passes (
	operation VARCHAR(100) PRIMARY KEY, started BIGINT NOT NULL,
	history_head BIGINT NOT NULL, failed_head BIGINT NOT NULL,
	history_cursor BIGINT NOT NULL, failed_cursor BIGINT NOT NULL, failed_store VARCHAR(64) NOT NULL
);
CREATE TABLE IF NOT EXISTS metrics_reset (
 slot INTEGER PRIMARY KEY, observed BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS cleared_enqueues (
	job_id VARCHAR(100) NOT NULL, connection VARCHAR(100) NOT NULL, queue VARCHAR(100) NOT NULL, observed BIGINT NOT NULL,
	PRIMARY KEY(job_id,connection,queue)
);
CREATE TABLE IF NOT EXISTS monitored_tags (
	slot BIGINT PRIMARY KEY, tag VARCHAR(120) NOT NULL UNIQUE, since BIGINT NOT NULL, days BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS retained_attempts (
	observation BIGINT NOT NULL, tag VARCHAR(120) NOT NULL, expires BIGINT NOT NULL, PRIMARY KEY(observation,tag)
);
CREATE TABLE IF NOT EXISTS wait_alerts (
	connection VARCHAR(100) NOT NULL, queue VARCHAR(100) NOT NULL, next_at BIGINT NOT NULL, PRIMARY KEY(connection,queue)
);
CREATE TABLE IF NOT EXISTS retry_events (
	fingerprint VARCHAR(100) PRIMARY KEY, job_id VARCHAR(100) NOT NULL, connection VARCHAR(100) NOT NULL, queue VARCHAR(100) NOT NULL,
	observed BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS retry_claims (fingerprint VARCHAR(100) PRIMARY KEY, claimed BIGINT NOT NULL);
CREATE TABLE IF NOT EXISTS workers (
	id VARCHAR(100) PRIMARY KEY, pid BIGINT NOT NULL, connection VARCHAR(100) NOT NULL,
	queues TEXT NOT NULL, observed BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS telemetry_receipts (packet VARCHAR(100) PRIMARY KEY, observed BIGINT NOT NULL);
CREATE TABLE IF NOT EXISTS activity (
	id IDENTITY, kind VARCHAR(32) NOT NULL, label TEXT NOT NULL, result TEXT NOT NULL,
	status BIGINT NOT NULL, duration BIGINT NOT NULL, observed BIGINT NOT NULL,
	job_id VARCHAR(100) NOT NULL, group_key VARCHAR(100) NOT NULL, snapshot TEXT NOT NULL, metadata TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS job_contexts (
	owner VARCHAR(100) NOT NULL, job_id VARCHAR(100) NOT NULL, attempt BIGINT NOT NULL, observed BIGINT NOT NULL,
	args TEXT NOT NULL, metadata TEXT NOT NULL, failure TEXT NOT NULL DEFAULT (''),
	token VARCHAR(100) NOT NULL DEFAULT '', name VARCHAR(200) NOT NULL DEFAULT '',
	connection VARCHAR(100) NOT NULL DEFAULT '', queue VARCHAR(100) NOT NULL DEFAULT '',
	settings TEXT NOT NULL DEFAULT (''), tags TEXT NOT NULL DEFAULT (''), stage VARCHAR(32) NOT NULL DEFAULT 'start',
	PRIMARY KEY(owner,job_id,attempt)
);
CREATE TABLE IF NOT EXISTS steps (
	id IDENTITY, owner VARCHAR(100) NOT NULL, job_id VARCHAR(100) NOT NULL, attempt BIGINT NOT NULL,
	started BIGINT NOT NULL, name TEXT NOT NULL, outcome VARCHAR(32) NOT NULL, duration BIGINT NOT NULL,
	source TEXT NOT NULL, token VARCHAR(100) NOT NULL, observation BIGINT
);
`

var serverIndexes = []struct{ table, name, columns string }{
	{"attempts", "attempts_job", "job_id, id DESC"},
	{"attempts", "attempts_route_latest", "job_id, connection, queue, id DESC, observed"},
	{"attempts", "attempts_time", "observed"},
	{"forgotten_history", "forgotten_history_expiry", "expires"},
	{"attempts", "attempts_failures", "outcome,observed"},
	{"queue_enqueues", "queue_enqueues_time", "observed DESC"},
	{"retry_claims", "retry_claims_time", "claimed"},
	{"retry_events", "retry_events_job", "job_id,connection,queue,observed"},
	{"retry_events", "retry_events_time", "observed"},
	{"retained_attempts", "retained_attempts_tag", "tag,expires,observation"},
	{"retained_attempts", "retained_attempts_expiry", "expires"},
	{"workers", "workers_time", "observed"},
	{"telemetry_receipts", "telemetry_receipts_time", "observed"},
	{"activity", "activity_recent", "kind,id DESC"},
	{"activity", "activity_time", "observed"},
	{"activity", "activity_job", "job_id,id DESC"},
	{"job_contexts", "job_contexts_started", "observed DESC"},
	{"job_contexts", "job_contexts_route", "job_id,connection,queue,observed"},
	{"steps", "steps_pending", "token,observation"},
	{"steps", "steps_observation", "observation,started,id"},
}

func openServerHistory(driver, dsn string) (*historyDB, error) {
	if driver == "postgres" {
		driver = "pgx"
	}
	if (driver != "pgx" && driver != "mysql") || dsn == "" {
		return nil, errors.New("current: unsupported SQL history driver or missing connection")
	}
	raw, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, errors.New("current: invalid SQL history connection configuration")
	}
	raw.SetMaxOpenConns(4)
	raw.SetMaxIdleConns(2)
	raw.SetConnMaxLifetime(20 * time.Minute)
	d := &historyDB{DB: raw, dialect: driver}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := d.initializeServer(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("current: initialize dedicated %s history: %w", driver, err)
	}
	return d, nil
}

func (d *historyDB) initializeServer(ctx context.Context) error {
	var executor sqlWriter
	indexPrefix := "CREATE INDEX IF NOT EXISTS "
	identity := "BIGSERIAL PRIMARY KEY"
	if d.dialect == "pgx" {
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(27393331196725)"); err != nil {
			return err
		}
		executor = tx
		if err := createServerSchema(ctx, executor, identity, indexPrefix, false); err != nil {
			return err
		}
		return tx.Commit()
	}

	// MySQL DDL implicitly commits. Keep the schema lock on a pinned session.
	conn, err := d.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var locked int
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(CONCAT('current-schema-', LEFT(SHA2(DATABASE(),256),32)),4)").Scan(&locked); err != nil {
		return err
	}
	if locked != 1 {
		return errors.New("current: SQL history schema lock unavailable")
	}
	defer func() {
		done, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, _ = conn.ExecContext(done, "SELECT RELEASE_LOCK(CONCAT('current-schema-', LEFT(SHA2(DATABASE(),256),32)))")
	}()
	return createServerSchema(ctx, conn, "BIGINT AUTO_INCREMENT PRIMARY KEY", "CREATE INDEX ", true)
}

func createServerSchema(ctx context.Context, w sqlWriter, identity, indexPrefix string, isMySQL bool) error {
	for _, statement := range strings.Split(strings.ReplaceAll(serverSchema, "IDENTITY", identity), ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if isMySQL {
			statement += " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin"
		}
		if _, err := w.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	for _, idx := range serverIndexes {
		_, err := w.ExecContext(ctx, indexPrefix+idx.name+" ON "+idx.table+"("+idx.columns+")")
		if isMySQL {
			var mysqlErr *mysql.MySQLError
			if errors.As(err, &mysqlErr) && mysqlErr.Number == 1061 {
				continue
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
