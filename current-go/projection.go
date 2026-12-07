package current

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

type observation struct {
	Kind       string `json:"kind"`
	Owner      string `json:"owner,omitempty"`
	JobID      string `json:"id,omitempty"`
	Connection string `json:"connection,omitempty"`
	Queue      string `json:"queue,omitempty"`
	Name       string `json:"name,omitempty"`
	Attempt    int    `json:"attempt,omitempty"`
	At         int64  `json:"at"`
	Available  int64  `json:"available,omitempty"`
	Args       string `json:"args,omitempty"`
	Metadata   string `json:"metadata,omitempty"`
	Token      string `json:"token,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Duration   int64  `json:"duration,omitempty"`
	Source     string `json:"source,omitempty"`
	Failure    string `json:"failure,omitempty"`
	Settings   string `json:"settings,omitempty"`
	Tags       string `json:"tags,omitempty"`
}

func (d *Dashboard) submit(ctx context.Context, events ...observation) {
	if len(events) == 0 {
		return
	}
	if d.options.Async != nil {
		d.publish(ctx, events)
		return
	}
	d.record(ctx, func(ctx context.Context) error {
		if len(events) == 1 && events[0].Kind != "settled" {
			return d.project(ctx, d.db, events[0])
		}
		if events[0].Kind == "enqueue" {
			return projectEnqueues(ctx, d.db, events)
		}
		tx, err := d.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, event := range events {
			if err := d.project(ctx, tx, event); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

type sqlWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func projectEnqueues(ctx context.Context, w sqlWriter, events []observation) error {
	values := make([]any, 0, len(events)*6)
	for _, e := range events {
		values = append(values, e.JobID, e.Connection, e.Queue, e.Name, e.At, e.Available)
	}
	_, err := w.ExecContext(ctx, `INSERT INTO queue_enqueues(job_id, connection, queue, name, observed, available) VALUES `+
		strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?),", len(events)), ",")+
		` ON CONFLICT(job_id,connection,queue) DO UPDATE SET observed=excluded.observed,available=excluded.available
		WHERE excluded.observed >= queue_enqueues.observed`, values...)
	return err
}

func (d *Dashboard) project(ctx context.Context, w sqlWriter, e observation) error {
	var query string
	var args []any
	if e.JobID != "" && e.Kind != "settled" && e.Kind != "enqueue" {
		reader, ok := w.(interface {
			QueryRowContext(context.Context, string, ...any) *sql.Row
		})
		if ok {
			var forgotten bool
			err := reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM forgotten_history WHERE job_id=? AND through_time>=?)`, e.JobID, e.At).Scan(&forgotten)
			if err != nil || forgotten {
				return err
			}
		}
	}
	switch e.Kind {
	case "enqueue":
		return projectEnqueues(ctx, w, []observation{e})
	case "retry":
		query = `INSERT OR IGNORE INTO retry_events(fingerprint,job_id,connection,queue,observed) VALUES(?,?,?,?,?)`
		args = []any{e.Token, e.JobID, e.Connection, e.Queue, e.At}
	case "clear":
		query = `DELETE FROM queue_enqueues WHERE connection=? AND queue=? AND observed <= ?`
		args = []any{e.Connection, e.Queue, e.At}
	case "reservation":
		query = `INSERT INTO job_contexts(owner,job_id,attempt,observed,args,metadata,token,name,connection,queue,stage,tags)
			VALUES(?,?,?,?,?,'',?,?,?,?,'reservation',?) ON CONFLICT(owner,job_id,attempt) DO UPDATE SET observed=excluded.observed,args=excluded.args,metadata='',token=excluded.token,name=excluded.name,
			    connection=excluded.connection,queue=excluded.queue,stage='reservation',tags=excluded.tags,settings='',failure=''`
		args = []any{e.Owner, e.JobID, e.Attempt, e.At, e.Args, e.Token, e.Name, e.Connection, e.Queue, e.Tags}
	case "start":
		query = `INSERT INTO job_contexts(owner,job_id,attempt,observed,args,metadata,token,name,connection,queue,settings,tags)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(owner,job_id,attempt) DO UPDATE SET observed=excluded.observed,args=coalesce(nullif(excluded.args,''),job_contexts.args),
			    metadata=coalesce(nullif(excluded.metadata,''),job_contexts.metadata),
			    token=excluded.token,name=excluded.name,connection=excluded.connection,queue=excluded.queue,
			    settings=coalesce(nullif(excluded.settings,''),job_contexts.settings),stage='start',tags=excluded.tags,failure=''`
		args = []any{e.Owner, e.JobID, e.Attempt, e.At, e.Args, e.Metadata, e.Token, e.Name, e.Connection, e.Queue, e.Settings, e.Tags}
	case "step":
		query = `INSERT INTO steps(owner,job_id,attempt,started,name,outcome,duration,source,token)
			SELECT ?,?,?,?,?,?,?,?,? WHERE EXISTS
			(SELECT 1 FROM job_contexts WHERE owner=? AND job_id=? AND attempt=? AND token=?)
			AND (SELECT count(*) FROM steps WHERE token=? AND observation IS NULL)<100`
		args = []any{e.Owner, e.JobID, e.Attempt, e.At, e.Name, e.Outcome, e.Duration, e.Source, e.Token, e.Owner, e.JobID, e.Attempt, e.Token, e.Token}
	case "failure":
		query = `INSERT INTO job_contexts(owner,job_id,attempt,observed,args,metadata,failure)
			VALUES(?,?,?,?,'','',?) ON CONFLICT(owner,job_id,attempt) DO UPDATE SET failure=CASE WHEN job_contexts.failure LIKE '{%' AND excluded.failure NOT LIKE '{%'
				THEN job_contexts.failure ELSE excluded.failure END`
		args = []any{e.Owner, e.JobID, e.Attempt, e.At, e.Failure}
	case "settled":
		return d.settleObservation(ctx, w, e)
	default:
		return errors.New("current: unknown observation")
	}
	_, err := w.ExecContext(ctx, query, args...)
	return err
}

func (d *Dashboard) settleObservation(ctx context.Context, w sqlWriter, e observation) error {
	tx, ok := w.(*historyTx)
	if !ok {
		return errors.New("current: settlement must use a history transaction")
	}
	through, err := historyFence(ctx, tx, e.JobID, e.At)
	if err != nil || through >= e.At {
		return err
	}
	return projectSettlement(ctx, tx, e, d.options.MonitoredTags)
}

// Settlement always runs inside the caller's transaction, including receipt
// insertion and the assignment of just this attempt's recorded steps.
func projectSettlement(ctx context.Context, w sqlWriter, e observation, monitored bool) error {
	query := `INSERT INTO attempts(job_id,name,connection,queue,attempt,outcome,duration,observed,args,metadata,failure,settings,started,tags)
		SELECT ?,?,?,?,?,?,?,?,coalesce(c.args,''),coalesce(c.metadata,''),coalesce(c.failure,''),coalesce(c.settings,''),
		    CASE WHEN c.stage='start' AND c.token<>'' AND c.connection<>'' THEN c.observed ELSE 0 END,coalesce(c.tags,'')
		FROM (SELECT 1) AS seed LEFT JOIN job_contexts c ON (c.owner,c.job_id,c.attempt)=(?,?,?)`
	args := []any{e.JobID, e.Name, e.Connection, e.Queue, e.Attempt, e.Outcome, e.Duration, e.At, e.Owner, e.JobID, e.Attempt}
	var id int64
	var err error
	if pg, ok := w.(interface {
		Dialect() string
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}); ok && pg.Dialect() == "pgx" {
		err = pg.QueryRowContext(ctx, query+" RETURNING id", args...).Scan(&id)
	} else {
		var result sql.Result
		result, err = w.ExecContext(ctx, query, args...)
		if err == nil {
			id, err = result.LastInsertId()
		}
	}
	if err != nil {
		return err
	}
	if monitored {
		if err := retainMonitoredAttempt(ctx, w, id); err != nil {
			return err
		}
	}
	_, err = w.ExecContext(ctx, `UPDATE steps SET observation=? WHERE observation IS NULL AND token=
		(SELECT token FROM job_contexts WHERE (owner,job_id,attempt)=(?,?,?))`, id, e.Owner, e.JobID, e.Attempt)
	if err != nil {
		return err
	}
	_, err = w.ExecContext(ctx, `DELETE FROM job_contexts WHERE (owner,job_id,attempt)=(?,?,?)`, e.Owner, e.JobID, e.Attempt)
	return err
}
