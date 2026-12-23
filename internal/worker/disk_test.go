package worker

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mmrzaf/gitman/internal/config"
)

func TestWorkspaceBudgetIncludesMetadataButDoesNotFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "large"), make([]byte, 1000), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "metadata"), make([]byte, 20), 0600); err != nil {
		t.Fatal(err)
	}
	used, err := workspaceUsage(t.Context(), root, 20)
	if err != nil || used != 20 {
		t.Fatalf("usage = %d, %v", used, err)
	}
	if _, err := workspaceUsage(t.Context(), root, 19); !errors.Is(err, errWorkspaceBudget) {
		t.Fatalf("budget was ignored: %v", err)
	}
}

// disappearingFS reproduces removal after enumeration and before metadata reads.
type disappearingFS struct {
	fstest.MapFS
	infoErr error
	readErr error
}

func (tree disappearingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == "removed-dir" {
		return nil, tree.readErr
	}
	entries, err := tree.MapFS.ReadDir(name)
	for i, entry := range entries {
		if entry.Name() == "removed-file" {
			entries[i] = disappearingEntry{DirEntry: entry, err: tree.infoErr}
		}
	}
	return entries, err
}

type disappearingEntry struct {
	fs.DirEntry
	err error
}

func (entry disappearingEntry) Info() (fs.FileInfo, error) { return nil, entry.err }

// TestMonitorDiskSkipsAWalkThatOutlivesItsCheck makes the usage walk
// slow on the first tick and over budget on the second. The first tick
// must not kill the run with a misleading shutdown reason; the second
// must still stop it for the real budget.
func TestMonitorDiskSkipsAWalkThatOutlivesItsCheck(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan error, 1)
	calls := 0
	usage := func(check context.Context, _ string, _ int64) (int64, error) {
		calls++
		if calls == 1 {
			<-check.Done()
			return 0, check.Err()
		}
		return 0, errWorkspaceBudget
	}
	monitorDiskWith(ctx, t.TempDir(), t.TempDir(), config.Resources{}, func() bool { return false }, func(cause error) {
		stopped <- cause
	}, 20*time.Millisecond, usage)
	select {
	case cause := <-stopped:
		var limit overLimit
		if !errors.As(cause, &limit) || limit.reason != "The run's workspace grew past its 10 GiB limit." {
			t.Fatalf("stopped for %v, want the real disk budget", cause)
		}
	default:
		t.Fatal("the monitor did not stop for the second tick's budget breach")
	}
	if calls < 2 {
		t.Fatalf("usage called %d times, want at least 2", calls)
	}
}

// A deploy stopped halfway can leave an application down, so a breach
// during the deploy step stops the run only once that step is over.
func TestMonitorDiskLetsADeployFinish(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var checks, stops atomic.Int32
	deploying := func() bool { return checks.Load() < 4 }
	monitorDiskWith(ctx, t.TempDir(), t.TempDir(), config.Resources{}, deploying, func(error) { stops.Add(1) },
		time.Millisecond, func(context.Context, string, int64) (int64, error) {
			checks.Add(1)
			return 0, errWorkspaceBudget
		})
	if checks.Load() != 4 || stops.Load() != 1 {
		t.Fatalf("stopped %d times after %d checks, want once, at the first check after the deploy", stops.Load(), checks.Load())
	}
}

func TestDiskStopCauseNamesTheLimit(t *testing.T) {
	resources := config.Resources{WorkspaceGiB: 10, DiskReserveGiB: 5}
	got := diskStopCause(reserveError{available: 4 << 30, reserve: 5 << 30}, resources).Error()
	if want := "The worker's disk ran low: 4.0 GiB free, below the 5.0 GiB kept in reserve."; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// An error of the host's own is not shown to every signed-in person.
	if got := diskStopCause(fs.ErrPermission, resources).Error(); strings.Contains(got, "permission") {
		t.Fatalf("reason leaks the host's error: %q", got)
	}
}

func TestWorkspaceUsageAllowsConcurrentRemoval(t *testing.T) {
	tree := disappearingFS{MapFS: fstest.MapFS{
		"retained":         &fstest.MapFile{Data: []byte("bytes")},
		"removed-file":     &fstest.MapFile{Data: []byte("gone")},
		"removed-dir/file": &fstest.MapFile{Data: []byte("gone")},
	}, infoErr: fs.ErrNotExist, readErr: fs.ErrNotExist}
	used, err := filesystemUsage(t.Context(), tree, 5)
	if err != nil || used != 5 {
		t.Fatalf("usage=%d err=%v", used, err)
	}
	for _, field := range []string{"info", "directory"} {
		t.Run(field, func(t *testing.T) {
			inaccessible := tree
			if field == "info" {
				inaccessible.infoErr = fs.ErrPermission
			} else {
				inaccessible.readErr = fs.ErrPermission
			}
			if _, err := filesystemUsage(t.Context(), inaccessible, 5); !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("access error ignored: %v", err)
			}
		})
	}
	if _, err := workspaceUsage(t.Context(), filepath.Join(t.TempDir(), "missing"), 5); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing root ignored: %v", err)
	}
}
