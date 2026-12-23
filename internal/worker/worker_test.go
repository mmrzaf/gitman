package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
	"github.com/mmrzaf/gitman/internal/postgres/pgtest"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
)

// TestRetryBrieflyRecoversFromATransientFailure covers what Worker.stop
// relies on to record itself stopped even when the database refuses the
// first try or two: Run's deferred call to it has no context left to
// retry against forever the way finish does.
func TestRetryBrieflyRecoversFromATransientFailure(t *testing.T) {
	calls := 0
	err := retryBriefly(context.Background(), 4, time.Millisecond, func(context.Context) error {
		calls++
		if calls < 3 {
			return errors.New("database is down")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("retryBriefly = %v, want nil after recovering", err)
	}
	if calls != 3 {
		t.Fatalf("op was called %d times, want exactly 3 (stop retrying once it succeeds)", calls)
	}
}

func TestRetryBrieflyGivesUpAfterItsAttemptsAreExhausted(t *testing.T) {
	calls := 0
	sentinel := errors.New("database is down")
	err := retryBriefly(context.Background(), 3, time.Millisecond, func(context.Context) error {
		calls++
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("retryBriefly = %v, want the last attempt's error", err)
	}
	if calls != 3 {
		t.Fatalf("op was called %d times, want exactly 3, not retried forever", calls)
	}
}

// An outage at shutdown must not make a worker wait through every retry
// delay once the shutdown budget has expired.
func TestRetryBrieflyHonorsCancellationBetweenAttempts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	start := time.Now()
	err := retryBriefly(ctx, 5, time.Second, func(context.Context) error {
		calls++
		cancel()
		return errors.New("database unavailable")
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("retry after cancel: calls=%d, err=%v", calls, err)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("retry waited after cancellation")
	}
}

func TestRetryBrieflyDoesNotCallOperationWithExpiredContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := retryBriefly(ctx, 4, time.Second, func(context.Context) error {
		calls++
		return nil
	})
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("expired retry: calls=%d, err=%v", calls, err)
	}
}

// TestFinishStoresAValidSummary keeps the worker's finish path preserving a
// valid summary when it records the run's end.
func TestFinishStoresAValidSummary(t *testing.T) {
	ctx := context.Background()
	database := pgtest.Open(t)
	if _, err := database.Pool.Exec(ctx, `INSERT INTO repos (id, name) VALUES ('r1', 'demo')`); err != nil {
		t.Fatal(err)
	}
	svc := ci.NewService(database)
	err := database.Tx(ctx, func(tx postgres.Tx) error {
		_, err := svc.CreateTx(ctx, tx, ci.CreateParams{
			RepoID: "r1", Commit: strings.Repeat("a", 40), RefKind: git.KindBranch, RefName: "main",
			Trigger: ci.TriggerPush, Pipeline: []byte("image: alpine:3.20\nsteps:\n  - name: test\n    run: 'true'\n"),
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	w := New(Config{}, database, svc, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := svc.RegisterWorker(ctx, w.id, "host"); err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNext(ctx, w.id, 30*time.Minute, []string{"alpine:3.20"})
	if err != nil || claim == nil {
		t.Fatalf("ClaimNext = %v, %v", claim, err)
	}

	outcome := ci.Outcome{Status: ci.StatusPassed, Summary: map[string]string{"image": "demo:v1"}}
	if !w.finish(ctx, claim.RunID, outcome, w.log) {
		t.Fatal("finish gave up")
	}
	var status, reason, summary string
	if err := database.Pool.QueryRow(ctx, `
		SELECT r.status, r.reason, s.value
		FROM runs r JOIN run_summary s ON s.run_id = r.id AND s.key = 'image'
		WHERE r.id = $1`, claim.RunID).Scan(&status, &reason, &summary); err != nil {
		t.Fatal(err)
	}
	if status != "passed" || reason != "" || summary != "demo:v1" {
		t.Fatalf("run = %s %q summary=%q", status, reason, summary)
	}
}

// queueRun creates repository r1 and one queued run in it.
func queueRun(t *testing.T, database *postgres.DB, svc *ci.Service) {
	t.Helper()
	ctx := context.Background()
	if _, err := database.Pool.Exec(ctx, `INSERT INTO repos (id, name) VALUES ('r1', 'demo')`); err != nil {
		t.Fatal(err)
	}
	err := database.Tx(ctx, func(tx postgres.Tx) error {
		_, err := svc.CreateTx(ctx, tx, ci.CreateParams{
			RepoID: "r1", Commit: strings.Repeat("a", 40), RefKind: git.KindBranch, RefName: "main",
			Trigger: ci.TriggerPush, Pipeline: []byte("image: alpine:3.20\nsteps:\n  - name: test\n    run: 'true'\n"),
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func runStatus(t *testing.T, database *postgres.DB) string {
	t.Helper()
	var status string
	if err := database.Pool.QueryRow(context.Background(), `SELECT status FROM runs`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// TestDrainClaimsNothingWhileDockerIsDown is a worker whose Docker daemon
// is down: it must leave queued runs for other workers, not claim each
// one only to fail it.
func TestDrainClaimsNothingWhileDockerIsDown(t *testing.T) {
	database := pgtest.Open(t)
	svc := ci.NewService(database)
	queueRun(t, database, svc)
	fake := newFakeDocker(t, "alpine:3.20")
	t.Setenv("FAKE_DOCKER_DOWN", "1")
	w := New(Config{WorkspaceRoot: t.TempDir()}, database, svc, nil, fake.docker, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := svc.RegisterWorker(context.Background(), w.id, "host"); err != nil {
		t.Fatal(err)
	}
	w.drain(context.Background(), context.Background())
	if status := runStatus(t, database); status != "queued" {
		t.Fatalf("run status = %s; want it left queued", status)
	}
}

// TestBeatWaitsBeforeJudgingOtherWorkers is a database back after an
// outage longer than ci.WorkerLostAfter: every worker's last heartbeat is stale,
// including those of workers still running their runs. The first worker
// to reach the database again must not fail their runs before they have
// had the chance to heartbeat too.
func TestBeatWaitsBeforeJudgingOtherWorkers(t *testing.T) {
	ctx := context.Background()
	database := pgtest.Open(t)
	svc := ci.NewService(database)
	queueRun(t, database, svc)
	if err := svc.RegisterWorker(ctx, "other", "host"); err != nil {
		t.Fatal(err)
	}
	if claim, err := svc.ClaimNext(ctx, "other", 30*time.Minute, []string{"alpine:3.20"}); err != nil || claim == nil {
		t.Fatalf("ClaimNext = %v, %v", claim, err)
	}
	if _, err := database.Pool.Exec(ctx, `UPDATE workers SET heartbeat_at = now() - interval '5 minutes'`); err != nil {
		t.Fatal(err)
	}

	w := New(Config{}, database, svc, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := svc.RegisterWorker(ctx, w.id, "host"); err != nil {
		t.Fatal(err)
	}
	// Its own heartbeats have only just started succeeding again.
	w.beat(ctx)
	if status := runStatus(t, database); status != "running" {
		t.Fatalf("run status = %s right after the database came back; want running", status)
	}
	// Once it has been heartbeating for ci.WorkerLostAfter, a worker still silent
	// is lost.
	w.healthySince.Store(time.Now().Add(-ci.WorkerLostAfter - time.Second).UnixNano())
	w.beat(ctx)
	if status := runStatus(t, database); status != "failed" {
		t.Fatalf("run status = %s; want failed once the other worker stayed silent", status)
	}
}

// TestHeartbeatKeepsBeatingWhileCleanupIsStuck is a cleanup pass that
// cannot finish — here a "docker ps" that never answers; on a real host,
// removing a very large workspace. The worker's heartbeat must go on
// meanwhile, or other workers would fail its live runs as lost.
func TestHeartbeatKeepsBeatingWhileCleanupIsStuck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	database := pgtest.Open(t)
	svc := ci.NewService(database)
	fake := newFakeDocker(t)
	t.Setenv("FAKE_DOCKER_HANG", "ps")
	w := New(Config{WorkspaceRoot: t.TempDir()}, database, svc, nil, fake.docker, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.heartbeatEvery, w.cleanupEvery = 50*time.Millisecond, 50*time.Millisecond
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, ctx) }()

	time.Sleep(time.Second)
	var sinceStart time.Duration
	if err := database.Pool.QueryRow(ctx, `
		SELECT extract(epoch FROM heartbeat_at - started_at) * interval '1 second' FROM workers WHERE id = $1
	`, w.id).Scan(&sinceStart); err != nil {
		t.Fatal(err)
	}
	cancel()
	<-done
	if sinceStart < 700*time.Millisecond {
		t.Fatalf("last heartbeat %s after start; the heartbeat stopped while cleanup was stuck", sinceStart)
	}
}

func TestDrainClaimsNothingWhileImageOperationHoldsTheHostLock(t *testing.T) {
	database := pgtest.Open(t)
	svc := ci.NewService(database)
	queueRun(t, database, svc)
	fake := newFakeDocker(t, "alpine:3.20")
	root := t.TempDir()
	unlock, locked, err := hostExecutionLock(root, true)
	if err != nil || !locked {
		t.Fatalf("host lock = %v, %v", locked, err)
	}
	defer unlock()
	w := New(Config{WorkspaceRoot: root}, database, svc, nil, fake.docker, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := svc.RegisterWorker(context.Background(), w.id, "host"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	w.drain(ctx, ctx)
	if status := runStatus(t, database); status != "queued" {
		t.Fatalf("run status = %s; want it left queued while the host lock is held", status)
	}
}

// A worker asked to stop finishes the run it is on and claims no other:
// upgrading Gitman must not cut a deployment in half. Only halting it stops
// that run.
func TestStoppingWorkerFinishesItsRun(t *testing.T) {
	const pipeline = "image: alpine:3.20\nsteps:\n  - name: long\n    run: echo started; sleep 1\n  - name: after\n    run: echo after\n"
	for _, test := range []struct {
		name string
		halt bool
		want ci.Status
	}{
		{name: "drains", want: ci.StatusPassed},
		{name: "halted", halt: true, want: ci.StatusFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			// The fixture's own run stays claimed by its worker; this
			// worker is given two more, and stops during the first.
			f := newRunFixture(t, pipeline, "alpine:3.20")
			served := t.TempDir()
			if err := os.Symlink(strings.TrimPrefix(f.url, "file://"), filepath.Join(served, "demo.git")); err != nil {
				t.Fatal(err)
			}
			for _, ref := range []string{"first", "second"} {
				if err := f.db.Tx(ctx, func(tx postgres.Tx) error {
					_, err := f.svc.CreateTx(ctx, tx, ci.CreateParams{RepoID: "demo", Commit: f.claim.Commit,
						RefKind: git.KindBranch, RefName: ref, Trigger: ci.TriggerManual, Pipeline: []byte(pipeline)})
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			run := func(number int64) *ci.RunDetail {
				detail, err := f.svc.Run(ctx, "demo", number)
				if err != nil {
					t.Fatal(err)
				}
				return detail
			}

			w := New(Config{WorkspaceRoot: shortTempDir(t), WebURL: "file://" + served, DefaultTimeout: time.Minute},
				f.db, f.svc, reposvc.NewService(f.db, nil, strings.Repeat("0", 64)), f.fake.docker, slog.New(slog.NewTextHandler(io.Discard, nil)))
			taking, stopTaking := context.WithCancel(ctx)
			defer stopTaking()
			halt, stopWork := context.WithCancel(ctx)
			defer stopWork()
			done := make(chan error, 1)
			go func() { done <- w.Run(taking, halt) }()
			for deadline := time.Now().Add(20 * time.Second); !strings.Contains(stepLog(t, f.svc, run(2).Steps[0].ID), "started"); time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the run did not start: %+v", run(2).Summary)
				}
			}
			stopTaking()
			if test.halt {
				stopWork()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the worker did not stop")
			}
			if got := run(2); got.Status != test.want {
				t.Fatalf("the run in progress ended %s (%s), want %s", got.Status, got.Reason, test.want)
			}
			if got := run(3); got.Status != ci.StatusQueued {
				t.Fatalf("a stopping worker took another run: %s", got.Status)
			}
		})
	}
}
