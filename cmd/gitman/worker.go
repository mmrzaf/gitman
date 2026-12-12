package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

// runWorker runs a worker until it receives SIGINT or SIGTERM.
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

	ctx, stop := signalContext()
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
	return w.Run(ctx)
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
