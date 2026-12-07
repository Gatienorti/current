package current

import (
	"context"
	"errors"
	"time"

	"go.laravel.com/console"
	"go.laravel.com/queue"
)

type WaitAlertOptions struct {
	Thresholds map[QueueRoute]time.Duration
	Cooldown   time.Duration
	Notify     func(context.Context, QueueWaitAlert) error
}

type QueueWaitAlert struct {
	Route           QueueRoute
	Wait, Threshold time.Duration
	Pending         int64
}

func (o *WaitAlertOptions) validate() error {
	if len(o.Thresholds) == 0 || len(o.Thresholds) > 100 || o.Notify == nil ||
		o.Cooldown < time.Minute || o.Cooldown > 24*time.Hour {
		return errors.New("current: invalid queue wait alert configuration")
	}
	for route, duration := range o.Thresholds {
		if !route.supportsControl() || duration < time.Second || duration > 7*24*time.Hour {
			return errors.New("current: invalid queue wait alert threshold")
		}
	}
	return nil
}

type checkWaitCommand struct{ d *Dashboard }

func (*checkWaitCommand) Name() string        { return "current:check-waits" }
func (*checkWaitCommand) Description() string { return "Check queue wait alert thresholds" }
func (c *checkWaitCommand) Run(ctx context.Context, _ *console.Console) error {
	return c.d.checkWaits(ctx)
}

func (d *Dashboard) checkWaits(parent context.Context) error {
	opts := d.options.WaitAlerts
	var hadError bool
	for route, threshold := range opts.Thresholds {
		ctx, cancel := context.WithTimeout(parent, 250*time.Millisecond)
		sizes, available, err := queue.From(ctx).Sizes(ctx, route.Connection, route.Queue)
		cancel()
		if err != nil || !available {
			hadError = true
			continue
		}
		wait := time.Since(sizes.OldestPending)
		if sizes.Pending <= 0 || sizes.OldestPending.IsZero() || wait < threshold {
			continue
		}
		if err := d.notifyWait(parent, QueueWaitAlert{Route: route, Wait: wait, Threshold: threshold, Pending: sizes.Pending}); err != nil {
			hadError = true
		}
	}
	if hadError {
		return errors.New("current: some queue wait checks could not complete")
	}
	return nil
}

func (d *Dashboard) notifyWait(parent context.Context, alert QueueWaitAlert) error {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	route := alert.Route
	if _, err := d.db.ExecContext(ctx, `INSERT OR IGNORE INTO wait_alerts(connection,queue,next_at) VALUES(?,?,0)`, route.Connection, route.Queue); err != nil {
		return err
	}
	now := time.Now()
	until := now.Add(d.options.WaitAlerts.Cooldown).UnixMilli()
	result, err := d.db.ExecContext(ctx, `UPDATE wait_alerts SET next_at=? WHERE connection=? AND queue=? AND next_at<=?`,
		until, route.Connection, route.Queue, now.UnixMilli())
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		return err
	}
	// Keep the cooldown on callback failure. The delivery may have succeeded
	// even when the application cannot confirm its response.
	return d.options.WaitAlerts.Notify(ctx, alert)
}
