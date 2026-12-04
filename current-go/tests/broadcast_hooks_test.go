package tests

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	current "github.com/Gatienorti/current/current-go"
	laravel "go.laravel.com"
	"go.laravel.com/broadcast"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func TestAutomaticBroadcastObservation(t *testing.T) {
	const providerSecret = "private-provider-signing-value"
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		}
		values := r.URL.Query()
		signature := values.Get("auth_signature")
		values.Del("auth_signature")
		digest := md5.Sum(body)
		mac := hmac.New(sha256.New, []byte(providerSecret))
		_, _ = io.WriteString(mac, r.Method+"\n"+r.URL.Path+"\n"+values.Encode())
		if signature != hex.EncodeToString(mac.Sum(nil)) || values.Get("body_md5") != hex.EncodeToString(digest[:]) {
			t.Error("provider signature or body changed")
			w.WriteHeader(400)
			return
		}
		calls.Add(1)
		if r.Host == "api-mt1.pusher.com" {
			w.WriteHeader(429)
			_, _ = io.WriteString(w, "private-provider-response")
			return
		}
		w.WriteHeader(202)
	}))
	defer provider.Close()
	dir := t.TempDir()
	dashboard, err := current.Open(current.Options{
		HistoryPath: filepath.Join(dir, "history.sqlite"), Authorize: func(*web.Request) *web.Response { return nil },
		AutomaticQueues: []string{"database"}, Broadcasts: true, AutomaticBroadcasts: true, CaptureBroadcastAuthorization: true,
		BroadcastEvents:          map[string]string{"orders.updated": "Orders updated"},
		BroadcastArgumentFields:  map[string][]string{"orders.updated": {"order", "api_token"}},
		BroadcastChannelPatterns: []string{"private-orders.*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dashboard.Close()
	cfg := config.Default()
	cfg.App.BasePath, cfg.App.URL = dir, "http://127.0.0.1"
	cfg.App.Key = "0123456789abcdef0123456789abcdef"
	cfg.Database.URL = "sqlite:" + filepath.Join(dir, "app.sqlite")
	cfg.Queue.Default = "database"
	cfg.Broadcasting.Connection = "reverb"
	cfg.Broadcasting.Connections["reverb"] = config.BroadcastConnection{Driver: "reverb", AppID: "sample", Key: "provider-key", Secret: providerSecret, URL: provider.URL}
	cfg.Broadcasting.Connections["pusher"] = config.BroadcastConnection{Driver: "reverb", AppID: "sample", Key: "provider-key", Secret: providerSecret, URL: "http://api-mt1.pusher.com"}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address == "api-mt1.pusher.com:80" {
			address = provider.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	original := http.DefaultClient
	http.DefaultClient, err = dashboard.BroadcastHTTPClient(&http.Client{Transport: transport}, cfg.Broadcasting)
	if err != nil {
		http.DefaultClient = original
		t.Fatal(err)
	}
	defer func() { http.DefaultClient = original }()
	app, err := laravel.New(laravel.Options{
		Config: cfg, Drivers: []db.Driver{sqlite.Driver}, Packages: []laravel.Package{dashboard},
		Routes: laravel.Routes{Channels: func(routes *routing.Channels) {
			routes.PrivateRequest("orders.{order}", func(*web.Request) (bool, error) { return false, nil })
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	ctx := app.Context(t.Context())
	if err := queue.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	payload := map[string]string{"order": "order-approved", "api_token": "private-api-secret", "ignored": "private-ignored-field"}
	channel := broadcast.Private("orders.customer-123")
	if err := broadcast.SendNow(ctx, channel, "orders.updated", payload); err != nil {
		t.Fatal(err)
	}
	if err := broadcast.SendNow(ctx, channel, "unapproved.event", payload); err != nil {
		t.Fatal(err)
	}
	err = broadcast.Via("pusher").SendNow(ctx, channel, "orders.updated", payload)
	var rejected *broadcast.RejectedError
	if !errors.As(err, &rejected) || rejected.Status != 429 {
		t.Fatalf("Pusher rejection changed: %v", err)
	}
	if err := broadcast.Send(ctx, channel, "orders.updated", payload); err != nil {
		t.Fatal(err)
	}
	worker, err := queue.From(ctx).Worker("database")
	if err != nil {
		t.Fatal(err)
	}
	job, err := worker.Reserve(ctx, []string{"default"})
	if err != nil || job == nil {
		t.Fatalf("queued broadcast reservation: %v", err)
	}
	if result, err := worker.Process(ctx, job); err != nil || result.Outcome != queue.Succeeded {
		t.Fatalf("queued broadcast: %+v %v", result, err)
	}
	if calls.Load() != 4 {
		t.Fatalf("provider called %d times", calls.Load())
	}

	server := httptest.NewServer(app)
	defer server.Close()
	get := func(path string) string {
		t.Helper()
		res, err := server.Client().Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, err := readBody(res)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %d %v", path, res.StatusCode, err)
		}
		for _, secret := range []string{providerSecret, "private-provider-response", "private-api-secret", "private-ignored-field", "customer-123", "auth_signature", "unapproved.event"} {
			if strings.Contains(body, secret) {
				t.Fatalf("unexpected context %q in %s", secret, path)
			}
		}
		return body
	}
	page := get("/current/broadcasts")
	matches := regexp.MustCompile(`href="(/current/broadcasts/[0-9]+)">Orders updated<`).FindAllStringSubmatch(page, -1)
	if len(matches) != 4 || !strings.Contains(page, "429") {
		t.Fatalf("want three provider outcomes and one enqueue: %s", page)
	}
	queued := get(matches[0][1])
	if !strings.Contains(queued, "order-approved") || !strings.Contains(queued, "private-orders.*") ||
		!strings.Contains(queued, "Related job") || !strings.Contains(queued, "queued") {
		t.Fatalf("queued provider context missing: %s", queued)
	}
	forbidden, err := server.Client().PostForm(server.URL+"/broadcasting/auth", url.Values{
		"channel_name": {channel.String()}, "socket_id": {"123.456"},
	})
	if err != nil {
		t.Fatal(err)
	}
	forbidden.Body.Close()
	if forbidden.StatusCode != 419 {
		t.Fatalf("invalid CSRF returned %d", forbidden.StatusCode)
	}
	if page := get("/current/broadcasts?direction=authorization"); !strings.Contains(page, "419") {
		t.Fatalf("authorization rejection not retained: %s", page)
	}
}
