package current

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

type QueueAction string

const (
	PauseQueue    QueueAction = "pause"
	ContinueQueue QueueAction = "continue"
)

var queueArgument = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$`)

func (r QueueRoute) supportsControl() bool {
	return queueArgument.MatchString(r.Connection) && queueArgument.MatchString(r.Queue)
}

// LaravelQueueOperator delegates pause and continue to the application's
// built-in Laravel commands. The app must be fully initialized before use.
func LaravelQueueOperator(app *laravel.App) func(context.Context, QueueAction, QueueRoute) error {
	return func(ctx context.Context, action QueueAction, route QueueRoute) error {
		if app == nil || !route.supportsControl() {
			return errors.New("current: invalid queue control configuration")
		}
		switch action {
		case PauseQueue, ContinueQueue:
		default:
			return errors.New("current: invalid queue control action")
		}
		switch cache.From(ctx).Store().(type) {
		case *cache.MemoryStore, cache.DiscardStore, *cache.DiscardStore:
			return errors.New("current: queue controls require shared cache")
		}
		return app.Call(ctx, console.New(nil, io.Discard, io.Discard), "queue:"+string(action), route.Connection+":"+route.Queue)
	}
}

func (d *Dashboard) controlToken(r *web.Request) string {
	if d.options.QueueOperator == nil || d.options.AuthorizeQueueControl == nil ||
		!r.HasSession() || !d.options.AuthorizeQueueControl(r) {
		return ""
	}
	return r.Session().Token()
}

func (d *Dashboard) queueControl(r *web.Request) *web.Response {
	token := d.controlToken(r)
	if token == "" {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	var form struct {
		Token      string      `json:"_token"`
		Action     QueueAction `json:"action"`
		Connection string      `json:"connection"`
		Queue      string      `json:"queue"`
	}
	if err := r.BindInto(&form); err != nil || form.Token == "" ||
		subtle.ConstantTimeCompare([]byte(token), []byte(form.Token)) != 1 {
		return web.Text("Invalid CSRF token. Reload the queue page.").WithStatus(http.StatusForbidden)
	}
	if form.Action != PauseQueue && form.Action != ContinueQueue {
		return web.Text("Unsupported queue action.").WithStatus(http.StatusBadRequest)
	}
	route := QueueRoute{form.Connection, form.Queue}
	if !route.supportsControl() {
		return notFound()
	}
	routes := d.declaredRoutes(config.From(r))
	if _, declared := routes[route]; !declared {
		return notFound()
	}

	ctx, cancel := context.WithTimeout(r, 2*time.Second)
	defer cancel()
	if err := d.options.QueueOperator(ctx, form.Action, route); err != nil {
		return web.Text("Could not confirm the queue control request. Check the shared cache and worker configuration.").
			WithStatus(http.StatusBadGateway)
	}
	if form.Action == PauseQueue {
		r.Session().Flash("current.queue.notice", "Pause signal sent.")
	} else {
		r.Session().Flash("current.queue.notice", "Continue signal sent.")
	}
	return web.Redirect("/current/queues").WithStatus(http.StatusSeeOther)
}

func (d *Dashboard) batchControlToken(r *web.Request) string {
	if d.options.AuthorizeQueueControl == nil || !r.HasSession() || !d.options.AuthorizeQueueControl(r) {
		return ""
	}
	return r.Session().Token()
}

func (d *Dashboard) cancelBatch(r *web.Request) *web.Response {
	token := d.batchControlToken(r)
	var form struct {
		Token string `json:"_token"`
	}
	if token == "" || r.BindInto(&form) != nil || subtle.ConstantTimeCompare([]byte(token), []byte(form.Token)) != 1 {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	id := r.PathValue("id")
	// Laravel's batch IDs are generated token strings, never path fragments.
	if !queueArgument.MatchString(id) {
		return notFound()
	}
	batch, found, err := queue.FindBatch(r, queue.BatchID(id))
	if err != nil {
		return unavailable()
	}
	if !found {
		return notFound()
	}
	if !batch.Finished() && !batch.Cancelled() {
		if err := queue.CancelBatch(r, batch.ID); err != nil {
			return unavailable()
		}
	}
	return web.Redirect("/current/batches/" + id).WithStatus(http.StatusSeeOther)
}
