package tests

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	current "github.com/Gatienorti/current/current-go"
	laravel "go.laravel.com"
	"go.laravel.com/broadcast"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func TestActivityReportsApprovedObservationsWithoutSecrets(t *testing.T) {
	dir := t.TempDir()
	dashboard, err := current.Open(current.Options{
		HistoryPath: filepath.Join(dir, "history.sqlite"),
		Authorize:   func(*web.Request) *web.Response { return nil },
		Webhooks:    true, Broadcasts: true,
		WebhookRoutes: map[string]string{"test.approved-hook": "Named receipt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dashboard.Close() })
	cfg := config.Default()
	cfg.App.BasePath, cfg.App.URL = dir, "http://127.0.0.1"
	cfg.App.Key = "0123456789abcdef0123456789abcdef"
	app, err := laravel.New(laravel.Options{
		Config: cfg, Packages: []laravel.Package{dashboard},
		Routes: laravel.Routes{API: func(router *routing.Router, _ *config.Config) {
			router.Post("/named-hook", func(r *web.Request) *web.Response {
				current.WebhookSnapshot(r, map[string]string{"event": "invoice.paid", "token": "private-named-secret"}, nil)
				return web.Abort(422)
			}).Name("test.approved-hook")
		}, Bare: func(router *routing.Router, _ *config.Config) {
			router.Post("/hook", func(r *web.Request) *web.Response {
				current.LinkWebhook(r, "logged-job", "private-account-token")
				return web.Abort(422)
			}).Middleware(dashboard.IncomingWebhook("Payment receipt"))
			router.Post("/channel", func(*web.Request) *web.Response { return web.Abort(403) }).
				Middleware(dashboard.BroadcastAuthorization())
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	server := httptest.NewServer(app)
	t.Cleanup(server.Close)
	request := func(method, path string) (string, int) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body), res.StatusCode
	}
	for range 2 {
		if _, status := request("POST", "/hook"); status != 422 {
			t.Fatalf("hook returned %d", status)
		}
	}
	if _, status := request("POST", "/channel"); status != 403 {
		t.Fatalf("channel auth returned %d", status)
	}
	approved, err := url.Parse(server.URL + "/hook")
	if err != nil {
		t.Fatal(err)
	}
	transport := dashboard.WebhookTransport(http.DefaultTransport, approved, "Approved destination")
	for _, path := range []string{"/hook?key=private-query-token", "/unapproved"} {
		req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	sentinel := &broadcast.RejectedError{Status: http.StatusTooManyRequests, Err: errors.New("private-broadcast-error")}
	if err := dashboard.Broadcast(t.Context(), "Order updated", func(context.Context) error { return sentinel }); err != sentinel {
		t.Fatalf("wrapped broadcast changed original error: %v", err)
	}
	broadcastPage, status := request("GET", "/current/broadcasts?outcome=failed")
	if status != http.StatusOK || !strings.Contains(broadcastPage, "429") || strings.Contains(broadcastPage, "private-broadcast-error") {
		t.Fatalf("provider status or redaction missing: %d %s", status, broadcastPage)
	}
	for _, test := range []struct {
		path, text string
		count      int
	}{
		{"/current/webhooks", "Payment receipt", 3},
		{"/current/webhooks?direction=outgoing", "Approved destination", 1},
		{"/current/broadcasts", "Order updated", 1},
		{"/current/broadcasts?direction=authorization", "Channel authorization", 1},
	} {
		body, status := request("GET", test.path)
		if status != 200 || strings.Count(body, test.text) != test.count || strings.Contains(body, "private-") {
			t.Fatalf("%s: got %d, body %s", test.path, status, body)
		}
	}
	if _, status := request("POST", "/api/named-hook"); status != 422 {
		t.Fatalf("named hook returned %d", status)
	}
	body, status := request("GET", "/current/webhooks?q=Named+receipt&outcome=failed")
	named := regexp.MustCompile(`href="(/current/webhooks/[0-9]+)"[^>]*>Named receipt`).FindStringSubmatch(body)
	if status != 200 || len(named) != 2 {
		t.Fatalf("named receipt unavailable: %d %s", status, body)
	}
	detail, status := request("GET", named[1])
	if status != 200 || !strings.Contains(detail, "invoice.paid") || strings.Contains(detail, "private-named-secret") {
		t.Fatalf("named receipt snapshot: %d %s", status, detail)
	}
	body, _ = request("GET", "/current/webhooks")
	group := regexp.MustCompile(`/current/webhooks\?group=([a-f0-9]{64})`).FindStringSubmatch(body)
	if len(group) != 2 || !strings.Contains(body, "/current/jobs/logged-job") {
		t.Fatal("missing explicit links")
	}
	body, _ = request("GET", "/current/webhooks?group="+group[1])
	if strings.Count(body, "Payment receipt") != 3 {
		t.Fatal("receipt retry group did not resolve")
	}
}
