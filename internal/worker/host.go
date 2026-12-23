package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// meminfoPath is the host's memory report. The worker reads it directly:
// a step can be made to use any amount of memory the host has, and the
// kernel's accounting is the only place that sees all of it, including
// containers a step starts through the Docker socket.
const meminfoPath = "/proc/meminfo"

const (
	hostMemoryCheckInterval = 2 * time.Second
	// hostMemoryBreachSamples is how many consecutive readings must be
	// below the floor before a run is stopped. One low reading can be a
	// package manager or a build peaking and reclaiming on its own.
	hostMemoryBreachSamples = 2
)

// errHostMemory ends a run when the host is running out of memory.
var errHostMemory = errors.New("host memory reserve exceeded")

// hostMemory is the part of /proc/meminfo the guard needs, in bytes.
type hostMemory struct {
	Total     uint64
	Available uint64
	SwapTotal uint64
	SwapFree  uint64
}

// readHostMemory parses MemTotal, MemAvailable, SwapTotal and SwapFree.
// MemAvailable is required: it is the kernel's own estimate of what a new
// workload can use, and the fallback arithmetic around MemFree is wrong
// once page cache and reclaimable slabs are involved.
func readHostMemory(path string) (hostMemory, error) {
	file, err := os.Open(path)
	if err != nil {
		return hostMemory{}, err
	}
	defer file.Close() //nolint:errcheck // read-only

	var memory hostMemory
	haveAvailable := false
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		// /proc/meminfo reports KiB. Converting here keeps every
		// comparison in bytes, like the disk checks.
		value <<= 10
		switch fields[0] {
		case "MemTotal:":
			memory.Total = value
		case "MemAvailable:":
			memory.Available = value
			haveAvailable = true
		case "SwapTotal:":
			memory.SwapTotal = value
		case "SwapFree:":
			memory.SwapFree = value
		}
	}
	if err := scanner.Err(); err != nil {
		return hostMemory{}, err
	}
	if memory.Total == 0 {
		return hostMemory{}, fmt.Errorf("%s has no MemTotal", path)
	}
	if !haveAvailable {
		return hostMemory{}, fmt.Errorf("%s has no MemAvailable", path)
	}
	return memory, nil
}

// hostMemoryBelow reports whether available memory is under the floor.
// A floor of zero disables the check.
func hostMemoryBelow(memory hostMemory, minMiB int) bool {
	if minMiB <= 0 {
		return false
	}
	return memory.Available < uint64(minMiB)<<20
}

// checkHostMemory is the admission test: a worker that cannot leave the
// floor free claims no new run.
func checkHostMemory(path string, minMiB int) error {
	if minMiB <= 0 {
		return nil
	}
	memory, err := readHostMemory(path)
	if err != nil {
		return err
	}
	if hostMemoryBelow(memory, minMiB) {
		return fmt.Errorf("%w: %d MiB available, floor is %d MiB", errHostMemory, memory.Available>>20, minMiB)
	}
	return nil
}

// monitorHostMemory stops the run when available memory stays below the
// floor. The kernel's count covers everything: the step, the containers it
// starts, and a build running inside the Docker daemon, which no container
// limit reaches. While deploying reports true the run is left to finish
// its deployment: stopping a deploy halfway can leave an application down,
// which is worse for the host's owner than a slow minute. The check
// resumes after the deploy step.
func monitorHostMemory(ctx context.Context, minMiB int, deploying func() bool, stop context.CancelCauseFunc) {
	if minMiB <= 0 {
		return
	}
	monitorHostMemoryWith(ctx, minMiB, hostMemoryCheckInterval, func() (hostMemory, error) {
		return readHostMemory(meminfoPath)
	}, deploying, stop)
}

// monitorHostMemoryWith is monitorHostMemory with the interval and the
// reader injectable for tests.
func monitorHostMemoryWith(ctx context.Context, minMiB int, interval time.Duration,
	read func() (hostMemory, error), deploying func() bool, stop context.CancelCauseFunc,
) {
	if minMiB <= 0 || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	breaches := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			memory, err := read()
			if err != nil {
				// A host that cannot be read is not the same as a
				// host that is out of memory; let the run continue
				// and try the next reading.
				breaches = 0
				continue
			}
			if !hostMemoryBelow(memory, minMiB) || deploying() {
				breaches = 0
				continue
			}
			breaches++
			if breaches >= hostMemoryBreachSamples {
				stop(overLimit{reason: fmt.Sprintf("The worker's host ran low on memory: %d MiB available, below the %d MiB kept in reserve.", memory.Available>>20, minMiB)})
				return
			}
		}
	}
}
