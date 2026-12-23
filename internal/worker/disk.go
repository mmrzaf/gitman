package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/mmrzaf/gitman/internal/config"
)

const (
	diskCheckInterval = 5 * time.Second
)

var errWorkspaceBudget = errors.New("workspace budget exceeded")

// overLimit is the cause a run's context ends with when a guard of the host
// stops it: reason says which limit, with its numbers, for the run's page;
// err is what only the worker's log should say.
type overLimit struct {
	reason string
	err    error
}

func (o overLimit) Error() string { return o.reason }

// reserveError reports too little free space.
type reserveError struct{ available, reserve uint64 }

func (e reserveError) Error() string {
	return fmt.Sprintf("%s free, below the %s kept in reserve", gib(e.available), gib(e.reserve))
}

func gib(bytes uint64) string {
	return strconv.FormatFloat(float64(bytes)/(1<<30), 'f', 1, 64) + " GiB"
}

// CheckReserve reports whether root has at least reserve bytes free. It
// is exported for diagnostics that must not duplicate the worker's
// Statfs logic.
func CheckReserve(root string, reserve uint64) error { return reserveAvailable(root, reserve) }

func reserveAvailable(root string, reserve uint64) error {
	available, err := availableBytes(root)
	if err != nil {
		return err
	}
	if available < reserve {
		return reserveError{available: available, reserve: reserve}
	}
	return nil
}

func availableBytes(root string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(root, &stat); err != nil {
		return 0, err
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

// workspaceUsage counts regular files without following symlinks. The budget
// covers checkout metadata as well as build output, including sparse files.
func workspaceUsage(ctx context.Context, root string, limit int64) (int64, error) {
	return filesystemUsage(ctx, os.DirFS(root), limit)
}

func filesystemUsage(ctx context.Context, tree fs.FS, limit int64) (int64, error) {
	var used int64
	err := fs.WalkDir(tree, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if path != "." && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			// Build tools remove output concurrently with monitoring.
			if path != "." && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Size() > limit-used {
			return errWorkspaceBudget
		}
		used += info.Size()
		return nil
	})
	return used, err
}

// monitorDisk stops execution when its monitored budget or the host reserve
// fails. These are monitored limits, not filesystem quotas; one write can exceed
// them between checks. Containers a socket-enabled step creates write to the
// Docker daemon's own storage, which this budget does not count. While
// deploying reports true nothing is stopped, for the reason
// monitorHostMemory gives; the check resumes after the deploy step.
func monitorDisk(ctx context.Context, root, reserveRoot string, resources config.Resources, deploying func() bool, stop context.CancelCauseFunc) {
	monitorDiskWith(ctx, root, reserveRoot, resources, deploying, stop, diskCheckInterval, workspaceUsage)
}

// monitorDiskWith is monitorDisk with the check interval and the usage
// walk injectable for tests. A walk that cannot finish within one check
// is not a budget breach: it only means this tick has no answer, so it
// is skipped and the next one tries again.
func monitorDiskWith(ctx context.Context, root, reserveRoot string, resources config.Resources, deploying func() bool, stop context.CancelCauseFunc,
	interval time.Duration, usage func(context.Context, string, int64) (int64, error)) {
	resources = resources.WithDefaults()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		check, cancel := context.WithTimeout(ctx, interval)
		_, err := usage(check, root, int64(resources.WorkspaceGiB)<<30)
		if err == nil {
			err = reserveAvailable(reserveRoot, uint64(resources.DiskReserveGiB)<<30)
		}
		skipped := errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
		cancel()
		if skipped {
			// The walk ran out of its own check budget. Leaving the run
			// alive is the only safe answer; killing it would blame the
			// pipeline for a slow filesystem.
			err = nil
		}
		if err != nil && ctx.Err() == nil && !deploying() {
			stop(diskStopCause(err, resources))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// diskStopCause names the limit a run passed, so the person reading its page
// knows whether to clean the host or to change the pipeline.
func diskStopCause(err error, resources config.Resources) error {
	var reserve reserveError
	switch {
	case errors.Is(err, errWorkspaceBudget):
		return overLimit{reason: fmt.Sprintf("The run's workspace grew past its %d GiB limit.", resources.WorkspaceGiB)}
	case errors.As(err, &reserve):
		return overLimit{reason: fmt.Sprintf("The worker's disk ran low: %s.", reserve)}
	}
	return overLimit{reason: "The worker could not measure the run's disk use. The worker's log has the details.", err: err}
}
