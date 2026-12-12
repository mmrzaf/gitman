package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// daemonSocket is the socket this worker process reaches the Docker daemon
// through, the upstream of every run's Docker socket. The proxy needs a
// local socket; a remote daemon would also make the host paths a step
// mounts meaningless.
func daemonSocket() (string, error) {
	host := os.Getenv("DOCKER_HOST")
	switch {
	case host == "":
		return "/var/run/docker.sock", nil
	case strings.HasPrefix(host, "unix://"):
		return strings.TrimPrefix(host, "unix://"), nil
	default:
		return "", fmt.Errorf("DOCKER_HOST is %q; a pipeline with Docker access needs the daemon's local socket", host)
	}
}

// runIDLength is the length of a run's ID, the name of its workspace.
const runIDLength = 36

// CheckRunSockets reports whether runs under workspaceRoot can have their
// own Docker socket: the daemon is reached through a local socket, and a
// run's socket path fits the length a socket path may have. A worker
// checks this when it starts, so a host that cannot give a pipeline
// Docker access is found then, not at the first pipeline that asks.
func CheckRunSockets(workspaceRoot string) error {
	if _, err := daemonSocket(); err != nil {
		return err
	}
	example := workspace{root: filepath.Join(workspaceRoot, strings.Repeat("0", runIDLength))}.proxySocket()
	if len(example) > maxUnixSocketPath {
		return fmt.Errorf("a run's Docker socket would be %s, %d bytes, longer than the %d a socket path may have; use a shorter data directory", example, len(example), maxUnixSocketPath)
	}
	return nil
}

// runChildren is what runs' steps created through their Docker sockets
// on this instance: each container, network and volume, by ID or name,
// with the run it belongs to.
type runChildren struct {
	containers, networks, volumes map[string]string
}

// runs reports every run that has a child.
func (c runChildren) runs() map[string]bool {
	runs := map[string]bool{}
	for _, children := range []map[string]string{c.containers, c.networks, c.volumes} {
		for _, runID := range children {
			runs[runID] = true
		}
	}
	return runs
}

// listRunChildren lists this instance's child containers, networks and
// volumes.
func (d *Docker) listRunChildren(ctx context.Context) (runChildren, error) {
	var c runChildren
	var err error
	if c.containers, err = d.listChildren(ctx, "{{.ID}}", "ps", "--all", "--no-trunc"); err != nil {
		return runChildren{}, err
	}
	if c.networks, err = d.listChildren(ctx, "{{.ID}}", "network", "ls", "--no-trunc"); err != nil {
		return runChildren{}, err
	}
	if c.volumes, err = d.listChildren(ctx, "{{.Name}}", "volume", "ls"); err != nil {
		return runChildren{}, err
	}
	return c, nil
}

func (d *Docker) listChildren(ctx context.Context, key string, args ...string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, inventoryTimeout)
	defer cancel()
	args = append(args,
		"--filter", "label="+childLabel,
		"--filter", "label="+instanceLabel+"="+d.Instance,
		"--format", key+" {{.Label \""+childLabel+"\"}}")
	out, err := d.command(ctx, args...).Output()
	if err != nil {
		return nil, fmt.Errorf("list the runs' child %s: %w", args[0], err)
	}
	children := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if id, runID, ok := strings.Cut(strings.TrimSpace(line), " "); ok && runID != "" {
			children[id] = runID
		}
	}
	return children, nil
}

// removeRunChildren removes every container, network and volume the run's
// steps created through its Docker socket.
func (d *Docker) removeRunChildren(ctx context.Context, runID string) (int, error) {
	children, err := d.listRunChildren(ctx)
	if err != nil {
		return 0, err
	}
	return d.removeChildren(ctx, children, map[string]bool{runID: true})
}

// removeChildren removes the children of the runs in runs and reports how
// many containers it removed. Containers go first, with their anonymous
// volumes: a network or volume cannot be removed while a container uses
// it.
func (d *Docker) removeChildren(ctx context.Context, children runChildren, runs map[string]bool) (int, error) {
	var errs []error
	removed := 0
	for id, runID := range children.containers {
		if !runs[runID] {
			continue
		}
		if err := d.removeContainer(ctx, id); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	if len(errs) > 0 {
		return removed, errors.Join(errs...)
	}
	for id, runID := range children.networks {
		if runs[runID] {
			errs = append(errs, d.removeChild(ctx, "network", id))
		}
	}
	for name, runID := range children.volumes {
		if runs[runID] {
			errs = append(errs, d.removeChild(ctx, "volume", name))
		}
	}
	return removed, errors.Join(errs...)
}

// removeChild removes one network or volume. Not found is success.
func (d *Docker) removeChild(ctx context.Context, kind, id string) error {
	ctx, cancel := context.WithTimeout(ctx, removeTimeout)
	defer cancel()
	out, err := d.command(ctx, kind, "rm", id).CombinedOutput()
	if err != nil {
		message := strings.ToLower(string(out))
		if ctx.Err() == nil && (strings.Contains(message, "not found") || strings.Contains(message, "no such "+kind)) {
			return nil
		}
		return fmt.Errorf("remove %s %s: %w: %s", kind, id, err, strings.TrimSpace(lastLines(string(out), 3)))
	}
	return nil
}
