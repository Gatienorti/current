package current

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

type maintenanceRoute struct {
	QueueRoute
	Operation    string
	PendingClear string
	Redis        bool
}

var queueClearOperation = regexp.MustCompile(`^[A-Z2-7]{26}$`)

func (d *Dashboard) maintenanceToken(r *web.Request) string {
	if d.options.AuthorizeMaintenance == nil || !r.HasSession() || !d.options.AuthorizeMaintenance(r) {
		return ""
	}
	return r.Session().Token()
}

func (d *Dashboard) maintenancePage(r *web.Request) *web.Response {
	token := d.maintenanceToken(r)
	if token == "" {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	ctx, cancel := context.WithTimeout(r, time.Second)
	defer cancel()
	cfg := config.From(r)
	routes := d.declaredRoutes(cfg)
	var targets []maintenanceRoute
	for _, route := range sortedRoutes(routes, cfg.Queue.Default) {
		conn := cfg.Queue.Connections[route.Connection]
		driver := conn.Driver
		if route.supportsControl() && (driver == "database" || driver == "redis") {
			target := maintenanceRoute{QueueRoute: route, Operation: rand.Text(), Redis: driver == "redis"}
			if driver == "database" {
				target.PendingClear = pendingSQLClear(ctx, route, conn)
			}
			targets = append(targets, target)
		}
	}
	notice, _ := r.Session().Get("current.maintenance.notice").(string)
	return d.render("maintenance", page{Title: "Maintenance", MaintenanceToken: token, MaintenanceRoutes: targets, ControlNotice: notice})
}

func (d *Dashboard) maintain(r *web.Request) *web.Response {
	var form struct {
		Token      string `json:"_token"`
		Action     string `json:"action"`
		Confirm    string `json:"confirm"`
		Connection string `json:"connection"`
		Queue      string `json:"queue"`
		Operation  string `json:"operation"`
		Days       int    `json:"days"`
	}
	token := d.maintenanceToken(r)
	if token == "" || r.BindInto(&form) != nil || subtle.ConstantTimeCompare([]byte(token), []byte(form.Token)) != 1 {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	ctx, cancel := context.WithTimeout(r, 3*time.Second)
	defer cancel()
	var count int64
	var err error
	switch form.Action {
	case "clear", "resume-clear":
		route := QueueRoute{form.Connection, form.Queue}
		cfg := config.From(r)
		driver := cfg.Queue.Connections[route.Connection].Driver
		_, declared := d.declaredRoutes(cfg)[route]
		if !declared || !route.supportsControl() || (driver != "database" && driver != "redis") {
			return notFound()
		}
		if form.Confirm != route.Connection+":"+route.Queue {
			return web.Text("Type the full queue name to confirm.").WithStatus(http.StatusUnprocessableEntity)
		}
		if form.Operation == "" && !(driver == "database" && form.Action == "resume-clear") {
			form.Operation = rand.Text()
		}
		if !queueClearOperation.MatchString(form.Operation) {
			return web.Text("Invalid clear request.").WithStatus(http.StatusUnprocessableEntity)
		}
		var result clearResult
		result, err = d.clearWaiting(ctx, route, form.Operation, form.Action == "resume-clear")
		count = result.Removed
		if driver == "database" {
			if errors.Is(err, errClearOperation) {
				return web.Text("This clear operation does not match the selected queue or is no longer retained.").WithStatus(http.StatusConflict)
			}
			if err != nil || result.More {
				notice := "Queue clear is unconfirmed. Resume to check the committed snapshot and reconcile Current history."
				status := http.StatusBadGateway
				if err == nil {
					notice = "Queue snapshot committed. Resume to finish reconciling Current history."
					status = http.StatusOK
				}
				return d.render("maintenance", page{Title: "Maintenance", MaintenanceToken: token, ControlNotice: notice,
					MaintenanceRoutes: []maintenanceRoute{{QueueRoute: route, Operation: form.Operation, PendingClear: form.Operation}},
				}).WithStatus(status)
			}
		}
		if err == nil && result.More {
			r.Session().Flash("current.maintenance.notice", "Queue snapshot detached. Resume to finish removing its staged records.")
			return web.Redirect("/current/maintenance").WithStatus(http.StatusSeeOther)
		}
	case "metrics":
		if form.Confirm != "metrics" {
			return web.Text("Type metrics to confirm.").WithStatus(http.StatusUnprocessableEntity)
		}
		if err := d.resetMetrics(ctx); err != nil {
			return unavailable()
		}
		r.Session().Flash("current.maintenance.notice", "Current metrics reset.")
		return web.Redirect("/current/maintenance").WithStatus(http.StatusSeeOther)
	case "failed", "batches", "batches-cancelled", "batches-unfinished":
		if form.Confirm != form.Action || form.Days < 1 || form.Days > 90 {
			return web.Text("Confirm the pruning action and choose 1 to 90 days.").WithStatus(http.StatusUnprocessableEntity)
		}
		before := time.Now().AddDate(0, 0, -form.Days)
		switch form.Action {
		case "failed":
			store := queue.From(ctx).Failed()
			if store == nil {
				return unavailable()
			}
			count, err = store.Flush(ctx, before)
		default:
			kind := queue.PruneFinished
			switch form.Action {
			case "batches-cancelled":
				kind = queue.PruneCancelled
			case "batches-unfinished":
				kind = queue.PruneUnfinished
			}
			count, err = queue.PruneBatches(ctx, before, kind)
		}
	default:
		return web.Text("Unsupported maintenance action.").WithStatus(http.StatusBadRequest)
	}
	if err != nil {
		return web.Text("The maintenance result could not be confirmed. Check the queue or store before retrying.").WithStatus(http.StatusBadGateway)
	}
	r.Session().Flash("current.maintenance.notice", fmt.Sprintf("Removed %d records.", count))
	return web.Redirect("/current/maintenance").WithStatus(http.StatusSeeOther)
}

func (d *Dashboard) forgetFailure(r *web.Request) *web.Response {
	token := d.maintenanceToken(r)
	var form struct {
		Token       string `json:"_token"`
		Fingerprint string `json:"failure"`
		History     string `json:"history"`
	}
	if token == "" || r.BindInto(&form) != nil || subtle.ConstantTimeCompare([]byte(token), []byte(form.Token)) != 1 {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	id := r.PathValue("id")
	if form.History != "" {
		expected, err := strconv.ParseInt(form.History, 10, 64)
		if err != nil || expected <= 0 || !queueArgument.MatchString(id) {
			return notFound()
		}
		err = d.forgetHistory(r, id, expected, time.Now().UnixMilli())
		if errors.Is(err, errHistoryChanged) {
			return web.Text("The failed history changed or has unfinished work.").WithStatus(http.StatusConflict)
		}
		if err != nil {
			return unavailable()
		}
		return web.Redirect("/current/jobs/failed").WithStatus(http.StatusSeeOther)
	}
	expected, found, err := findStoredFailure(r, id)
	if err != nil {
		return unavailable()
	}
	if !found || retryFingerprint(expected) != form.Fingerprint {
		return web.Text("The failed record changed. Reload the job page.").WithStatus(http.StatusConflict)
	}
	rows, err := deleteFailureVersion(r, expected)
	if err != nil {
		return unavailable()
	}
	if rows != 1 {
		return web.Text("The failed record changed. Reload the job page.").WithStatus(http.StatusConflict)
	}
	return web.Redirect("/current/jobs/failed").WithStatus(http.StatusSeeOther)
}

func (d *Dashboard) metricsSince(ctx context.Context) (int64, error) {
	var since int64
	err := d.db.QueryRowContext(ctx, `SELECT coalesce(max(observed), 0) FROM metrics_reset`).Scan(&since)
	return since, err
}

func (d *Dashboard) resetMetrics(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, `INSERT INTO metrics_reset(slot,observed) VALUES(1,?)
  ON CONFLICT(slot) DO UPDATE SET observed=excluded.observed WHERE excluded.observed>=metrics_reset.observed`,
		time.Now().UnixMilli()+1)
	return err
}

type resetMetricsCommand struct {
	dashboard *Dashboard
	confirm   bool
}

func (*resetMetricsCommand) Name() string { return "current:clear-metrics" }
func (*resetMetricsCommand) Description() string {
	return "Reset Current summaries and metrics without deleting job history"
}
func (c *resetMetricsCommand) Flags(flags *flag.FlagSet) {
	flags.BoolVar(&c.confirm, "confirm", false, "Confirm resetting Current metrics")
}
func (c *resetMetricsCommand) Run(ctx context.Context, output *console.Console) error {
	if !c.confirm {
		return fmt.Errorf("current: use --confirm to reset metrics")
	}
	if err := c.dashboard.resetMetrics(ctx); err != nil {
		return err
	}
	output.Line("Current metrics reset.")
	return nil
}
