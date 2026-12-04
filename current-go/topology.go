package current

import (
	"context"
	"slices"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/queue"
	"go.laravel.com/web"
)

type queueGroup struct {
	Name, Host, State string
	Pools             []queuePool
}

type queuePool struct {
	supervisorPoolHealth
	Known  bool
	Routes []queueTopologyRow
}

type queueTopologyRow struct {
	queueSample
	Jobs, Defaults []string
	Controllable   bool
	Estimate       string
}

func (d *Dashboard) queueArchitecture(r *web.Request) *web.Response {
	cfg := config.From(r)
	declared := d.declaredRoutes(cfg)
	routes := d.declaredRoutes(cfg)
	for name := range d.queueDefaults {
		route := QueueRoute{cfg.Queue.Default, name}
		if _, exists := routes[route]; !exists {
			routes[route] = nil
		}
	}
	pools, fleetNotice := d.queuePoolGroups(r)
	poolRoutes := make(map[QueueRoute]bool)
	for _, group := range pools {
		for _, pool := range group.Pools {
			for _, name := range pool.Queues {
				route := QueueRoute{pool.Connection, name}
				poolRoutes[route] = true
				if _, exists := routes[route]; !exists {
					routes[route] = nil
				}
			}
		}
	}

	workers, err := d.workers(r)
	if err != nil {
		return unavailable()
	}
	ctx, cancel := context.WithTimeout(r, 700*time.Millisecond)
	defer cancel()
	samples := make(map[QueueRoute]queueTopologyRow)
	keys := sortedRoutes(routes, cfg.Queue.Default)
	for i, route := range keys {
		_, controllable := declared[route]
		item := queueTopologyRow{Controllable: controllable && route.supportsControl(), queueSample: queueSample{QueueRoute: route}, Jobs: slices.Clone(routes[route])}
		slices.Sort(item.Jobs)
		item.Jobs = slices.Compact(item.Jobs)
		if route.Connection == cfg.Queue.Default {
			item.Defaults = d.queueDefaults[route.Queue]
		}
		dedicated := 0
		for _, worker := range workers {
			if route.Connection == worker.Connection && slices.Contains(worker.Queues, route.Queue) {
				item.Workers++
				if len(worker.Queues) == 1 {
					dedicated++
				}
			}
		}
		if i < 100 && ctx.Err() == nil {
			query, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			item.Sizes, item.Known, _ = queue.From(ctx).Sizes(query, route.Connection, route.Queue)
			if item.Known && !item.Sizes.OldestPending.IsZero() {
				item.Age = max(0, time.Since(item.Sizes.OldestPending)).Round(time.Second).String()
			}
			if item.Known && item.Sizes.Pending > 0 && dedicated > 0 {
				if mean, err := d.recentQueueRuntime(query, route.Connection, route.Queue); err == nil && mean > 0 {
					ms := min(float64((30 * 24 * time.Hour).Milliseconds()), mean*float64(item.Sizes.Pending)/float64(dedicated))
					item.Estimate = (time.Duration(ms) * time.Millisecond).Round(time.Millisecond).String()
				}
			}
			stop()
		}
		samples[route] = item
	}
	for i := range pools {
		for j := range pools[i].Pools {
			pool := &pools[i].Pools[j]
			for _, name := range pool.Queues {
				pool.Routes = append(pool.Routes, samples[QueueRoute{pool.Connection, name}])
			}
		}
	}
	var other queuePool
	for _, route := range keys {
		if !poolRoutes[route] {
			other.Routes = append(other.Routes, samples[route])
		}
	}
	if len(other.Routes) > 0 {
		pools = append(pools, queueGroup{Name: "Queues without a reported supervisor pool", Pools: []queuePool{other}})
	}
	notice := ""
	if r.HasSession() {
		notice, _ = r.Session().Get("current.queue.notice").(string)
	}
	return d.render("architecture", page{Title: "Queues", Topology: pools, TopologyNotice: fleetNotice, ControlToken: d.controlToken(r), ControlNotice: notice})
}

func (d *Dashboard) queuePoolGroups(ctx context.Context) ([]queueGroup, string) {
	var notice string
	var groups []queueGroup
	var localOwner, localHost, localInstance string
	registry := d.options.SupervisorRegistry
	if registry != nil {
		localHost = registry.Host
	}
	if local := d.options.Supervisor; local != nil {
		localInstance = local.Instance
		group := queueGroup{Name: localInstance, Host: localHost, State: "unavailable"}
		var healthByName = make(map[string]supervisorPoolHealth)
		if h, err := local.health(); err == nil {
			group.State, localOwner = h.State, h.Owner
			for _, p := range h.Pools {
				healthByName[p.Name] = p
			}
		}
		for _, configured := range local.Pools {
			h := healthByName[configured.Name]
			pool := queuePool{supervisorPoolHealth: supervisorPoolHealth{
				Name: configured.Name, Connection: configured.Connection, Queues: configured.Queues,
				Min: configured.Min, Max: configured.Max, Workers: h.Workers, State: h.State,
				Group: configured.Group, GroupLimit: configured.GroupLimit,
			},
				Known: group.State != "stale" && h.Connection == configured.Connection && slices.Equal(h.Queues, configured.Queues)}
			group.Pools = append(group.Pools, pool)
		}
		groups = append(groups, group)
	}
	if registry != nil {
		query, cancel := context.WithTimeout(ctx, 450*time.Millisecond)
		defer cancel()
		nodes, partial, err := registry.fleet(query)
		if err != nil {
			notice = "Remote supervisor status is unavailable."
		} else if partial {
			notice = "Some remote supervisor reports are missing."
		}
		for _, node := range nodes {
			if node.Host == localHost && node.Health.Instance == localInstance && node.Health.Owner == localOwner {
				continue
			}
			group := queueGroup{Name: node.Health.Instance, Host: node.Host, State: node.Health.State}
			for _, p := range node.Health.Pools {
				group.Pools = append(group.Pools, queuePool{supervisorPoolHealth: p,
					Known: node.Health.State != "stale"})
			}
			groups = append(groups, group)
		}
	}
	return groups, notice
}
