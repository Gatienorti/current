package current

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/broadcast"
	"go.laravel.com/config"
	"go.laravel.com/queue"
)

const maxBroadcastRequest = 128 << 10

type broadcastEndpoint struct {
	scheme, host, path, key string
}

type observedProvider struct {
	connection, driver string
}

type broadcastTransport struct {
	roundTrip
	next http.RoundTripper
}

func (t broadcastTransport) CloseIdleConnections() {
	if closer, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

var pusherAppID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
var pusherSignature = regexp.MustCompile(`^[a-f0-9]{64}$`)

// BroadcastHTTPClient composes a copy of the supplied client with Current's
// provider observation. Set the returned client as http.DefaultClient at
// application startup to instrument Laravel Go v0.2's built-in broadcaster.
// Current never changes global transport configuration on its own.
func (d *Dashboard) BroadcastHTTPClient(base *http.Client, settings config.Broadcasting) (*http.Client, error) {
	if base == nil {
		base = http.DefaultClient
	}
	if !d.options.Broadcasts || !d.options.AutomaticBroadcasts || len(d.options.BroadcastEvents) == 0 {
		return base, nil
	}
	endpoints := make(map[broadcastEndpoint]observedProvider)
	for name, connection := range settings.Connections {
		if connection.Driver != "reverb" || connection.AppID == "" || connection.Key == "" || connection.Secret == "" {
			continue
		}
		origin, err := url.Parse(connection.URL)
		if err != nil || origin.User != nil || origin.Host == "" || strings.Trim(origin.Path, "/") != "" ||
			origin.RawQuery != "" || origin.Fragment != "" || (origin.Scheme != "http" && origin.Scheme != "https") ||
			!pusherAppID.MatchString(connection.AppID) {
			continue
		}
		driver := "reverb"
		if strings.HasSuffix(strings.ToLower(origin.Hostname()), ".pusher.com") {
			driver = "pusher"
		}
		key := broadcastEndpoint{origin.Scheme, strings.ToLower(origin.Host), "/apps/" + connection.AppID + "/events", connection.Key}
		if _, exists := endpoints[key]; exists {
			return nil, errors.New("current: indistinguishable broadcast connections")
		}
		endpoints[key] = observedProvider{connection: name, driver: driver}
	}
	client := *base
	next := base.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	if len(endpoints) == 0 {
		return base, nil
	}
	observe := roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.GetBody == nil || req.ContentLength > maxBroadcastRequest || req.URL.User != nil ||
			!strings.HasPrefix(req.URL.Path, "/apps/") || !strings.HasSuffix(req.URL.Path, "/events") {
			return next.RoundTrip(req)
		}
		query := req.URL.Query()
		endpoint := broadcastEndpoint{req.URL.Scheme, strings.ToLower(req.URL.Host), req.URL.EscapedPath(), query.Get("auth_key")}
		provider, known := endpoints[endpoint]
		if !known || query.Get("auth_version") != "1.0" || !pusherSignature.MatchString(query.Get("auth_signature")) {
			return next.RoundTrip(req)
		}
		event, ok := readBroadcastRequest(req)
		label := d.options.BroadcastEvents[event.Name]
		if !ok || label == "" {
			return next.RoundTrip(req)
		}
		start := time.Now()
		response, err := next.RoundTrip(req)
		status, outcome := 0, "transport error"
		if response != nil {
			status = response.StatusCode
		}
		if err == nil && response != nil {
			outcome = "error"
			if status >= 200 && status < 300 {
				outcome = "accepted"
			}
		}

		ctx := req.Context()
		mode := "immediate"
		if attempt := broadcastAttempt(ctx); attempt != nil {
			ctx = LinkActivity(ctx, string(attempt.ID()), "")
			if attempt.Name() == "laravel.broadcast.deliver" {
				mode = "queued"
			}
		}
		meta := d.broadcastChannels(event.Channels)
		meta["mode"], meta["provider"], meta["connection"] = mode, provider.driver, provider.connection
		fields := approvedScalarFields([]byte(event.Data), d.options.BroadcastArgumentFields[event.Name])
		d.storeActivity(ActivitySnapshot(ctx, fields, meta), "broadcast", label, status, outcome, start)
		return response, err
	})
	client.Transport = broadcastTransport{roundTrip: observe, next: next}
	return &client, nil
}

type broadcastRequest struct {
	Name     string   `json:"name"`
	Data     string   `json:"data"`
	Channels []string `json:"channels"`
}

func readBroadcastRequest(req *http.Request) (broadcastRequest, bool) {
	var event broadcastRequest
	copyBody, err := req.GetBody()
	if err != nil {
		return event, false
	}
	defer copyBody.Close()
	body, err := io.ReadAll(io.LimitReader(copyBody, maxBroadcastRequest+1))
	if err != nil || len(body) > maxBroadcastRequest || json.Unmarshal(body, &event) != nil {
		return broadcastRequest{}, false
	}
	return event, true
}

func broadcastAttempt(ctx context.Context) (attempt *queue.Attempt) {
	// Laravel v0.2 has no optional Attempt lookup. AttemptOf panics for
	// immediate publishes outside a worker. Scope recovery to that one call.
	defer func() {
		if recover() != nil {
			attempt = nil
		}
	}()
	return queue.AttemptOf(ctx)
}

func (d *Dashboard) broadcastChannels(channels []string) map[string]string {
	meta := map[string]string{}
	approved, exact, kinds := []string{}, []string{}, []string{}
	for _, channel := range channels[:min(len(channels), 100)] {
		var parsed broadcast.Channel
		if parsed.UnmarshalText([]byte(channel)) != nil {
			continue
		}
		for _, pattern := range d.options.BroadcastChannelPatterns[:min(len(d.options.BroadcastChannelPatterns), 50)] {
			if len(pattern) > 100 || pattern == "" || pattern == "*" {
				continue
			}
			prefix, wildcard := strings.CutSuffix(pattern, "*")
			if (wildcard && strings.HasPrefix(channel, prefix)) || channel == pattern {
				if !slices.Contains(approved, pattern) {
					approved = append(approved, pattern)
				}
				if !slices.Contains(exact, channel) {
					exact = append(exact, channel)
				}
				kind := "public"
				switch {
				case strings.HasPrefix(channel, "private-"):
					kind = "private"
				case strings.HasPrefix(channel, "presence-"):
					kind = "presence"
				}
				if !slices.Contains(kinds, kind) {
					kinds = append(kinds, kind)
				}
			}
		}
	}
	meta["channel_count"] = strconv.Itoa(len(channels))
	if len(approved) > 0 {
		meta["channel_types"] = strings.Join(kinds, ", ")
		meta["approved_channels"] = clip(strings.Join(approved, ", "), 160)
		if d.options.BroadcastExactChannels {
			meta["channels"] = clip(strings.Join(exact, ", "), 160)
		}
	}
	return meta
}
