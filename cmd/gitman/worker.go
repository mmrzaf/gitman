package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/config"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
	"github.com/mmrzaf/gitman/internal/worker"
)

// defaultRunTimeout bounds a run whose pipeline sets no timeout.
const defaultRunTimeout = 30 * time.Minute

// drainTimeout is how long a stopping worker lets its run go on. Compose
// waits a little longer than this before it kills the container.
const drainTimeout = 30 * time.Minute

// workerContexts are the two ends of a worker: ctx at the first SIGINT or
// SIGTERM, when it takes no new run, and halt when the run in progress must
// stop too, at the second signal or drainTimeout after the first. One
// channel receives both signals, so the second cannot arrive while nothing
// handles it and kill the process with a run half done.
func workerContexts() (ctx, halt context.Context, stop context.CancelFunc) {
	ctx, stopTaking := context.WithCancel(context.Background())
	halt, stopWork := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		defer signal.Stop(signals)
		defer stopWork()
		select {
		case <-signals:
		case <-halt.Done():
			return
		}
		stopTaking()
		limit := time.NewTimer(drainTimeout)
		defer limit.Stop()
		select {
		case <-signals:
		case <-limit.C:
		case <-halt.Done():
		}
	}()
	return ctx, halt, func() { stopTaking(); stopWork() }
}

// runWorker runs a worker until it receives SIGINT or SIGTERM and has
// finished the run it was on; a second signal stops that run too.
func runWorker(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("worker takes no arguments; it is configured through the environment")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := cfg.NewLogger(os.Stderr)
	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read hostname: %w", err)
	}

	ctx, halt, stop := workerContexts()
	defer stop()

	maxConns := int32(4)
	if cfg.DatabaseMaxConns > 0 {
		maxConns = int32(cfg.DatabaseMaxConns)
	}
	database, err := postgres.Connect(ctx, cfg.DatabaseURL, postgres.Options{MaxConns: maxConns})
	if err != nil {
		return err
	}
	defer database.Close()
	root, err := filepath.Abs(cfg.ReposPath())
	if err != nil {
		return err
	}
	if err := database.MigrateAndBind(ctx, root); err != nil {
		return err
	}
	if err := worker.PrepareWorkspaceRoot(cfg.WorkspacesPath()); err != nil {
		return err
	}
	if err := worker.CheckRunSockets(cfg.WorkspacesPath()); err != nil {
		return err
	}

	ciService := ci.NewService(database)
	docker, err := newDocker(ctx, ciService, "docker")
	if err != nil {
		return err
	}
	store := git.NewStore(cfg.ReposPath())
	store.SetDiskReserve(uint64(cfg.Resources.DiskReserveGiB) << 30)
	defer store.Close()
	w := worker.New(worker.Config{
		WorkspaceRoot:    cfg.WorkspacesPath(),
		WebURL:           cfg.WebURL,
		DefaultTimeout:   defaultRunTimeout,
		Hostname:         hostname,
		Resources:        cfg.Resources,
		HostMemoryMinMiB: cfg.HostMemoryMinMiB,
		ImageAutomation:  cfg.ImageAutomation,
		ImageCache:       cfg.ImageCache,
	}, database, ciService, reposvc.NewService(database, store, cfg.SecretKey), docker, log)
	return w.Run(ctx, halt)
}

// newDocker returns the docker client a worker runs steps through, and
// "gitman admin worker cleanup" removes leftovers through, labelled with
// this instance's ID.
func newDocker(ctx context.Context, ciService *ci.Service, binary string) (*worker.Docker, error) {
	instance, err := ciService.InstanceID(ctx)
	if err != nil {
		return nil, err
	}
	return &worker.Docker{Binary: binary, Socket: "/var/run/docker.sock", Instance: instance}, nil
}
