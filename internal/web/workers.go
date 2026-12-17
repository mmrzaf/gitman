package web

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/mmrzaf/gitman/internal/apperr"
	"github.com/mmrzaf/gitman/internal/postgres"

	"github.com/mmrzaf/gitman/internal/ci"
)

// attentionItem is one line of what needs an operator, with where to act.
type attentionItem struct {
	Icon string
	Text string
	URL  string
}

// imageGroup is one class of a host's images, as a collapsible table.
type imageGroup struct {
	Kind   string // required, built or other
	Title  string
	Images []ci.ClassifiedImage
}

// runnerHost is one Docker host: its worker processes, build cache and images.
type runnerHost struct {
	ci.ImageHost

	Procs []ci.WorkerStatus
	Ready int
	// Stopped counts workers that shut down cleanly; they are history, not
	// something to act on.
	Stopped int
	Groups  []imageGroup
	// CacheCap and CacheUsed are bytes for the cache meter; CacheCap is zero
	// when enforcement is off.
	CacheCap  int64
	CacheUsed int64
}

// workersPage is the single administration page for execution: workers,
// the Docker hosts they run on, the images those hosts hold, and why runs wait.
type workersPage struct {
	Hosts     []runnerHost
	Unbound   []ci.WorkerStatus
	Attention []attentionItem
	Plan      *ci.ImageHost
	Ops       []ci.ImageOperation
	// Held are deployment targets owned by runs of workers that stopped
	// heartbeating, grouped by worker.
	Held []heldWorker

	Workers, ReadyWorkers int
	Queued, Blocked       int
	Missing               int
	// CacheUsed is the build cache on every host with an inventory;
	// CacheCap sums the caps of the hosts that trim theirs, CacheTrimmed of
	// the CacheHosts.
	CacheUsed, CacheCap      int64
	CacheHosts, CacheTrimmed int
}

func (a *App) workersView(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	workers, err := a.ci.Workers(ctx)
	if err != nil {
		return err
	}
	hosts, err := a.ci.ImageHosts(ctx)
	if err != nil {
		return err
	}
	queued, err := a.ci.QueuedCount(ctx)
	if err != nil {
		return err
	}
	blocks, err := a.ci.QueuedBlockGroups(ctx)
	if err != nil {
		return err
	}
	ops, err := a.ci.ImageOperations(ctx, 5)
	if err != nil {
		return err
	}

	page := workersPage{Queued: queued, Ops: ops}
	byEngine := map[string][]ci.WorkerStatus{}
	stoppedByEngine := map[string]int{}
	for _, worker := range workers {
		if worker.Stopped != nil {
			stoppedByEngine[worker.EngineID]++
			continue
		}
		page.Workers++
		if worker.Ready {
			page.ReadyWorkers++
		}
		byEngine[worker.EngineID] = append(byEngine[worker.EngineID], worker)
	}

	planEngine := r.URL.Query().Get("plan")
	for _, host := range hosts {
		view := runnerHost{ImageHost: host, Procs: byEngine[host.EngineID], Stopped: stoppedByEngine[host.EngineID]}
		delete(byEngine, host.EngineID)
		for _, worker := range view.Procs {
			if worker.Ready {
				view.Ready++
			}
		}
		groups := map[string]*imageGroup{
			"required": {Kind: "required", Title: "Required by pipelines"},
			"built":    {Kind: "built", Title: "Built by pipelines"},
			"other":    {Kind: "other", Title: "Other images"},
		}
		for _, image := range host.Images {
			switch {
			case image.IsRequired():
				groups["required"].Images = append(groups["required"].Images, image)
			case image.IsBuilt():
				groups["built"].Images = append(groups["built"].Images, image)
			case image.IsOther():
				groups["other"].Images = append(groups["other"].Images, image)
			}
		}
		for _, kind := range []string{"required", "built", "other"} {
			view.Groups = append(view.Groups, *groups[kind])
		}
		if host.HasInventory {
			page.CacheHosts++
			page.CacheUsed += host.Cache.Size
		}
		if host.HasInventory && !host.Cache.Disabled {
			view.CacheUsed = host.Cache.Size
			view.CacheCap = host.Cache.Policy.CacheSizeBytes()
			page.CacheTrimmed++
			page.CacheCap += view.CacheCap
		}
		page.Missing += len(host.Missing)
		page.Hosts = append(page.Hosts, view)
		if planEngine != "" && host.EngineID == planEngine {
			plan := host
			page.Plan = &plan
		}
	}
	for _, rest := range byEngine {
		page.Unbound = append(page.Unbound, rest...)
	}
	sort.Slice(page.Unbound, func(i, j int) bool { return page.Unbound[i].Hostname < page.Unbound[j].Hostname })

	held, err := a.ci.TargetsHeldByLostWorkers(ctx)
	if err != nil {
		return err
	}
	page.Held = groupHeld(held)

	page.Attention = a.runnerAttention(&page, blocks)
	a.render(w, r, http.StatusOK, "workers", "Workers", page)
	return nil
}

// heldWorker is a worker that stopped heartbeating while its runs owned
// deployment targets.
type heldWorker struct {
	ID, Hostname string
	Heartbeat    time.Time
	Targets      []ci.HeldTarget
}

func groupHeld(held []ci.HeldTarget) []heldWorker {
	var workers []heldWorker
	for _, target := range held {
		if n := len(workers); n > 0 && workers[n-1].ID == target.WorkerID {
			workers[n-1].Targets = append(workers[n-1].Targets, target)
			continue
		}
		workers = append(workers, heldWorker{ID: target.WorkerID, Hostname: target.Hostname, Heartbeat: target.Heartbeat, Targets: []ci.HeldTarget{target}})
	}
	return workers
}

// workerRelease is the operator confirming that a worker which stopped
// heartbeating is gone with its containers: its runs fail and the
// deployment targets they own are free. A worker still heartbeating is
// refused.
func (a *App) workerRelease(w http.ResponseWriter, r *http.Request) error {
	if err := parseForm(w, r); err != nil {
		return err
	}
	workerID := r.PathValue("id")
	released, err := a.ci.ReleaseLostWorker(r.Context(), workerID, "", personFrom(r).ID)
	switch {
	case errors.Is(err, postgres.ErrNotFound):
		return apperr.New(apperr.KindNotFound, "There is no such worker.")
	case errors.Is(err, ci.ErrWorkerAlive):
		a.redirect(w, r, workersURL, flashError, "That worker is heartbeating again, so nothing was released. It recovers its own runs.")
		return nil
	case err != nil:
		return err
	}
	message := "Released the worker; its deployment targets are free."
	if released > 0 {
		message = fmt.Sprintf("Released the worker and %d of its runs; its deployment targets are free.", released)
	}
	a.redirect(w, r, workersURL, flashSuccess, message)
	return nil
}

// runnerAttention lists, most urgent first, what keeps runs from starting or
// a host from staying healthy.
func (a *App) runnerAttention(page *workersPage, blocks []ci.BlockGroup) []attentionItem {
	var items []attentionItem
	for _, worker := range page.Held {
		for _, target := range worker.Targets {
			items = append(items, attentionItem{Icon: "warning", URL: "#held-" + worker.ID,
				Text: fmt.Sprintf("%s %s cannot deploy: run #%d still owns it on %s, which stopped responding.", target.RepoName, target.Target, target.RunNumber, worker.Hostname)})
		}
	}
	sort.Slice(blocks, func(i, j int) bool { return blocks[i].Count > blocks[j].Count })
	for _, group := range blocks {
		page.Blocked += group.Count
		items = append(items, attentionItem{Icon: "queued", Text: fmt.Sprintf("%d queued run%s: %s", group.Count, plural(group.Count), group.Blocker.Message()), URL: fmt.Sprintf("/%s/runs/%d", group.RepoName, group.Number)})
	}
	if page.Workers > 0 && page.ReadyWorkers == 0 && page.Blocked == 0 {
		items = append(items, attentionItem{Icon: "warning", Text: "No worker is ready."})
	}
	for _, host := range page.Hosts {
		anchor := "#host-" + host.EngineID
		// A stale error must not show while enforcement is off.
		if !host.Cache.Disabled {
			switch {
			case host.Cache.Error != "":
				items = append(items, attentionItem{Icon: "warning", Text: host.Hostname + ": build cache enforcement failed: " + host.Cache.Error, URL: anchor})
			case host.Cache.SharedFloor():
				items = append(items, attentionItem{Icon: "warning", Text: host.Hostname + ": build cache is above its cap but only " + formatBytes(host.Cache.Reclaimable) + " is reclaimable.", URL: anchor})
			case host.Cache.AboveCap:
				items = append(items, attentionItem{Icon: "warning", Text: host.Hostname + ": build cache is above its cap.", URL: anchor})
			}
		}
		if host.FactsIncomplete {
			items = append(items, attentionItem{Icon: "warning", Text: host.Hostname + ": image facts are incomplete, so image removal is disabled.", URL: anchor})
		}
		if host.HasInventory && host.Stale {
			items = append(items, attentionItem{Icon: "warning", Text: host.Hostname + ": image inventory is stale; no worker has refreshed it.", URL: anchor})
		}
	}
	return items
}
