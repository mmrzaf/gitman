package ci

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/id"
	"github.com/mmrzaf/gitman/internal/postgres"
)

func allocateRunNumber(ctx context.Context, tx postgres.Querier, repoID string) (int64, error) {
	var number int64
	if err := tx.QueryRow(ctx,
		`UPDATE repos SET run_counter = run_counter + 1 WHERE id = $1 RETURNING run_counter`,
		repoID).Scan(&number); err != nil {
		return 0, fmt.Errorf("allocate run number: %w", postgres.NormalizeNotFound(err))
	}
	return number, nil
}

func insertRun(ctx context.Context, tx postgres.Querier, run *Created, p CreateParams, number int64, finished bool, timeout time.Duration) error {
	images := []string{}
	if cfg, err := Parse(p.Pipeline); err == nil {
		images = append(images, cfg.Image)
		images = append(images, cfg.Requires...)
	}
	variables, err := snapshotVariables(ctx, tx)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO runs (id, repo_id, number, commit_hash, ref_kind, ref_name, trigger, triggered_by, push_id,
		                  status, reason, target, version, allow_secrets, pipeline, finished_at, timeout_ns, required_images,
		                  instance_variables, token_name)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), NULLIF($9, ''), $10, $11, $12, $13, $14,
		        $16::bytea, CASE WHEN $15 THEN now() END, $17, $18, $19::jsonb, $20)
	`, run.ID, p.RepoID, number, p.Commit, string(p.RefKind), p.RefName, p.Trigger, p.PersonID, p.PushID,
		run.Status, run.Reason, run.Target, run.Version, p.Decision.AllowSecrets, finished, p.Pipeline, int64(timeout), normalizeImages(images),
		variables, p.TokenName)
	if err != nil {
		return fmt.Errorf("insert run: %w", err)
	}
	return nil
}

func insertStep(ctx context.Context, tx postgres.Querier, runID string, index int, name string, kind StepKind, status StepStatus) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO steps (id, run_id, index, name, status, type) VALUES ($1, $2, $3, $4, $5, $6)
	`, id.New(), runID, index, name, status, kind)
	if err != nil {
		return fmt.Errorf("insert step: %w", err)
	}
	return nil
}

func notifyRun(ctx context.Context, tx postgres.Querier, runID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, NotifyChannel, runID); err != nil {
		return fmt.Errorf("notify run: %w", err)
	}
	return nil
}

// supersedeQueued cancels queued runs for the same ref that are older
// than beforeNumber — every one, given math.MaxInt64 — and returns their
// IDs so the caller can notify each. A run already picked up by a
// worker keeps running: stopping work in progress is a person's
// decision, not a side effect of a push.
func supersedeQueued(ctx context.Context, tx postgres.Querier, repoID string, refKind git.Kind, refName string, beforeNumber int64, reason string) ([]string, error) {
	rows, err := tx.Query(ctx, `
		UPDATE runs SET status = 'cancelled', reason = $5, finished_at = now()
		WHERE repo_id = $1 AND ref_kind = $2 AND ref_name = $3 AND status = 'queued' AND number < $4
		RETURNING id
	`, repoID, string(refKind), refName, beforeNumber, reason)
	if err != nil {
		return nil, fmt.Errorf("supersede runs: %w", err)
	}
	var ids []string
	for rows.Next() {
		var runID string
		if err := rows.Scan(&runID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan superseded run: %w", err)
		}
		ids = append(ids, runID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("supersede runs: %w", err)
	}
	for _, runID := range ids {
		if _, err := tx.Exec(ctx, `UPDATE steps SET status = 'cancelled' WHERE run_id = $1 AND status = 'pending'`, runID); err != nil {
			return nil, fmt.Errorf("cancel superseded steps: %w", err)
		}
	}
	return ids, nil
}

const summaryColumns = `
	r.id, repos.name, r.number, r.ref_kind, r.ref_name, r.commit_hash, r.trigger, r.status, r.reason, r.target,
	COALESCE(p.username, ''), r.token_name, r.queued_at, r.started_at, r.finished_at,
	(EXISTS(SELECT 1 FROM deployments WHERE run_id = r.id)
	 OR EXISTS(SELECT 1 FROM steps s WHERE s.run_id = r.id AND s.type = 'deploy' AND s.status = 'passed'))
`

func scanSummary(row interface{ Scan(...any) error }) (Summary, error) {
	var s Summary
	err := row.Scan(&s.ID, &s.RepoName, &s.Number, &s.RefKind, &s.RefName, &s.Commit, &s.Trigger, &s.Status, &s.Reason, &s.Target,
		&s.Actor, &s.Token, &s.QueuedAt, &s.StartedAt, &s.FinishedAt, &s.Deployed)
	return s, err
}

func selectInProgressForRepos(ctx context.Context, q postgres.Querier, repoIDs []string, limit int) ([]Summary, error) {
	rows, err := q.Query(ctx, `
		SELECT `+summaryColumns+`
		FROM runs r
		JOIN repos ON repos.id = r.repo_id
		LEFT JOIN people p ON p.id = r.triggered_by
		WHERE r.status IN ('queued', 'running') AND r.repo_id = ANY($1)
		ORDER BY COALESCE(r.started_at, r.queued_at) DESC
		LIMIT $2
	`, repoIDs, limit)
	if err != nil {
		return nil, fmt.Errorf("list in-progress runs: %w", err)
	}
	defer rows.Close()
	var result []Summary
	for rows.Next() {
		s, err := scanSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

func selectRunsForRepo(ctx context.Context, q postgres.Querier, repoID string, f RunFilter, before int64, limit int) ([]Summary, error) {
	rows, err := q.Query(ctx, `
		SELECT `+summaryColumns+`
		FROM runs r
		JOIN repos ON repos.id = r.repo_id
		LEFT JOIN people p ON p.id = r.triggered_by
		WHERE r.repo_id = $1 AND ($2 = 0 OR r.number < $2) AND ($4 = '' OR r.commit_hash = $4)
		  AND ($5 = '' OR r.status = $5) AND ($6 = '' OR r.ref_kind = $6) AND ($7 = '' OR r.ref_name = $7)
		  AND ($8 = '' OR r.target = $8)
		ORDER BY r.number DESC
		LIMIT $3
	`, repoID, before, limit, f.Commit, string(f.Status), string(f.RefKind), f.RefName, f.Target)
	if err != nil {
		return nil, fmt.Errorf("list runs for %s: %w", repoID, err)
	}
	defer rows.Close()
	var result []Summary
	for rows.Next() {
		s, err := scanSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

func selectRunTargets(ctx context.Context, q postgres.Querier, repoID string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT target FROM runs WHERE repo_id = $1 AND target <> '' ORDER BY target`, repoID)
	if err != nil {
		return nil, fmt.Errorf("list targets: %w", err)
	}
	targets, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list targets: %w", err)
	}
	return targets, nil
}

// refKey identifies one branch or tag within a repository, for keying a
// map of per-ref results.
func refKey(kind git.Kind, name string) string { return string(kind) + "/" + name }

func selectLatestHeadRunPerRef(ctx context.Context, q postgres.Querier, repoID string) (map[string]Summary, error) {
	rows, err := q.Query(ctx, `
		SELECT DISTINCT ON (r.ref_kind, r.ref_name) `+summaryColumns+`
		FROM runs r
		JOIN repos ON repos.id = r.repo_id
		LEFT JOIN people p ON p.id = r.triggered_by
		WHERE r.repo_id = $1 AND EXISTS (SELECT 1 FROM refs head WHERE head.repo_id = r.repo_id AND head.kind = r.ref_kind AND head.name = r.ref_name AND head.commit_hash = r.commit_hash)
		ORDER BY r.ref_kind, r.ref_name, r.number DESC
	`, repoID)
	if err != nil {
		return nil, fmt.Errorf("list latest runs per ref: %w", err)
	}
	defer rows.Close()
	result := map[string]Summary{}
	for rows.Next() {
		s, err := scanSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		result[refKey(s.RefKind, s.RefName)] = s
	}
	return result, rows.Err()
}

// selectRunsOfRef returns the newest limit runs of one branch or tag,
// newest first.
func selectRunsOfRef(ctx context.Context, q postgres.Querier, repoID string, kind git.Kind, name string, limit int) ([]Summary, error) {
	rows, err := q.Query(ctx, `
		SELECT `+summaryColumns+`
		FROM runs r
		JOIN repos ON repos.id = r.repo_id
		LEFT JOIN people p ON p.id = r.triggered_by
		WHERE r.repo_id = $1 AND r.ref_kind = $2 AND r.ref_name = $3
		ORDER BY r.number DESC
		LIMIT $4
	`, repoID, string(kind), name, limit)
	if err != nil {
		return nil, fmt.Errorf("list runs of %s %s: %w", kind, name, err)
	}
	defer rows.Close()
	var result []Summary
	for rows.Next() {
		s, err := scanSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		result = append(result, s)
	}
	return result, rows.Err()
}

// selectLatestRunsForRepos returns each repository's most recently created
// run, regardless of whether it came from a branch, tag or manual trigger.
func selectLatestRunsForRepos(ctx context.Context, q postgres.Querier, repoIDs []string) (map[string]Summary, error) {
	rows, err := q.Query(ctx, `
        SELECT DISTINCT ON (r.repo_id) r.repo_id, `+summaryColumns+`
        FROM runs r
        JOIN repos ON repos.id = r.repo_id
        LEFT JOIN people p ON p.id = r.triggered_by
        WHERE r.repo_id = ANY($1)
        ORDER BY r.repo_id, r.number DESC
    `, repoIDs)
	if err != nil {
		return nil, fmt.Errorf("list latest runs: %w", err)
	}
	defer rows.Close()
	result := map[string]Summary{}
	for rows.Next() {
		var repoID string
		var s Summary
		if err := rows.Scan(&repoID, &s.ID, &s.RepoName, &s.Number, &s.RefKind, &s.RefName, &s.Commit, &s.Trigger, &s.Status, &s.Reason, &s.Target,
			&s.Actor, &s.Token, &s.QueuedAt, &s.StartedAt, &s.FinishedAt, &s.Deployed); err != nil {
			return nil, fmt.Errorf("scan latest run: %w", err)
		}
		result[repoID] = s
	}
	return result, rows.Err()
}

// selectLatestRunPerCommit returns the newest run of each of commits,
// keyed by commit; a commit no run was made for is left out.
func selectLatestRunPerCommit(ctx context.Context, q postgres.Querier, repoID string, commits []string) (map[string]Summary, error) {
	rows, err := q.Query(ctx, `
		SELECT DISTINCT ON (r.commit_hash) `+summaryColumns+`
		FROM runs r
		JOIN repos ON repos.id = r.repo_id
		LEFT JOIN people p ON p.id = r.triggered_by
		WHERE r.repo_id = $1 AND r.commit_hash = ANY($2)
		ORDER BY r.commit_hash, r.number DESC
	`, repoID, commits)
	if err != nil {
		return nil, fmt.Errorf("list latest runs per commit: %w", err)
	}
	defer rows.Close()
	result := map[string]Summary{}
	for rows.Next() {
		s, err := scanSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		result[s.Commit] = s
	}
	return result, rows.Err()
}

// selectLiveDeployments returns the latest deployment for every
// repository and target, or, with repoID, for one repository's targets.
func selectLiveDeployments(ctx context.Context, q postgres.Querier, repoID string) ([]Deployment, error) {
	return queryLiveDeployments(ctx, q, `d.repo_id = $1`, repoID)
}

// selectLiveDeploymentsForRepos is selectLiveDeployments, restricted to
// repoIDs — the instance-wide board for someone who cannot necessarily
// see every repository.
func selectLiveDeploymentsForRepos(ctx context.Context, q postgres.Querier, repoIDs []string) ([]Deployment, error) {
	return queryLiveDeployments(ctx, q, `d.repo_id = ANY($1)`, repoIDs)
}

// queryLiveDeployments lists the latest deployment of each target of the
// repositories where selects, with the ref each target follows now: that
// of the latest run that resolved to it and was admitted, or for a target
// that ships tags the newest tag it matches. A run refused at creation, such
// as a manual run of a ref no rule lets deploy, never started and does not
// count. A target with no such run follows the ref its deployment came from.
func queryLiveDeployments(ctx context.Context, q postgres.Querier, where string, arg any) ([]Deployment, error) {
	rows, err := q.Query(ctx, `
		SELECT live.*, COALESCE(f.ref_kind, live.source_kind), COALESCE(f.ref_name, live.source_name),
		       CASE WHEN f.ref_kind = 'tag' THEN f.pipeline END
		FROM (
			SELECT DISTINCT ON (d.repo_id, d.target) `+deploymentColumns+`
			FROM deployments d
			LEFT JOIN runs r ON r.id = d.run_id
			LEFT JOIN people p ON p.id = d.person_id
			WHERE `+where+`
			ORDER BY d.repo_id, d.target, d.created_at DESC, d.id DESC
		) live
		LEFT JOIN LATERAL (
			SELECT runs.ref_kind, runs.ref_name, runs.pipeline FROM runs
			WHERE runs.repo_id = live.repo_id AND runs.target = live.target AND runs.started_at IS NOT NULL
			ORDER BY runs.queued_at DESC, runs.number DESC
			LIMIT 1
		) f ON true
		ORDER BY live.repo_id, live.target
	`, arg)
	if err != nil {
		return nil, fmt.Errorf("list live deployments: %w", err)
	}
	defer rows.Close()
	var result []Deployment
	for rows.Next() {
		var d Deployment
		if err := rows.Scan(append(d.columns(), &d.FollowsKind, &d.FollowsName, &d.pipeline)...); err != nil {
			return nil, fmt.Errorf("scan deployment: %w", err)
		}
		result = append(result, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return result, followNewestTags(ctx, q, result)
}

// deploymentColumns are a deployment d's columns, with its run r and
// person p joined, in the order columns scans them.
const deploymentColumns = `
	d.repo_id, d.id, d.target, d.version, d.commit_hash, d.source_kind, d.source_name,
	COALESCE(r.number, 0) AS number, COALESCE(p.username, '') AS person, d.created_at, d.outcome
`

func (d *Deployment) columns() []any {
	return []any{&d.RepoID, &d.ID, &d.Target, &d.Version, &d.Commit, &d.SourceKind, &d.SourceName,
		&d.RunNumber, &d.Person, &d.At, &d.Outcome}
}

// followNewestTags points the live deployments of targets that ship tags
// at the newest tag each matches.
func followNewestTags(ctx context.Context, q postgres.Querier, live []Deployment) error {
	var repoIDs []string
	for _, d := range live {
		if d.FollowsKind == git.KindTag && len(d.pipeline) > 0 && !slices.Contains(repoIDs, d.RepoID) {
			repoIDs = append(repoIDs, d.RepoID)
		}
	}
	if len(repoIDs) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT repo_id, name FROM refs WHERE repo_id = ANY($1) AND kind = 'tag'`, repoIDs)
	if err != nil {
		return fmt.Errorf("list tags of deployed repositories: %w", err)
	}
	defer rows.Close()
	tags := map[string][]string{}
	for rows.Next() {
		var repoID, name string
		if err := rows.Scan(&repoID, &name); err != nil {
			return fmt.Errorf("scan tag: %w", err)
		}
		tags[repoID] = append(tags[repoID], name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range live {
		live[i].followNewestTag(tags[live[i].RepoID])
	}
	return nil
}

func selectDeployment(ctx context.Context, q postgres.Querier, repoID, deploymentID string) (Deployment, error) {
	var d Deployment
	err := q.QueryRow(ctx, `
		SELECT `+deploymentColumns+`
		FROM deployments d
		LEFT JOIN runs r ON r.id = d.run_id
		LEFT JOIN people p ON p.id = d.person_id
		WHERE d.repo_id = $1 AND d.id = $2
	`, repoID, deploymentID).Scan(d.columns()...)
	return d, postgres.NormalizeNotFound(err)
}

// selectDeploymentsOfTarget returns a target's deployments, newest first,
// up to limit, starting after the first skip.
func selectDeploymentsOfTarget(ctx context.Context, q postgres.Querier, repoID, target string, skip, limit int) ([]Deployment, error) {
	return queryDeployments(ctx, q, `
		SELECT `+deploymentColumns+`
		FROM deployments d
		LEFT JOIN runs r ON r.id = d.run_id
		LEFT JOIN people p ON p.id = d.person_id
		WHERE d.repo_id = $1 AND d.target = $2
		ORDER BY d.created_at DESC, d.id DESC
		OFFSET $3 LIMIT $4
	`, repoID, target, skip, limit)
}

// previousDeployments selects, for each target, the deployment a rollback
// would return to: the latest one of another commit than the live one's
// that no later step of its run is known to have failed after.
const previousDeployments = `
	SELECT DISTINCT ON (d.repo_id, d.target) d.*
	FROM deployments d
	JOIN (
		SELECT DISTINCT ON (repo_id, target) repo_id, target, commit_hash
		FROM deployments ORDER BY repo_id, target, created_at DESC, id DESC
	) live ON live.repo_id = d.repo_id AND live.target = d.target AND live.commit_hash <> d.commit_hash
	WHERE d.outcome IN ('', 'passed')
	ORDER BY d.repo_id, d.target, d.created_at DESC, d.id DESC
`

func selectPreviousDeployments(ctx context.Context, q postgres.Querier, repoIDs []string) ([]Deployment, error) {
	return queryDeployments(ctx, q, `
		SELECT `+deploymentColumns+`
		FROM (`+previousDeployments+`) d
		LEFT JOIN runs r ON r.id = d.run_id
		LEFT JOIN people p ON p.id = d.person_id
		WHERE d.repo_id = ANY($1)
	`, repoIDs)
}

// selectKeptDeployments returns the deployments retention never removes: the
// live one of every target, and the one a rollback would return to.
func selectKeptDeployments(ctx context.Context, q postgres.Querier) ([]string, error) {
	rows, err := q.Query(ctx, `
		(SELECT DISTINCT ON (repo_id, target) id FROM deployments ORDER BY repo_id, target, created_at DESC, id DESC)
		UNION
		SELECT id FROM (`+previousDeployments+`) previous
	`)
	if err != nil {
		return nil, fmt.Errorf("list kept deployments: %w", err)
	}
	kept, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list kept deployments: %w", err)
	}
	return kept, nil
}

func queryDeployments(ctx context.Context, q postgres.Querier, query string, args ...any) ([]Deployment, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	defer rows.Close()
	var result []Deployment
	for rows.Next() {
		var d Deployment
		if err := rows.Scan(d.columns()...); err != nil {
			return nil, fmt.Errorf("scan deployment: %w", err)
		}
		result = append(result, d)
	}
	return result, rows.Err()
}

func selectLatestDeploymentPerRef(ctx context.Context, q postgres.Querier, repoID string) (map[string]Deployment, error) {
	rows, err := q.Query(ctx, `
		SELECT DISTINCT ON (d.source_kind, d.source_name) `+deploymentColumns+`
		FROM deployments d
		LEFT JOIN runs r ON r.id = d.run_id
		LEFT JOIN people p ON p.id = d.person_id
		WHERE d.repo_id = $1 AND d.source_kind <> ''
		ORDER BY d.source_kind, d.source_name, d.created_at DESC, d.id DESC
	`, repoID)
	if err != nil {
		return nil, fmt.Errorf("list latest deployments per ref: %w", err)
	}
	defer rows.Close()
	result := map[string]Deployment{}
	for rows.Next() {
		var d Deployment
		if err := rows.Scan(d.columns()...); err != nil {
			return nil, fmt.Errorf("scan deployment: %w", err)
		}
		result[refKey(d.SourceKind, d.SourceName)] = d
	}
	return result, rows.Err()
}

// SupersededReason ends a pushed run whose target a newer run has already
// deployed: going back is something a person asks for, by running it.
const SupersededReason = "A newer run already deployed this target."

// cancelSupersededDeploys ends the queued runs whose deploy step could only
// refuse to deploy, by the rule BeginDeployment applies, instead of
// building them first.
func cancelSupersededDeploys(ctx context.Context, tx postgres.Tx) error {
	rows, err := tx.Query(ctx, `
		UPDATE runs SET status = 'cancelled', reason = $1, finished_at = now()
		WHERE id IN (
			SELECT r.id FROM runs r
			JOIN deployment_targets t ON t.repo_id = r.repo_id AND t.target = r.target AND t.latest_run_number > r.number
			WHERE r.status = 'queued' AND r.trigger = 'push'
			  AND EXISTS (SELECT 1 FROM steps s WHERE s.run_id = r.id AND s.type = 'deploy' AND s.status = 'pending')
			FOR UPDATE OF r SKIP LOCKED
		)
		RETURNING id
	`, SupersededReason)
	if err != nil {
		return fmt.Errorf("cancel superseded deploys: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("cancel superseded deploys: %w", err)
	}
	for _, runID := range ids {
		if err := settleOpenSteps(ctx, tx, runID, StepCancelled, StepCancelled); err != nil {
			return err
		}
		if err := notifyRun(ctx, tx, runID); err != nil {
			return err
		}
	}
	return nil
}

// claimNextRun marks the oldest queued run as running for workerID and
// returns it. SKIP LOCKED lets any number of workers claim concurrently
// without ever taking the same run. It returns postgres.ErrNotFound when
// nothing is queued.
func claimNextRun(ctx context.Context, tx postgres.Tx, workerID, fetchTokenHash string, timeout time.Duration, images []string) (*Claim, error) {
	rows, err := tx.Query(ctx, `SELECT repo_id FROM runs WHERE NOT (SELECT maintenance FROM instance) AND status='queued' AND required_images <@ $1::text[] AND NOT EXISTS(SELECT 1 FROM repository_operations o WHERE o.repo_id=runs.repo_id AND o.completed_at IS NULL) GROUP BY repo_id ORDER BY min(queued_at),min(id) LIMIT 256`, images)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	// Lock order is execution gate, then run. Deletion holds the exclusive gate
	// while installing its durable intent, so no claim can slip past admission.
	for _, repoID := range candidates {
		var acquired bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock_shared(hashtextextended('gitman.execution.' || $1,0))`, repoID).Scan(&acquired); err != nil {
			return nil, err
		}
		if !acquired {
			continue
		}
		claim, err := claimNextRunForRepo(ctx, tx, workerID, fetchTokenHash, timeout, images, repoID)
		if errors.Is(err, postgres.ErrNotFound) {
			continue
		}
		return claim, err
	}
	return nil, postgres.ErrNotFound
}

func claimNextRunForRepo(ctx context.Context, tx postgres.Tx, workerID, fetchTokenHash string, timeout time.Duration, images []string, repoID string) (*Claim, error) {
	c := &Claim{}
	var variables []byte
	err := tx.QueryRow(ctx, `
		UPDATE runs SET status = 'running', started_at = now(), worker_id = $1, fetch_token_hash = $2,
 deadline_at = now() + (COALESCE(NULLIF(timeout_ns, 0), $3)::double precision / 1000000000) * interval '1 second'
		FROM repos
		WHERE runs.id = (
			SELECT id FROM runs WHERE NOT (SELECT maintenance FROM instance) AND status = 'queued' AND repo_id=$5 AND required_images <@ $4::text[] AND NOT EXISTS(SELECT 1 FROM repository_operations o WHERE o.repo_id=runs.repo_id AND o.completed_at IS NULL) ORDER BY queued_at, id
			FOR UPDATE SKIP LOCKED LIMIT 1
		) AND repos.id = runs.repo_id
		RETURNING runs.id, runs.repo_id, repos.name, runs.number, runs.commit_hash, runs.ref_kind,
		          runs.ref_name, runs.target, runs.version, runs.allow_secrets, runs.pipeline, runs.deadline_at,
		          runs.instance_variables
	`, workerID, fetchTokenHash, int64(timeout), images, repoID).Scan(&c.RunID, &c.RepoID, &c.RepoName, &c.Number, &c.Commit, &c.RefKind,
		&c.RefName, &c.Target, &c.Version, &c.AllowSecrets, &c.Pipeline, &c.Deadline, &variables)
	if err != nil {
		return nil, postgres.NormalizeNotFound(err)
	}
	if c.InstanceVariables, err = decodeVariables(variables); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT id, index, name, type, status = 'skipped' FROM steps WHERE run_id = $1 ORDER BY index`, c.RunID)
	if err != nil {
		return nil, fmt.Errorf("list steps: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var st ClaimedStep
		if err := rows.Scan(&st.ID, &st.Index, &st.Name, &st.Type, &st.Skipped); err != nil {
			return nil, fmt.Errorf("scan step: %w", err)
		}
		c.Steps = append(c.Steps, st)
	}
	return c, rows.Err()
}

func selectRunningRepoByFetchToken(ctx context.Context, q postgres.Querier, tokenHash string) (string, error) {
	var repoID string
	err := q.QueryRow(ctx, `SELECT repo_id FROM runs WHERE fetch_token_hash = $1 AND status = 'running'`, tokenHash).Scan(&repoID)
	return repoID, postgres.NormalizeNotFound(err)
}

// setStepRunning changes a step only while its run is running: a run that
// has ended — failed as lost while its worker was cut off, say — keeps the
// step statuses it ended with. It returns ErrRunEnded for such a run, so
// its worker starts nothing more.
func setStepRunning(ctx context.Context, q postgres.Querier, stepID string) error {
	tag, err := q.Exec(ctx, `
		UPDATE steps SET status = 'running', started_at = now()
		WHERE id = $1 AND status = 'pending'
		  AND EXISTS (SELECT 1 FROM runs WHERE runs.id = steps.run_id AND runs.status = 'running'
		              AND NOT runs.cancel_requested)
	`, stepID)
	if err != nil {
		return fmt.Errorf("start step: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrRunEnded
	}
	return nil
}

// settleOpenSteps gives every step of a run that never finished a final
// status: a running step becomes runningBecomes, a pending one
// pendingBecomes.
func settleOpenSteps(ctx context.Context, q postgres.Querier, runID string, runningBecomes, pendingBecomes StepStatus) error {
	if _, err := q.Exec(ctx, `
		UPDATE steps SET
			status = CASE status WHEN 'running' THEN $2 ELSE $3 END,
			finished_at = now()
		WHERE run_id = $1 AND status IN ('pending', 'running')
	`, runID, runningBecomes, pendingBecomes); err != nil {
		return fmt.Errorf("settle steps: %w", err)
	}
	return nil
}

// insertLogChunk stores one chunk. Storing the same chunk again is not an
// error: a worker that timed out waiting for the answer retries it
// without knowing whether the first attempt was stored. It silently does
// nothing once its run has ended — failed as lost while its worker kept
// writing, say, so an ended run's steps keep the statuses they ended with.
func insertLogChunk(ctx context.Context, q postgres.Querier, stepID string, sequence int, content string) error {
	if _, err := q.Exec(ctx, `
		WITH inserted AS (INSERT INTO step_logs (step_id, sequence, content, byte_len, line_count)
		SELECT $1, $2, $3, $4, $5
		WHERE EXISTS (SELECT 1 FROM steps JOIN runs ON runs.id = steps.run_id
		              WHERE steps.id = $1 AND runs.status = 'running')
		ON CONFLICT (step_id, sequence) DO NOTHING RETURNING byte_len, line_count)
		UPDATE steps SET log_bytes = log_bytes + i.byte_len, log_lines = log_lines + i.line_count FROM inserted i WHERE steps.id = $1
	`, stepID, sequence, content, len(content), strings.Count(content, "\n")); err != nil {
		return fmt.Errorf("append log: %w", err)
	}
	return nil
}

func notify(ctx context.Context, q postgres.Querier, channel, payload string) error {
	if _, err := q.Exec(ctx, `SELECT pg_notify($1, $2)`, channel, payload); err != nil {
		return fmt.Errorf("notify %s: %w", channel, err)
	}
	return nil
}

func selectRunState(ctx context.Context, q postgres.Querier, runID string) (Status, bool, error) {
	var status Status
	var cancelRequested bool
	err := q.QueryRow(ctx, `SELECT status, cancel_requested FROM runs WHERE id = $1`, runID).Scan(&status, &cancelRequested)
	return status, cancelRequested, postgres.NormalizeNotFound(err)
}

func selectRepoIDForRun(ctx context.Context, q postgres.Querier, runID string) (string, error) {
	var repoID string
	err := q.QueryRow(ctx, `SELECT repo_id FROM runs WHERE id = $1`, runID).Scan(&repoID)
	return repoID, postgres.NormalizeNotFound(err)
}

func selectRepoIDForStep(ctx context.Context, q postgres.Querier, stepID string) (string, error) {
	var repoID string
	err := q.QueryRow(ctx, `
		SELECT runs.repo_id FROM steps JOIN runs ON runs.id = steps.run_id WHERE steps.id = $1
	`, stepID).Scan(&repoID)
	return repoID, postgres.NormalizeNotFound(err)
}

// lockRunRepo takes the lock recording a deployment needs on a run's
// repository row before Finish locks the run itself. Deleting a
// repository locks that row first and its runs after; taking them in
// the other order here would let the two deadlock.
func lockRunRepo(ctx context.Context, tx postgres.Tx, runID string) error {
	_, err := tx.Exec(ctx, `
		SELECT 1 FROM repos WHERE id = (SELECT repo_id FROM runs WHERE id = $1) FOR KEY SHARE
	`, runID)
	if err != nil {
		return fmt.Errorf("lock run's repository: %w", err)
	}
	return nil
}

// finishedRun is what finishing a run needs to know about it to record a
// deployment.
type finishedRun struct {
	repoID, target, version, commit string
	triggeredBy                     *string
}

// finishRunRow records a running run's outcome, on the deployment it made
// too, and clears its fetch token. A cancelled run keeps the reason set when cancellation was
// requested. It returns postgres.ErrNotFound if the run is not running,
// which happens when it was already finished by the lost-worker reaper.
func finishRunRow(ctx context.Context, tx postgres.Tx, runID string, status Status, reason string) (*finishedRun, error) {
	f := &finishedRun{}
	err := tx.QueryRow(ctx, `
		UPDATE runs SET status = $2,
			reason = CASE WHEN $2 = 'cancelled' AND reason <> '' THEN reason ELSE $3 END,
			finished_at = now(), fetch_token_hash = NULL
		WHERE id = $1 AND status = 'running'
		RETURNING repo_id, target, version, commit_hash, triggered_by
	`, runID, status, reason).Scan(&f.repoID, &f.target, &f.version, &f.commit, &f.triggeredBy)
	if err != nil {
		return nil, postgres.NormalizeNotFound(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE deployments SET outcome = $2 WHERE run_id = $1`, runID, status); err != nil {
		return nil, fmt.Errorf("record the deployment's outcome: %w", err)
	}
	return f, nil
}

func insertSummary(ctx context.Context, tx postgres.Tx, runID, key, value string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO run_summary (run_id, key, value) VALUES ($1, $2, $3)
		ON CONFLICT (run_id, key) DO UPDATE SET value = EXCLUDED.value
	`, runID, key, value); err != nil {
		return fmt.Errorf("record summary: %w", err)
	}
	return nil
}

func insertDeployment(ctx context.Context, tx postgres.Tx, runID, stepID string, f *finishedRun) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO deployments (id, repo_id, target, version, commit_hash, source_kind, source_name, run_id, person_id, step_id, outcome)
		SELECT $1, $2, $3, $4, $5, ref_kind, ref_name, $6, $7, $8, status
		FROM runs WHERE id=$6 ON CONFLICT (step_id) DO NOTHING
	`, id.New(), f.repoID, f.target, f.version, f.commit, runID, f.triggeredBy, stepID); err != nil {
		return fmt.Errorf("record deployment: %w", err)
	}
	return nil
}

// cancelRunRow cancels a run by repository and number: a queued run is
// cancelled outright, a running one is flagged for its worker to stop.
// It returns the run's ID and status as they were before the change, or
// postgres.ErrNotFound for no such run.
func cancelRunRow(ctx context.Context, tx postgres.Tx, repoID string, number int64, reason string) (runID string, before Status, err error) {
	err = tx.QueryRow(ctx, `SELECT id, status FROM runs WHERE repo_id = $1 AND number = $2 FOR UPDATE`, repoID, number).
		Scan(&runID, &before)
	if err != nil {
		return "", "", postgres.NormalizeNotFound(err)
	}
	switch before {
	case StatusQueued:
		if _, err := tx.Exec(ctx, `
			UPDATE runs SET status = 'cancelled', reason = $2, finished_at = now() WHERE id = $1
		`, runID, reason); err != nil {
			return "", "", fmt.Errorf("cancel run: %w", err)
		}
		if err := settleOpenSteps(ctx, tx, runID, StepCancelled, StepCancelled); err != nil {
			return "", "", err
		}
	case StatusRunning:
		if _, err := tx.Exec(ctx, `
			UPDATE runs SET cancel_requested = true, reason = $2 WHERE id = $1
		`, runID, reason); err != nil {
			return "", "", fmt.Errorf("request cancellation: %w", err)
		}
	}
	return runID, before, nil
}

func upsertWorker(ctx context.Context, q postgres.Querier, workerID, hostname string) error {
	if _, err := q.Exec(ctx, `
		INSERT INTO workers (id, hostname) VALUES ($1, $2)
		ON CONFLICT (id) DO UPDATE SET heartbeat_at = now(), stopped_at = NULL
	`, workerID, hostname); err != nil {
		return fmt.Errorf("register worker: %w", err)
	}
	return nil
}

func touchWorker(ctx context.Context, q postgres.Querier, workerID string, activeRuns int) error {
	if _, err := q.Exec(ctx, `
		UPDATE workers SET heartbeat_at = now(), active_runs = $2 WHERE id = $1
	`, workerID, activeRuns); err != nil {
		return fmt.Errorf("heartbeat: %w", err)
	}
	return nil
}

func markWorkerStopped(ctx context.Context, q postgres.Querier, workerID string) error {
	if _, err := q.Exec(ctx, `
		UPDATE workers SET stopped_at = now(), active_runs = 0 WHERE id = $1
	`, workerID); err != nil {
		return fmt.Errorf("stop worker: %w", err)
	}
	return nil
}

// lostRun is a running run whose worker is gone, and whether that worker
// said it was stopping rather than falling silent.
type lostRun struct {
	ID      string
	Stopped bool
}

// selectLostRuns locks and returns running runs whose worker has not
// heartbeated in the last staleAfter, or has stopped. The schema keeps a
// running run's worker in existence.
// The cutoff is computed by the database from its own clock: workers
// heartbeat with the database's now(), so comparing against a caller's
// local clock would make detection depend on clock skew between the
// database host and whichever worker happens to call this.
func selectLostRuns(ctx context.Context, tx postgres.Tx, staleAfter time.Duration) ([]lostRun, error) {
	rows, err := tx.Query(ctx, `
		SELECT runs.id, workers.stopped_at IS NOT NULL FROM runs
		JOIN workers ON workers.id = runs.worker_id
		WHERE runs.status = 'running'
		  AND (workers.stopped_at IS NOT NULL OR workers.heartbeat_at < now() - make_interval(secs => $1))
		FOR UPDATE OF runs SKIP LOCKED
	`, staleAfter.Seconds())
	if err != nil {
		return nil, fmt.Errorf("find lost runs: %w", err)
	}
	defer rows.Close()
	var lost []lostRun
	for rows.Next() {
		var run lostRun
		if err := rows.Scan(&run.ID, &run.Stopped); err != nil {
			return nil, fmt.Errorf("scan lost run: %w", err)
		}
		lost = append(lost, run)
	}
	return lost, rows.Err()
}

func selectRunningRunIDs(ctx context.Context, q postgres.Querier) (map[string]bool, error) {
	rows, err := q.Query(ctx, `SELECT id FROM runs WHERE status = 'running'`)
	if err != nil {
		return nil, fmt.Errorf("list running runs: %w", err)
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var runID string
		if err := rows.Scan(&runID); err != nil {
			return nil, fmt.Errorf("scan running run: %w", err)
		}
		ids[runID] = true
	}
	return ids, rows.Err()
}

func selectRunDetail(ctx context.Context, q postgres.Querier, repoID string, number int64) (*RunDetail, error) {
	d := &RunDetail{}
	var variables, pipeline []byte
	err := q.QueryRow(ctx, `
		SELECT `+summaryColumns+`, r.repo_id, r.version, r.allow_secrets, r.cancel_requested, r.wait_reason,
		       r.instance_variables, CASE WHEN r.instance_variables <> '{}'::jsonb THEN r.pipeline END
		FROM runs r
		JOIN repos ON repos.id = r.repo_id
		LEFT JOIN people p ON p.id = r.triggered_by
		WHERE r.repo_id = $1 AND r.number = $2
	`, repoID, number).Scan(&d.ID, &d.RepoName, &d.Number, &d.RefKind, &d.RefName, &d.Commit, &d.Trigger, &d.Status, &d.Reason, &d.Target,
		&d.Actor, &d.Token, &d.QueuedAt, &d.StartedAt, &d.FinishedAt, &d.Deployed,
		&d.RepoID, &d.Version, &d.AllowSecrets, &d.CancelRequested, &d.WaitReason, &variables, &pipeline)
	if err != nil {
		return nil, postgres.NormalizeNotFound(err)
	}
	instance, err := decodeVariables(variables)
	if err != nil {
		return nil, err
	}
	d.Variables = runVariables(instance, pipeline, d.Target)

	rows, err := q.Query(ctx, `
		SELECT s.id, s.index, s.name, s.type, s.status, s.exit_code, s.started_at, s.finished_at,
		       s.log_bytes,s.logs_expired_at,s.log_recording_error
		FROM steps s WHERE s.run_id = $1 ORDER BY s.index
	`, d.ID)
	if err != nil {
		return nil, fmt.Errorf("list steps: %w", err)
	}
	for rows.Next() {
		var st StepDetail
		if err := rows.Scan(&st.ID, &st.Index, &st.Name, &st.Type, &st.Status, &st.ExitCode, &st.StartedAt, &st.FinishedAt, &st.LogBytes, &st.LogsExpiredAt, &st.LogRecordingError); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan step: %w", err)
		}
		d.Steps = append(d.Steps, st)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list steps: %w", err)
	}

	rows, err = q.Query(ctx, `SELECT key, value FROM run_summary WHERE run_id = $1 ORDER BY key`, d.ID)
	if err != nil {
		return nil, fmt.Errorf("read summary: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var e SummaryEntry
		if err := rows.Scan(&e.Key, &e.Value); err != nil {
			return nil, fmt.Errorf("scan summary: %w", err)
		}
		d.Results = append(d.Results, e)
	}
	return d, rows.Err()
}

func selectLogChunks(ctx context.Context, q postgres.Querier, stepID string, after, limit int) ([]LogChunk, error) {
	rows, err := q.Query(ctx, `
		SELECT sequence, content FROM step_logs
		WHERE step_id = $1 AND sequence > $2 ORDER BY sequence LIMIT $3
	`, stepID, after, limit)
	if err != nil {
		return nil, fmt.Errorf("read log: %w", err)
	}
	defer rows.Close()
	var chunks []LogChunk
	for rows.Next() {
		var c LogChunk
		if err := rows.Scan(&c.Sequence, &c.Content); err != nil {
			return nil, fmt.Errorf("scan log: %w", err)
		}
		chunks = append(chunks, c)
	}
	return chunks, rows.Err()
}

// selectKeptRuns returns the runs retention never removes: the latest
// finished one of each ref's current commit.
func selectKeptRuns(ctx context.Context, q postgres.Querier) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT DISTINCT ON (head.repo_id, head.kind, head.name) latest.id
		FROM refs head
		JOIN runs latest ON latest.repo_id = head.repo_id AND latest.ref_kind = head.kind
			AND latest.ref_name = head.name AND latest.commit_hash = head.commit_hash
		WHERE latest.finished_at IS NOT NULL
		ORDER BY head.repo_id, head.kind, head.name, latest.number DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("list kept runs: %w", err)
	}
	kept, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list kept runs: %w", err)
	}
	return kept, nil
}

// deleteOldRuns deletes up to limit runs that finished before `before`,
// never the latest finished run of any ref. Steps, logs and summaries go
// with them through foreign keys; deployments stay, their run reference
// cleared.
func deleteOldRuns(ctx context.Context, q postgres.Querier, before time.Time, kept []string, limit int) (int64, error) {
	tag, err := q.Exec(ctx, `
		DELETE FROM runs WHERE id IN (
			SELECT r.id FROM runs r
			WHERE r.finished_at < $1
			  AND NOT EXISTS(SELECT 1 FROM steps s WHERE s.run_id=r.id AND s.container_name IS NOT NULL AND s.container_removed_at IS NULL)
			  AND NOT EXISTS(SELECT 1 FROM deployment_targets WHERE owner_run_id=r.id)
			  AND r.id <> ALL($2)
			LIMIT $3
		)
	`, before, kept, limit)
	if err != nil {
		return 0, fmt.Errorf("delete old runs: %w", err)
	}
	return tag.RowsAffected(), nil
}

func deleteGoneWorkers(ctx context.Context, q postgres.Querier, before time.Time) (int64, error) {
	tag, err := q.Exec(ctx, `
		DELETE FROM workers
		WHERE COALESCE(stopped_at, heartbeat_at) < $1
		  AND NOT EXISTS (SELECT 1 FROM runs WHERE runs.worker_id = workers.id AND (runs.status = 'running' OR EXISTS(SELECT 1 FROM steps WHERE run_id=runs.id AND container_name IS NOT NULL AND container_removed_at IS NULL)))
		  AND NOT EXISTS (SELECT 1 FROM deployment_targets dt JOIN runs r ON r.id = dt.owner_run_id WHERE r.worker_id = workers.id)
	`, before)
	if err != nil {
		return 0, fmt.Errorf("delete gone workers: %w", err)
	}
	return tag.RowsAffected(), nil
}

func selectInstanceID(ctx context.Context, q postgres.Querier) (string, error) {
	var instanceID string
	err := q.QueryRow(ctx, `SELECT id FROM instance`).Scan(&instanceID)
	if err != nil {
		return "", fmt.Errorf("read instance ID: %w", postgres.NormalizeNotFound(err))
	}
	return instanceID, nil
}

// selectLogTail reads at most 256 recent chunks, retaining only chunks within
// the byte/line window. Content transferred is bounded by the window plus
// one chunk; line accounting comes from metadata rather than old content.
func selectLogTail(ctx context.Context, q postgres.Querier, stepID string) (*LogTail, error) {
	tail := &LogTail{After: -1, First: 1}
	var totalBytes, totalLines int64
	rows, err := q.Query(ctx, `WITH recent AS (
 SELECT sequence, content, byte_len, line_count FROM step_logs WHERE step_id = $1 ORDER BY sequence DESC LIMIT 256
 ), counted AS (
 SELECT *, COALESCE(SUM(byte_len) OVER (ORDER BY sequence DESC ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING),0) AS prior_bytes,
 COALESCE(SUM(line_count) OVER (ORDER BY sequence DESC ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING),0) AS prior_lines FROM recent
 ) SELECT COALESCE(c.sequence,-1), COALESCE(c.content,''), s.log_bytes, s.log_lines FROM steps s LEFT JOIN counted c ON c.prior_bytes < 1048576 AND c.prior_lines < 20000 WHERE s.id = $1 ORDER BY c.sequence`, stepID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var text strings.Builder
	for rows.Next() {
		var content string
		if err := rows.Scan(&tail.After, &content, &totalBytes, &totalLines); err != nil {
			return nil, err
		}
		text.WriteString(content)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	tail.Text = text.String()
	tail.First = int(totalLines) - strings.Count(tail.Text, "\n") + 1
	cut := max(0, len(tail.Text)-(1<<20))
	if cut > 0 {
		for cut < len(tail.Text) && !utf8.RuneStart(tail.Text[cut]) {
			cut++
		}
		if n := strings.IndexByte(tail.Text[cut:], '\n'); n >= 0 {
			cut += n + 1
		}
	}
	lines := strings.Count(tail.Text[cut:], "\n")
	if !strings.HasSuffix(tail.Text, "\n") && len(tail.Text) > cut {
		lines++
	}
	for lines > 20000 {
		n := strings.IndexByte(tail.Text[cut:], '\n')
		if n < 0 {
			break
		}
		cut += n + 1
		lines--
	}
	tail.First += strings.Count(tail.Text[:cut], "\n")
	tail.Text = tail.Text[cut:]
	tail.Cut = int64(len(tail.Text)) < totalBytes
	return tail, nil
}
