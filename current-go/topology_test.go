package current

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
)

func TestQueueTopologyIncludesRemotePoolRangesAndSharedCaps(t *testing.T) {
	address := os.Getenv("CURRENT_TEST_QUEUE_PARITY_REDIS_URL")
	if address == "" {
		t.Skip("set a disposable Redis service")
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.App.BasePath = dir
	cfg.App.Key = "0123456789abcdef0123456789abcdef"
	cfg.Database.URL = "sqlite:" + filepath.Join(dir, "app.sqlite")
	conn := cfg.Redis.Connections["default"]
	conn.URL = address
	cfg.Redis.Connections["default"] = conn
	app, err := laravel.New(laravel.Options{Config: cfg, Drivers: []db.Driver{sqlite.Driver}})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	registry := SupervisorRegistryOptions{RedisConnection: "default", Namespace: strings.ToLower(rand.Text()), Host: "worker-a"}
	worker := &Dashboard{options: Options{SupervisorRegistry: &registry, Supervisor: &SupervisorOptions{
		Instance: "shipping", StateDirectory: state,
	}}}
	data, err := json.Marshal(supervisorHealth{Version: 1, Instance: "shipping", Owner: "test-owner", State: "running", Updated: time.Now(),
		Pools: []supervisorPoolHealth{{Name: "packing", Connection: "database", Queues: []string{"packing"},
			Min: 1, Max: 70, Workers: 7, Group: "shared", GroupLimit: 60, State: "running"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "shipping.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx := app.Context(t.Context())
	worker.fleetTick(ctx, true)
	reader := registry
	reader.Host = ""
	web := &Dashboard{options: Options{SupervisorRegistry: &reader}}
	groups, notice := web.queuePoolGroups(ctx)
	if notice != "" || len(groups) != 1 || groups[0].Host != "worker-a" || len(groups[0].Pools) != 1 {
		t.Fatalf("missing fleet topology: %v, %q", groups, notice)
	}
	pool := groups[0].Pools[0]
	if !pool.Known || pool.Min != 1 || pool.Max != 70 || pool.Workers != 7 || pool.Group != "shared" || pool.GroupLimit != 60 {
		t.Fatalf("remote capacity was not preserved: %+v", pool)
	}
}
