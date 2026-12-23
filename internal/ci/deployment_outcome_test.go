package ci

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
	"github.com/mmrzaf/gitman/internal/postgres/pgtest"
	"github.com/mmrzaf/gitman/internal/repo"
)

const shipTags = "image: alpine:3.20\ntargets:\n  production:\n    tag: v*\nsteps:\n  - name: deploy\n    type: deploy\n    when: target\n    run: echo deployed\n  - name: verify\n    run: echo ok\n"

// deployHarness runs shipTags against PostgreSQL the way a worker would.
type deployHarness struct {
	*testing.T
	db  *postgres.DB
	svc *Service
}

func newDeployHarness(t *testing.T) deployHarness {
	t.Helper()
	db := pgtest.Open(t)
	seedRepo(t, db, "r1", "demo")
	svc := NewService(db)
	if err := svc.RegisterWorker(t.Context(), "worker", "host"); err != nil {
		t.Fatal(err)
	}
	return deployHarness{T: t, db: db, svc: svc}
}

func (h deployHarness) exec(query string, args ...any) {
	h.Helper()
	if _, err := h.db.Pool.Exec(h.Context(), query, args...); err != nil {
		h.Fatal(err)
	}
}

// queue creates a run of tag at a commit made of char.
func (h deployHarness) queue(tag, char string, trigger Trigger) *Created {
	h.Helper()
	var created *Created
	if err := h.db.Tx(h.Context(), func(tx postgres.Tx) error {
		var err error
		created, err = h.svc.CreateTx(h.Context(), tx, CreateParams{
			RepoID: "r1", Commit: strings.Repeat(char, 40), RefKind: git.KindTag, RefName: tag,
			Trigger: trigger, Pipeline: []byte(shipTags), Decision: repo.Decision{AllowDeploy: true},
		})
		return err
	}); err != nil {
		h.Fatal(err)
	}
	return created
}

func (h deployHarness) claim() *Claim {
	h.Helper()
	claim, err := h.svc.ClaimNext(h.Context(), "worker", time.Minute, []string{"alpine:3.20"})
	if err != nil {
		h.Fatal(err)
	}
	return claim
}

// deploy takes a claimed run through its deploy step.
func (h deployHarness) deploy(claim *Claim) {
	h.Helper()
	ctx, step, zero := h.Context(), claim.Steps[0], 0
	if err := h.svc.StepStarted(ctx, claim.RunID, step.ID); err != nil {
		h.Fatal(err)
	}
	if err := h.svc.BeginDeployment(ctx, claim.RunID, step.ID); err != nil {
		h.Fatal(err)
	}
	if err := h.svc.StepFinished(ctx, claim.RunID, step.ID, StepPassed, &zero); err != nil {
		h.Fatal(err)
	}
}

func (h deployHarness) ship(tag, char string, status Status) {
	h.Helper()
	h.queue(tag, char, TriggerManual)
	claim := h.claim()
	h.deploy(claim)
	if err := h.svc.Finish(h.Context(), claim.RunID, Outcome{Status: status}); err != nil {
		h.Fatal(err)
	}
}

func (h deployHarness) live() Deployment {
	h.Helper()
	live, err := h.svc.LiveForRepo(h.Context(), "r1")
	if err != nil || len(live) != 1 {
		h.Fatalf("live=%+v err=%v", live, err)
	}
	return live[0]
}

// The version a failed verification leaves in place is live, and says so:
// nothing else on the page would.
func TestDeploymentKeepsTheOutcomeOfItsRun(t *testing.T) {
	h := newDeployHarness(t)
	h.queue("v1.0.0", "a", TriggerPush)
	claim := h.claim()
	h.deploy(claim)
	if got := h.live(); got.Outcome != OutcomeRunning || got.Warning() != "" {
		t.Fatalf("while its run goes on, outcome=%q warning=%q", got.Outcome, got.Warning())
	}
	if err := h.svc.Finish(t.Context(), claim.RunID, Outcome{Status: StatusFailed}); err != nil {
		t.Fatal(err)
	}
	h.exec(`DELETE FROM runs`)
	if got := h.live(); got.Outcome != OutcomeFailed || got.Warning() == "" {
		t.Fatalf("after its run was pruned, outcome=%q warning=%q", got.Outcome, got.Warning())
	}
}

func TestDeploymentHistoryAndWhatARollbackReturnsTo(t *testing.T) {
	h := newDeployHarness(t)
	h.ship("v1.0.0", "a", StatusPassed)
	h.ship("v1.1.0", "b", StatusFailed)
	h.ship("v1.2.0", "c", StatusPassed)
	h.ship("v1.2.0", "c", StatusPassed)

	history, err := h.svc.DeploymentsOfTarget(t.Context(), "r1", "production", 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	var versions []string
	for _, d := range history {
		versions = append(versions, d.Version+" "+string(d.Outcome))
	}
	if got := strings.Join(versions, ", "); got != "v1.2.0 passed, v1.2.0 passed, v1.1.0 failed" {
		t.Fatalf("history = %s", got)
	}
	if rest, err := h.svc.DeploymentsOfTarget(t.Context(), "r1", "production", 3, 3); err != nil || len(rest) != 1 || rest[0].Version != "v1.0.0" {
		t.Fatalf("next page = %+v, %v", rest, err)
	}

	// Neither the same version deployed twice nor one that failed is a
	// version to go back to.
	previous, err := h.svc.PreviousForRepo(t.Context(), "r1")
	if err != nil || previous["production"].Version != "v1.0.0" {
		t.Fatalf("previous = %+v, %v", previous, err)
	}
}

// Comparing a tag with itself always says "up to date". A target that
// ships tags is compared with the newest one it matches instead.
func TestTagTargetFollowsTheNewestMatchingTag(t *testing.T) {
	h := newDeployHarness(t)
	h.ship("v1.9.0", "a", StatusPassed)
	for name, char := range map[string]string{"v1.9.0": "a", "v1.10.0": "b", "nightly": "c"} {
		h.exec(`INSERT INTO refs (repo_id, kind, name, commit_hash) VALUES ('r1', 'tag', $1, repeat($2, 40))`, name, char)
	}
	if got := h.live(); got.FollowsKind != git.KindTag || got.FollowsName != "v1.10.0" {
		t.Fatalf("follows %s %s, want tag v1.10.0", got.FollowsKind, got.FollowsName)
	}
}

// A pushed run a newer deployment has overtaken is ended before it builds,
// while the same run asked for by a person goes back on purpose.
func TestSupersededDeployEndsBeforeItStarts(t *testing.T) {
	h := newDeployHarness(t)
	old := h.queue("v1.0.0", "a", TriggerPush)
	h.exec(`UPDATE runs SET queued_at = now() + interval '1 hour' WHERE id = $1`, old.ID)
	h.queue("v1.1.0", "b", TriggerPush)
	claim := h.claim()
	h.deploy(claim)
	if err := h.svc.Finish(t.Context(), claim.RunID, Outcome{Status: StatusPassed}); err != nil {
		t.Fatal(err)
	}
	if next := h.claim(); next != nil {
		t.Fatalf("claimed run %d, which could only refuse to deploy", next.Number)
	}
	run, err := h.svc.Run(t.Context(), "r1", old.Number)
	if err != nil || run.Status != StatusCancelled || run.Reason != SupersededReason || run.Steps[0].Status != StepCancelled {
		t.Fatalf("superseded run = %+v, %v", run, err)
	}
	back := h.queue("v1.0.0", "a", TriggerManual)
	if next := h.claim(); next == nil || next.RunID != back.ID {
		t.Fatalf("a person's run of an older version was not claimed: %+v", next)
	}
}

func TestRunRemembersWhyItWaited(t *testing.T) {
	h := newDeployHarness(t)
	ctx := context.Background()
	run := h.queue("v1.0.0", "a", TriggerPush)
	reason := func() string {
		t.Helper()
		if err := h.svc.RecordWaitReasons(ctx); err != nil {
			t.Fatal(err)
		}
		detail, err := h.svc.Run(ctx, "r1", run.Number)
		if err != nil {
			t.Fatal(err)
		}
		return detail.WaitReason
	}
	if got := reason(); got != "" {
		t.Fatalf("a run just queued already waits because %q", got)
	}
	h.exec(`UPDATE runs SET queued_at = now() - interval '1 minute'`)
	if err := h.svc.SetWorkerReadiness(ctx, "worker", true, "Ready", nil); err != nil {
		t.Fatal(err)
	}
	const missing = "no ready worker had the required image docker.io/library/alpine:3.20"
	if got := reason(); got != missing {
		t.Fatalf("reason = %q, want %q", got, missing)
	}
	// What needed a person is still the answer after the short wait for a
	// turn that follows it.
	if err := h.svc.SetWorkerReadiness(ctx, "worker", true, "Ready", []string{"alpine:3.20"}); err != nil {
		t.Fatal(err)
	}
	if got := reason(); got != missing {
		t.Fatalf("reason = %q after the image arrived, want %q", got, missing)
	}

	h.exec(`UPDATE runs SET wait_reason = ''`)
	h.exec(`INSERT INTO repository_operations (id, kind, repo_id, payload) VALUES ('op', 'delete', 'r1', '{}')`)
	if got := reason(); got != "the repository had an unfinished operation" {
		t.Fatalf("reason = %q while an operation holds the repository", got)
	}
	if block, err := h.svc.QueuedBlock(ctx, run.ID); err != nil || block == nil || block.Kind != BlockOperation {
		t.Fatalf("block = %+v, %v", block, err)
	}
}
