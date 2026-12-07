package current

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.laravel.com/console"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

// SupervisorOptions starts the native Linux supervisor with the Laravel Go binary as its worker command.
type SupervisorOptions struct {
	Binary, StateDirectory, Instance         string
	WorkerLimit, GraceSeconds, MemoryLimitMB int
	Pools                                    []SupervisorPool
}

type SupervisorPool struct {
	Name, Connection                  string
	Queues                            []string
	Min, Max                          int
	Concurrency                       int
	MaxJobs, MaxSeconds, SleepSeconds int
	// Group and GroupLimit share a worker budget across single-queue pools.
	Group      string
	GroupLimit int
	// TargetClearTime uses recent settled runtimes to estimate demand.
	TargetClearTime time.Duration
	// JobsPerWorker enables queue-size scaling when greater than zero.
	JobsPerWorker int
}

var supervisorOwner = regexp.MustCompile(`^[a-f0-9]{32}$`)

var poolName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

type supervisorPlan struct {
	Version        int                  `json:"version"`
	Instance       string               `json:"instance"`
	StateDirectory string               `json:"state_directory"`
	WorkerLimit    int                  `json:"worker_limit"`
	GraceSeconds   int                  `json:"grace_seconds"`
	MemoryLimitMB  int                  `json:"memory_limit_mb,omitempty"`
	Pools          []supervisorPlanPool `json:"pools"`
}

type supervisorPlanPool struct {
	Name       string   `json:"name"`
	Connection string   `json:"connection"`
	Queues     []string `json:"queues"`
	Group      string   `json:"group,omitempty"`
	GroupLimit int      `json:"group_limit,omitempty"`
	Queue      string   `json:"queue,omitempty"`
	Minimum    int      `json:"min_workers"`
	Maximum    int      `json:"max_workers"`
	Workers    int      `json:"workers"`
	Directory  string   `json:"directory"`
	Command    []string `json:"command"`
}

func (o *SupervisorOptions) plan(executable, dir string) (supervisorPlan, error) {
	plan := supervisorPlan{Version: 1, Instance: o.Instance, StateDirectory: o.StateDirectory,
		WorkerLimit: o.WorkerLimit, GraceSeconds: o.GraceSeconds, MemoryLimitMB: o.MemoryLimitMB}
	if plan.WorkerLimit == 0 {
		plan.WorkerLimit = 256
	}
	if plan.GraceSeconds == 0 {
		plan.GraceSeconds = 30
	}
	if !poolName.MatchString(o.Instance) || !filepath.IsAbs(o.Binary) || !filepath.IsAbs(o.StateDirectory) ||
		!filepath.IsAbs(executable) || !filepath.IsAbs(dir) || plan.WorkerLimit < 1 || plan.WorkerLimit > 4096 ||
		plan.GraceSeconds < 1 || plan.GraceSeconds > 86430 || plan.MemoryLimitMB < 0 || plan.MemoryLimitMB > 65536 || len(o.Pools) == 0 || len(o.Pools) > 256 {
		return plan, errors.New("current: invalid supervisor configuration")
	}
	total := 0
	seen := make(map[string]bool)
	groupLimits, groupMinimums := make(map[string]int), make(map[string]int)
	for _, p := range o.Pools {
		if !poolName.MatchString(p.Name) || seen[p.Name] || !queueArgument.MatchString(p.Connection) ||
			p.Min < 0 || p.Max < max(1, p.Min) || p.Max > plan.WorkerLimit || len(p.Queues) == 0 || len(p.Queues) > 100 ||
			p.Concurrency < 0 || p.Concurrency > 65535 || p.JobsPerWorker < 0 || p.JobsPerWorker > 1_000_000 ||
			p.TargetClearTime < 0 || p.TargetClearTime > time.Hour || (p.TargetClearTime > 0 && p.TargetClearTime < time.Second) ||
			p.MaxJobs < 0 || p.MaxSeconds < 0 || p.MaxSeconds > 86400 || p.SleepSeconds < 0 || p.SleepSeconds > 3600 {
			return plan, fmt.Errorf("current: invalid supervisor pool %q", p.Name)
		}
		for _, name := range p.Queues {
			if !queueArgument.MatchString(name) {
				return plan, fmt.Errorf("current: invalid queue in pool %q", p.Name)
			}
		}
		var groupQueue string
		if p.Group != "" {
			if !poolName.MatchString(p.Group) || p.GroupLimit < 1 || p.GroupLimit > plan.WorkerLimit || len(p.Queues) != 1 {
				return plan, fmt.Errorf("current: invalid group for pool %q", p.Name)
			}
			if limit := groupLimits[p.Group]; limit != 0 && limit != p.GroupLimit {
				return plan, fmt.Errorf("current: inconsistent worker limit for group %q", p.Group)
			}
			groupQueue = p.Queues[0]
			groupLimits[p.Group] = p.GroupLimit
			groupMinimums[p.Group] += p.Min
		} else if p.GroupLimit != 0 {
			return plan, fmt.Errorf("current: group limit requires a group for pool %q", p.Name)
		}
		seen[p.Name] = true
		total += p.Min
		command := []string{executable, "queue:work", p.Connection, "--queue=" + strings.Join(p.Queues, ","),
			"--concurrency=" + strconv.Itoa(max(1, p.Concurrency))}
		if p.MaxJobs > 0 {
			command = append(command, "--max-jobs="+strconv.Itoa(p.MaxJobs))
		}
		if p.MaxSeconds > 0 {
			command = append(command, "--max-time="+strconv.Itoa(p.MaxSeconds))
		}
		if p.SleepSeconds > 0 {
			command = append(command, "--sleep="+strconv.Itoa(p.SleepSeconds))
		}
		plan.Pools = append(plan.Pools, supervisorPlanPool{Name: p.Name, Connection: p.Connection, Queues: p.Queues,
			Group: p.Group, GroupLimit: p.GroupLimit, Queue: groupQueue,
			Minimum: p.Min, Maximum: p.Max, Workers: p.Min, Directory: dir, Command: command})
	}
	for group, minimum := range groupMinimums {
		if seen[group] || minimum > groupLimits[group] {
			return plan, fmt.Errorf("current: invalid worker budget for group %q", group)
		}
	}
	if total > plan.WorkerLimit {
		return plan, errors.New("current: supervisor minimum exceeds worker limit")
	}
	return plan, nil
}

type superviseCommand struct{ dashboard *Dashboard }

func (*superviseCommand) Name() string        { return "current:supervise" }
func (*superviseCommand) Description() string { return "Run configured Laravel Go worker pools" }
func (*superviseCommand) LongRunning() bool   { return true }

func (c *superviseCommand) Run(ctx context.Context, output *console.Console) error {
	if runtime.GOOS != "linux" {
		return errors.New("current: the native supervisor requires Linux")
	}
	opts := c.dashboard.options.Supervisor
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	plan, err := opts.plan(executable, dir)
	if err != nil {
		return err
	}
	if err := privateStateDir(plan.StateDirectory, true); err != nil {
		return err
	}
	file, err := os.CreateTemp(plan.StateDirectory, ".launcher-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	encodeErr := json.NewEncoder(file).Encode(plan)
	if err := errors.Join(encodeErr, file.Close()); err != nil {
		return err
	}
	cmd := exec.Command(opts.Binary, "-parent-pid", strconv.Itoa(os.Getpid()), "-config", file.Name())
	cmd.Stdout, cmd.Stderr = output.Stdout(), output.Stderr()
	output.Linef("Starting %s with %d worker pools", plan.Instance, len(plan.Pools))
	if err := cmd.Start(); err != nil {
		return err
	}
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	timer := time.NewTicker(5 * time.Second)
	defer timer.Stop()
	var relay <-chan time.Time
	if c.dashboard.options.SupervisorRegistry != nil {
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		defer c.dashboard.fleetTick(ctx, true)
		relay = ticker.C
	}
	var lastPublished time.Time
	for {
		select {
		case err := <-finished:
			return err
		case <-ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGTERM)
			return <-finished
		case <-timer.C:
			c.dashboard.scaleWithQueueSize(ctx)
		case at := <-relay:
			publish := at.Sub(lastPublished) >= 2*time.Second
			c.dashboard.fleetTick(ctx, publish)
			if publish {
				lastPublished = at
			}
		}
	}
}

type supervisorStatusCommand struct{ options *SupervisorOptions }

func (*supervisorStatusCommand) Name() string { return "current:status" }
func (*supervisorStatusCommand) Description() string {
	return "Show the local Current supervisor status"
}
func (c *supervisorStatusCommand) Run(_ context.Context, output *console.Console) error {
	health, err := c.options.health()
	if err != nil {
		return err
	}
	enc := json.NewEncoder(output.Stdout())
	enc.SetIndent("", "  ")
	return enc.Encode(health)
}

type supervisorControlCommand struct {
	options               *SupervisorOptions
	action, pool, confirm string
}

func (*supervisorControlCommand) Name() string { return "current:control" }
func (*supervisorControlCommand) Description() string {
	return "Pause, resume, restart or stop the local Current supervisor"
}
func (c *supervisorControlCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&c.action, "action", "", "pause, resume, restart or stop")
	flags.StringVar(&c.pool, "pool", "", "Configured worker pool for pause, resume or restart")
	flags.StringVar(&c.confirm, "confirm", "", "Type the configured instance name when stopping")
}
func (c *supervisorControlCommand) Run(ctx context.Context, output *console.Console) error {
	o := c.options
	if !supervisorCommandAllowed(c.action, c.pool) || (c.action != "stop" && !o.hasPool(c.pool)) || (c.action == "stop" && c.confirm != o.Instance) {
		return errors.New("current: specify a valid action and pool, or confirm the supervisor instance when stopping")
	}
	health, err := o.health()
	if err != nil {
		return err
	}
	if err := o.signal(ctx, health, c.action, c.pool, nil); err != nil {
		return err
	}
	output.Line("Supervisor request accepted.")
	return nil
}

type purgeSupervisorCommand struct {
	options         *SupervisorOptions
	confirm, signal string
	wait            int
}

func (*purgeSupervisorCommand) Name() string { return "current:purge" }
func (*purgeSupervisorCommand) Description() string {
	return "Clean up verified orphan worker processes for the local instance"
}
func (c *purgeSupervisorCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&c.confirm, "confirm", "", "Type the configured instance name to confirm")
	flags.StringVar(&c.signal, "signal", "TERM", "TERM or KILL")
	flags.IntVar(&c.wait, "wait", 5, "Seconds to wait for confirmed process exits")
}
func (c *purgeSupervisorCommand) Run(ctx context.Context, output *console.Console) error {
	o := c.options
	if runtime.GOOS != "linux" || !poolName.MatchString(o.Instance) || c.confirm != o.Instance ||
		!filepath.IsAbs(o.Binary) || (c.signal != "TERM" && c.signal != "KILL") || c.wait < 1 || c.wait > 60 {
		return errors.New("current: verify the Linux supervisor settings and confirm the instance name")
	}
	if err := privateStateDir(o.StateDirectory, false); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, o.Binary, "-purge", o.StateDirectory, o.Instance, c.signal, strconv.Itoa(c.wait))
	cmd.Stdout, cmd.Stderr = output.Stdout(), output.Stderr()
	return cmd.Run()
}

func privateStateDir(path string, create bool) error {
	if !filepath.IsAbs(path) {
		return errors.New("current: absolute supervisor state path required")
	}
	if create {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("current: supervisor state must be a private directory")
	}
	return nil
}

type supervisorHealth struct {
	Version  int                    `json:"version"`
	Instance string                 `json:"instance"`
	Owner    string                 `json:"owner"`
	State    string                 `json:"state"`
	Updated  time.Time              `json:"updated_at"`
	Pools    []supervisorPoolHealth `json:"pools"`
}

type supervisorPoolHealth struct {
	Group      string   `json:"group,omitempty"`
	GroupLimit int      `json:"group_limit,omitempty"`
	Connection string   `json:"connection"`
	Queues     []string `json:"queues"`
	Name       string   `json:"name"`
	State      string   `json:"state"`
	Paused     bool     `json:"paused"`
	Workers    int      `json:"workers"`
	Min        int      `json:"min_workers"`
	Max        int      `json:"max_workers"`
}

func (o *SupervisorOptions) health() (*supervisorHealth, error) {
	if !poolName.MatchString(o.Instance) {
		return nil, errors.New("current: invalid supervisor instance")
	}
	if err := privateStateDir(o.StateDirectory, false); err != nil {
		return nil, err
	}
	path := filepath.Join(o.StateDirectory, o.Instance+".json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return nil, errors.New("current: unavailable supervisor snapshot")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var h supervisorHealth
	err = json.NewDecoder(io.LimitReader(f, 8<<20)).Decode(&h)
	if err != nil || h.Version != 1 || h.Instance != o.Instance || h.Owner == "" || len(h.Pools) > 256 {
		return nil, errors.New("current: invalid supervisor snapshot")
	}
	now := time.Now()
	if h.State != "stopped" && h.State != "failed" && (now.Sub(h.Updated) > 3*time.Second || h.Updated.After(now.Add(time.Second))) {
		h.State = "stale"
	}
	return &h, nil
}

func (o *SupervisorOptions) signal(ctx context.Context, h *supervisorHealth, action, pool string, workers *int) error {
	if h == nil || h.State == "stale" || h.State == "failed" || h.State == "stopped" {
		return errors.New("current: supervisor offline")
	}
	path := filepath.Join(o.StateDirectory, o.Instance+".sock")
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		return errors.New("current: unavailable supervisor control")
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline := time.Now().Add(time.Second)
	if limit, ok := ctx.Deadline(); ok && limit.Before(deadline) {
		deadline = limit
	}
	_ = conn.SetDeadline(deadline)
	req := struct {
		Owner   string `json:"owner"`
		Action  string `json:"action"`
		Pool    string `json:"pool"`
		Workers *int   `json:"workers,omitempty"`
	}{h.Owner, action, pool, workers}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return err
	}
	var reply struct {
		Accepted bool `json:"accepted"`
	}
	if err := json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&reply); err != nil || !reply.Accepted {
		return errors.New("current: supervisor rejected control")
	}
	return nil
}

func (d *Dashboard) scaleWithQueueSize(parent context.Context) {
	opts := d.options.Supervisor
	h, err := opts.health()
	if err != nil || h.State == "stale" || h.State == "stopped" || h.State == "failed" {
		return
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	for _, cfg := range opts.Pools {
		if (cfg.JobsPerWorker <= 0 && cfg.TargetClearTime == 0) || ctx.Err() != nil {
			continue
		}
		for _, p := range h.Pools {
			if p.Name != cfg.Name || p.Paused {
				continue
			}
			var jobs int64
			var expectedMillis float64
			known, runtimeKnown := true, cfg.TargetClearTime > 0
			for _, name := range cfg.Queues {
				sizes, ok, err := queue.From(ctx).Sizes(ctx, cfg.Connection, name)
				if err != nil || !ok {
					known = false
					break
				}
				const queueLoadLimit = 1_000_000_000
				load := min(queueLoadLimit, min(queueLoadLimit, max(0, sizes.Pending))+min(queueLoadLimit, max(0, sizes.Reserved)))
				jobs = min(queueLoadLimit, jobs+load)
				if runtimeKnown && load > 0 {
					mean, err := d.recentQueueRuntime(ctx, cfg.Connection, name)
					if err != nil || mean <= 0 {
						runtimeKnown = false
					} else {
						expectedMillis += float64(load) * mean
					}
				}
			}
			if !known {
				continue
			}
			target := targetWorkers(jobs, cfg, p.Workers)
			if runtimeKnown {
				capacity := float64(cfg.TargetClearTime.Milliseconds()) * float64(max(1, cfg.Concurrency))
				desired := int(min(float64(cfg.Max), math.Ceil(expectedMillis/capacity)))
				target = stepWorkerTarget(desired, cfg, p.Workers)
			}
			if target != p.Workers {
				_ = opts.signal(ctx, h, "scale", p.Name, &target)
			}
		}
	}
}

func targetWorkers(jobs int64, cfg SupervisorPool, current int) int {
	if cfg.JobsPerWorker <= 0 {
		return current
	}
	jobs = max(0, min(jobs, int64(cfg.Max)*int64(cfg.JobsPerWorker)))
	target := int((jobs + int64(cfg.JobsPerWorker) - 1) / int64(cfg.JobsPerWorker))
	return stepWorkerTarget(target, cfg, current)
}

func stepWorkerTarget(target int, cfg SupervisorPool, current int) int {
	// Scale no more than one process per tick within the configured range.
	return min(cfg.Max, max(cfg.Min, min(current+1, max(current-1, target))))
}

func (d *Dashboard) recentQueueRuntime(ctx context.Context, connection, name string) (float64, error) {
	var mean sql.NullFloat64
	err := d.db.QueryRowContext(ctx, `SELECT avg(duration) FROM
		(SELECT duration FROM attempts WHERE connection=? AND queue=? AND observed>=? AND outcome='succeeded'
			ORDER BY id DESC LIMIT 100) AS recent`, connection, name, time.Now().Add(-time.Hour).UnixMilli()).Scan(&mean)
	return mean.Float64, err
}

func (o *SupervisorOptions) hasPool(pool string) bool {
	for _, item := range o.Pools {
		if item.Name == pool || (item.Group != "" && item.Group == pool) {
			return true
		}
	}
	return false
}

func supervisorCommandAllowed(action, pool string) bool {
	switch action {
	case "stop":
		return pool == ""
	case "pause", "resume", "restart":
		return poolName.MatchString(pool)
	default:
		return false
	}
}

func (d *Dashboard) supervisorPage(r *web.Request) *web.Response {
	data := page{Title: "Supervisors", SupervisorToken: d.batchControlToken(r)}
	if local := d.options.Supervisor; local != nil {
		data.Supervisor, _ = local.health()
	}
	if registry := d.options.SupervisorRegistry; registry != nil {
		ctx, cancel := context.WithTimeout(r, 450*time.Millisecond)
		defer cancel()
		var err error
		data.Fleet, data.FleetPartial, err = registry.fleet(ctx)
		data.FleetConfigured, data.FleetUnavailable = true, err != nil
		data.FleetControl = registry.RemoteControl
		if local := data.Supervisor; local != nil {
			data.Fleet = slices.DeleteFunc(data.Fleet, func(node fleetNode) bool {
				return node.Host == registry.Host && node.Health.Instance == local.Instance && node.Health.Owner == local.Owner
			})
		}
	}
	return d.render("supervisor", data)
}

func (d *Dashboard) supervisorControl(r *web.Request) *web.Response {
	token := d.batchControlToken(r)
	var form struct {
		Token   string `json:"_token"`
		Target  string `json:"target"`
		Owner   string `json:"owner"`
		Pool    string `json:"pool"`
		Action  string `json:"action"`
		Confirm string `json:"confirm"`
	}
	if token == "" || r.BindInto(&form) != nil || subtle.ConstantTimeCompare([]byte(token), []byte(form.Token)) != 1 {
		return web.Text("Forbidden").WithStatus(http.StatusForbidden)
	}
	if !supervisorCommandAllowed(form.Action, form.Pool) {
		return web.Text("Unsupported supervisor action.").WithStatus(http.StatusBadRequest)
	}
	if form.Target != "" {
		if form.Action == "stop" && form.Confirm != form.Target {
			return web.Text("Type the full supervisor name to confirm.").WithStatus(http.StatusUnprocessableEntity)
		}
		registry := d.options.SupervisorRegistry
		if registry == nil || !registry.RemoteControl {
			return web.Text("Forbidden").WithStatus(http.StatusForbidden)
		}
		ctx, cancel := context.WithTimeout(r, 3*time.Second)
		defer cancel()
		err := registry.control(ctx, form.Target, form.Owner, form.Pool, form.Action)
		if errors.Is(err, errFleetChanged) {
			return web.Text("The supervisor declined the request or its generation changed. Reload its status.").WithStatus(http.StatusConflict)
		}
		if err != nil {
			return web.Text("The action could not be confirmed. Check supervisor status before submitting again.").WithStatus(http.StatusBadGateway)
		}
		return web.Redirect("/current/supervisors").WithStatus(http.StatusSeeOther)
	}
	opts := d.options.Supervisor
	if opts == nil || (form.Action != "stop" && !opts.hasPool(form.Pool)) {
		return notFound()
	}
	if form.Action == "stop" && form.Confirm != opts.Instance {
		return web.Text("Type the supervisor name to confirm.").WithStatus(http.StatusUnprocessableEntity)
	}
	h, err := opts.health()
	if err != nil {
		return unavailable()
	}
	if form.Owner != h.Owner {
		return web.Text("The supervisor generation changed. Reload its status.").WithStatus(http.StatusConflict)
	}
	if err := opts.signal(r, h, form.Action, form.Pool, nil); err != nil {
		return unavailable()
	}
	return web.Redirect("/current/supervisors").WithStatus(http.StatusSeeOther)
}
