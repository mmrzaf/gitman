package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/postgres"
)

// lostRunSweepInterval is how often the web process checks for runs
// whose worker has gone silent.
const lostRunSweepInterval = time.Minute

// runLostRunSweep is the web process's periodic backstop for a run whose worker
// stopped and never came back: normally a restarted worker fails its
// dead predecessor's runs itself, on the same schedule, so this only
// matters when no worker ever restarts. It waits out ci.WorkerLostAfter
// from its own first reachable database, the same way a worker waits
// out its own heartbeat loop before judging another worker lost — right
// after an outage every worker's last heartbeat looks equally stale, and
// they need a chance to report back in first.
func runLostRunSweep(ctx context.Context, database *postgres.DB, runs *ci.Service, log *slog.Logger) {
	var healthySince time.Time
	ticker := time.NewTicker(lostRunSweepInterval)
	defer ticker.Stop()
	for {
		if err := database.Ping(ctx); err != nil {
			healthySince = time.Time{}
		} else {
			if healthySince.IsZero() {
				healthySince = time.Now()
			}
			if time.Since(healthySince) >= ci.WorkerLostAfter {
				if n, err := runs.FailLostRuns(ctx, ci.WorkerLostAfter); err != nil {
					if ctx.Err() == nil {
						log.Warn("could not check for runs of lost workers", "error", err)
					}
				} else if n > 0 {
					log.Warn("failed runs whose worker stopped responding", "runs", n)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// waitReasonInterval is how often the web process notes what holds the runs
// still queued. It is short enough that a wait worth explaining is seen.
const waitReasonInterval = 10 * time.Second

func runWaitReasons(ctx context.Context, runs *ci.Service, log *slog.Logger) {
	ticker := time.NewTicker(waitReasonInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := runs.RecordWaitReasons(ctx); err != nil && ctx.Err() == nil {
				log.Warn("could not record why runs wait", "error", err)
			}
		}
	}
}
