package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeMeminfo(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadHostMemory(t *testing.T) {
	path := writeMeminfo(t, `MemTotal:        4000000 kB
MemFree:          500000 kB
MemAvailable:    2000000 kB
Buffers:          100000 kB
SwapTotal:       2097152 kB
SwapFree:        1048576 kB
`)
	memory, err := readHostMemory(path)
	if err != nil {
		t.Fatal(err)
	}
	if memory.Total != 4000000<<10 {
		t.Errorf("Total = %d, want %d", memory.Total, 4000000<<10)
	}
	if memory.Available != 2000000<<10 {
		t.Errorf("Available = %d, want %d", memory.Available, 2000000<<10)
	}
	if memory.SwapTotal != 2097152<<10 || memory.SwapFree != 1048576<<10 {
		t.Errorf("swap = %d/%d, want %d/%d", memory.SwapFree, memory.SwapTotal, 1048576<<10, 2097152<<10)
	}
}

func TestReadHostMemoryRequiresMemAvailable(t *testing.T) {
	path := writeMeminfo(t, "MemTotal: 4000000 kB\nMemFree: 1000000 kB\n")
	if _, err := readHostMemory(path); err == nil {
		t.Fatal("readHostMemory accepted a report without MemAvailable")
	}
}

func TestHostMemoryBelow(t *testing.T) {
	memory := hostMemory{Total: 4 << 30, Available: 600 << 20}
	if hostMemoryBelow(memory, 512) {
		t.Error("600 MiB available was reported below a 512 MiB floor")
	}
	if !hostMemoryBelow(memory, 1024) {
		t.Error("600 MiB available was not reported below a 1024 MiB floor")
	}
	if hostMemoryBelow(memory, 0) {
		t.Error("a zero floor must disable the check")
	}
}

func TestCheckHostMemory(t *testing.T) {
	path := writeMeminfo(t, "MemTotal: 4000000 kB\nMemAvailable: 102400 kB\n")
	if err := checkHostMemory(path, 512); !errors.Is(err, errHostMemory) {
		t.Fatalf("checkHostMemory with 100 MiB free = %v, want errHostMemory", err)
	}
	if err := checkHostMemory(path, 0); err != nil {
		t.Fatalf("checkHostMemory with the guard disabled = %v, want nil", err)
	}
}

func TestMonitorHostMemoryStopsAfterConsecutiveBreaches(t *testing.T) {
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	readings := []hostMemory{
		{Available: 700 << 20}, // above, resets the count
		{Available: 100 << 20},
		{Available: 100 << 20},
	}
	index := 0
	monitorHostMemoryWith(ctx, 512, time.Millisecond, func() (hostMemory, error) {
		if index >= len(readings) {
			return hostMemory{Available: 1 << 30}, nil
		}
		reading := readings[index]
		index++
		return reading, nil
	}, func() bool { return false }, stop)
	if !errors.Is(context.Cause(ctx), errHostMemory) {
		t.Fatalf("cause = %v, want errHostMemory", context.Cause(ctx))
	}
	if index != 3 {
		t.Fatalf("read %d samples, want 3", index)
	}
}

func TestMonitorHostMemoryIgnoresOneBreach(t *testing.T) {
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	readings := []hostMemory{
		{Available: 100 << 20},
		{Available: 700 << 20},
		{Available: 100 << 20},
		{Available: 700 << 20},
	}
	index := 0
	monitorHostMemoryWith(ctx, 512, time.Millisecond, func() (hostMemory, error) {
		if index >= len(readings) {
			// End the monitor the way a worker shutdown would.
			stop(nil)
			return hostMemory{Available: 1 << 30}, nil
		}
		reading := readings[index]
		index++
		return reading, nil
	}, func() bool { return false }, stop)
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) && cause != nil {
		t.Fatalf("cause = %v, want nil after alternating readings", cause)
	}
	if index != len(readings) {
		t.Fatalf("read %d samples, want %d", index, len(readings))
	}
}

// TestMonitorHostMemoryLetsADeployFinish is the abuse case behind the
// deploy exemption: low memory during a deployment must not stop it
// halfway, but the run is still stopped once the deployment is over.
func TestMonitorHostMemoryLetsADeployFinish(t *testing.T) {
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	deploying := true
	index := 0
	monitorHostMemoryWith(ctx, 512, time.Millisecond, func() (hostMemory, error) {
		index++
		if index == 5 {
			deploying = false
		}
		return hostMemory{Available: 100 << 20}, nil
	}, func() bool { return deploying }, stop)
	if !errors.Is(context.Cause(ctx), errHostMemory) {
		t.Fatalf("cause = %v, want errHostMemory after the deploy", context.Cause(ctx))
	}
	if index != 6 {
		t.Fatalf("stopped after %d samples, want 6: four during the deploy, then two below the floor", index)
	}
}

func TestCheckRunSockets(t *testing.T) {
	t.Setenv("DOCKER_HOST", "")
	if err := CheckRunSockets("/var/lib/gitman/workspaces"); err != nil {
		t.Fatalf("the default layout: %v", err)
	}
	if err := CheckRunSockets("/" + strings.Repeat("d", 60)); err == nil || !strings.Contains(err.Error(), "shorter data directory") {
		t.Fatalf("a deep data directory: %v", err)
	}
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.1:2376")
	if err := CheckRunSockets("/var/lib/gitman/workspaces"); err == nil || !strings.Contains(err.Error(), "local socket") {
		t.Fatalf("a remote daemon: %v", err)
	}
	t.Setenv("DOCKER_HOST", "unix:///run/user/1000/docker.sock")
	if err := CheckRunSockets("/var/lib/gitman/workspaces"); err != nil {
		t.Fatalf("a rootless daemon's socket: %v", err)
	}
}
