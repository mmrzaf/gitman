package activity

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
)

func insertEvent(ctx context.Context, q postgres.Querier, id, repoID, personID, action, detail string, adminOnly bool) error {
	_, err := q.Exec(ctx, `
		INSERT INTO events (id, repo_id, person_id, action, detail, admin_only)
		VALUES ($1, NULLIF($2, ''), NULLIF($3, ''), $4, $5, $6)
	`, id, repoID, personID, action, detail, adminOnly)
	if err != nil {
		return fmt.Errorf("record event %s: %w", action, err)
	}
	return nil
}

func notifyChanged(ctx context.Context, q postgres.Querier, repoID string) error {
	if _, err := q.Exec(ctx, `SELECT pg_notify($1, $2)`, NotifyChannel, repoID); err != nil {
		return fmt.Errorf("notify activity: %w", err)
	}
	return nil
}

// filter is which repositories a recentX query includes: every
// repository (repoID and repoIDs both nil), exactly one (repoID set —
// a repository's own page), or a set of them plus the rows naming no
// repository that this person may see (repoIDs set, possibly empty —
// the repositories one particular person may read, for the
// instance-wide feed).
type filter struct {
	repoID  *string
	repoIDs []string
	admin   bool
}

func (f filter) clause(column string) (clause string, args []any) {
	switch {
	case f.repoID != nil:
		return " AND " + column + " = $2", []any{fetchLimit, *f.repoID}
	case f.repoIDs != nil:
		return " AND (" + column + " = ANY($2) OR " + column + " IS NULL)", []any{fetchLimit, f.repoIDs}
	default:
		return "", []any{fetchLimit}
	}
}

// recentPushes summarizes one entry per push: the ref it updated, or how
// many if it updated more than one — the push_updates rows for the
// fetched pushes are looked up in a second, batched query rather than
// one query per push.
func recentPushes(ctx context.Context, q postgres.Querier, f filter) ([]Entry, error) {
	clause, args := f.clause("p.repo_id")
	rows, err := q.Query(ctx, `
		SELECT p.id, repos.name, p.created_at, COALESCE(pe.username, '')
		FROM pushes p
		JOIN repos ON repos.id = p.repo_id
		LEFT JOIN people pe ON pe.id = p.person_id
		WHERE true`+clause+`
		ORDER BY p.created_at DESC
		LIMIT $1
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list recent pushes: %w", err)
	}
	type pushRow struct {
		id       string
		repoName string
		at       time.Time
		actor    string
	}
	var pushRows []pushRow
	var ids []string
	for rows.Next() {
		var pr pushRow
		if err := rows.Scan(&pr.id, &pr.repoName, &pr.at, &pr.actor); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan push: %w", err)
		}
		pushRows = append(pushRows, pr)
		ids = append(ids, pr.id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list recent pushes: %w", err)
	}
	if len(pushRows) == 0 {
		return nil, nil
	}

	type update struct {
		kind, name, old, new string
		isCreate, isDelete   bool
	}
	byPush := map[string][]update{}
	urows, err := q.Query(ctx, `
		SELECT push_id, kind, name, old_commit, new_commit, is_create, is_delete
		FROM push_updates WHERE push_id = ANY($1) ORDER BY push_id
	`, ids)
	if err != nil {
		return nil, fmt.Errorf("list push updates: %w", err)
	}
	for urows.Next() {
		var pushID string
		var u update
		if err := urows.Scan(&pushID, &u.kind, &u.name, &u.old, &u.new, &u.isCreate, &u.isDelete); err != nil {
			urows.Close()
			return nil, fmt.Errorf("scan push update: %w", err)
		}
		byPush[pushID] = append(byPush[pushID], u)
	}
	urows.Close()
	if err := urows.Err(); err != nil {
		return nil, fmt.Errorf("list push updates: %w", err)
	}

	runsByPush, err := pushRuns(ctx, q, ids)
	if err != nil {
		return nil, err
	}

	entries := make([]Entry, 0, len(pushRows))
	for _, pr := range pushRows {
		updates := byPush[pr.id]
		e := Entry{Kind: KindPush, RepoName: pr.repoName, At: pr.at, Actor: pr.actor, UpdateCount: len(updates), Runs: runsByPush[pr.id]}
		if len(updates) == 1 {
			u := updates[0]
			e.RefKind, e.RefName = git.Kind(u.kind), u.name
			e.OldCommit, e.NewCommit = u.old, u.new
			e.IsCreate, e.IsDelete = u.isCreate, u.isDelete
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// pushRuns lists the runs each of the pushes started, with whether each
// recorded a deployment, in one query.
func pushRuns(ctx context.Context, q postgres.Querier, pushIDs []string) (map[string][]PushRun, error) {
	rows, err := q.Query(ctx, `
		SELECT r.push_id, r.number, r.status, r.target, EXISTS (SELECT 1 FROM deployments d WHERE d.run_id = r.id)
		FROM runs r WHERE r.push_id = ANY($1)
		ORDER BY r.push_id, r.number
	`, pushIDs)
	if err != nil {
		return nil, fmt.Errorf("list the runs pushes started: %w", err)
	}
	defer rows.Close()
	byPush := map[string][]PushRun{}
	for rows.Next() {
		var pushID string
		var run PushRun
		if err := rows.Scan(&pushID, &run.Number, &run.Status, &run.Target, &run.Deployed); err != nil {
			return nil, fmt.Errorf("scan a push's run: %w", err)
		}
		byPush[pushID] = append(byPush[pushID], run)
	}
	return byPush, rows.Err()
}

// recentRuns lists finished runs no push started; a push's runs are on its
// own line.
func recentRuns(ctx context.Context, q postgres.Querier, f filter) ([]Entry, error) {
	clause, args := f.clause("r.repo_id")
	rows, err := q.Query(ctx, `
		SELECT repos.name, r.finished_at, COALESCE(p.username, ''), r.number, r.status, r.trigger, r.token_name
		FROM runs r
		JOIN repos ON repos.id = r.repo_id
		LEFT JOIN people p ON p.id = r.triggered_by
		WHERE r.finished_at IS NOT NULL AND r.push_id IS NULL`+clause+`
		ORDER BY r.finished_at DESC
		LIMIT $1
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list recent runs: %w", err)
	}
	defer rows.Close()
	var entries []Entry
	for rows.Next() {
		e := Entry{Kind: KindRun}
		if err := rows.Scan(&e.RepoName, &e.At, &e.Actor, &e.RunNumber, &e.Status, &e.Trigger, &e.Token); err != nil {
			return nil, fmt.Errorf("scan run: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// recentDeployments lists deployments whose run no push started; a push's
// deployments are on its own line. One whose run was pruned is listed.
func recentDeployments(ctx context.Context, q postgres.Querier, f filter) ([]Entry, error) {
	clause, args := f.clause("d.repo_id")
	rows, err := q.Query(ctx, `
		SELECT repos.name, d.created_at, COALESCE(p.username, ''), d.target, d.version, d.commit_hash
		FROM deployments d
		JOIN repos ON repos.id = d.repo_id
		LEFT JOIN people p ON p.id = d.person_id
		LEFT JOIN runs r ON r.id = d.run_id
		WHERE r.push_id IS NULL`+clause+`
		ORDER BY d.created_at DESC
		LIMIT $1
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list recent deployments: %w", err)
	}
	defer rows.Close()
	var entries []Entry
	for rows.Next() {
		e := Entry{Kind: KindDeployment}
		if err := rows.Scan(&e.RepoName, &e.At, &e.Actor, &e.Target, &e.Version, &e.Commit); err != nil {
			return nil, fmt.Errorf("scan deployment: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// recentEvents lists settings changes: people, rules, secrets and
// repositories. An event naming no repository is included in the
// instance feed only when it is not admin-only, or when the person
// reading is an admin.
func recentEvents(ctx context.Context, q postgres.Querier, f filter) ([]Entry, error) {
	clause, args := f.clause("e.repo_id")
	if f.repoIDs != nil {
		clause = " AND (e.repo_id = ANY($2) OR (e.repo_id IS NULL AND (NOT e.admin_only OR $3)))"
		args = []any{fetchLimit, f.repoIDs, f.admin}
	}
	rows, err := q.Query(ctx, `
		SELECT COALESCE(repos.name, ''), e.created_at, COALESCE(p.username, ''), e.action, e.detail
		FROM events e
		LEFT JOIN repos ON repos.id = e.repo_id
		LEFT JOIN people p ON p.id = e.person_id
		WHERE true`+clause+`
		ORDER BY e.created_at DESC
		LIMIT $1
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list recent events: %w", err)
	}
	defer rows.Close()
	var entries []Entry
	for rows.Next() {
		e := Entry{Kind: KindEvent}
		if err := rows.Scan(&e.RepoName, &e.At, &e.Actor, &e.Action, &e.Detail); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// bulkUpdates is how many updates of one kind in one push make a line of
// their own, instead of a line each: a push that creates twenty tags would
// otherwise be all a feed shows.
const bulkUpdates = 4

// repoRefChanges lists a repository's ref updates newest first, each with
// the run it started: one row per push_updates row, except that a push's
// updates of the same kind and change, when there are bulkUpdates or more,
// are one row that counts and names them.
func repoRefChanges(ctx context.Context, q postgres.Querier, repoID string, limit int, cursor *feedCursor) ([]RepoEntry, error) {
	rows, err := q.Query(ctx, `
		WITH changes AS (
			SELECT u.id, u.push_id, p.created_at, COALESCE(pe.username, '') AS actor, u.kind, u.name,
			       u.old_commit, u.new_commit, u.is_create, u.is_delete, u.is_force,
			       count(*) OVER (PARTITION BY u.push_id, u.kind, u.is_create, u.is_delete, u.is_force) AS n
			FROM push_updates u
			JOIN pushes p ON p.id = u.push_id
			LEFT JOIN people pe ON pe.id = p.person_id
			WHERE p.repo_id = $1
		)
		SELECT * FROM (SELECT c.id, c.created_at, c.actor, c.kind, c.name, c.old_commit, c.new_commit,
		       c.is_create, c.is_delete, c.is_force, COALESCE(r.number, 0), COALESCE(r.status, ''),
		       COALESCE(r.target, ''), r.id IS NOT NULL AND EXISTS (SELECT 1 FROM deployments d WHERE d.run_id = r.id),
		       1 AS total, ARRAY[]::text[] AS names
		FROM changes c
		LEFT JOIN runs r ON r.push_id = c.push_id AND r.ref_kind = c.kind AND r.ref_name = c.name
		WHERE c.n < $3
		UNION ALL
		SELECT min(c.id), c.created_at, c.actor, c.kind, '', '', '',
		       c.is_create, c.is_delete, c.is_force, 0, '', '', false,
		       count(*)::int, array_agg(c.name)
		FROM changes c
		WHERE c.n >= $3
		GROUP BY c.push_id, c.created_at, c.actor, c.kind, c.is_create, c.is_delete, c.is_force
		) feed WHERE ($4::timestamptz IS NULL OR (created_at,'push'::text,id)<($4,$5::text,$6::text))
		ORDER BY created_at DESC, id DESC
		LIMIT $2
	`, append([]any{repoID, limit, bulkUpdates}, cursorArgs(cursor)...)...)
	if err != nil {
		return nil, fmt.Errorf("list ref changes: %w", err)
	}
	defer rows.Close()
	var entries []RepoEntry
	for rows.Next() {
		e := RepoEntry{Kind: KindPush}
		var kind string
		var isCreate, isDelete, isForce bool
		if err := rows.Scan(&e.id, &e.At, &e.Actor, &kind, &e.RefName, &e.OldCommit, &e.NewCommit,
			&isCreate, &isDelete, &isForce, &e.RunNumber, &e.RunStatus, &e.RunTarget, &e.Deployed, &e.Count, &e.Names); err != nil {
			return nil, fmt.Errorf("scan ref change: %w", err)
		}
		e.RefKind = git.Kind(kind)
		e.Change = changeOf(e.RefKind, isCreate, isDelete, isForce)
		if e.Count > 1 {
			// The newest versions lead, and the rest are counted.
			sort.Slice(e.Names, func(i, j int) bool { return git.VersionLess(e.Names[j], e.Names[i]) })
			if len(e.Names) > bulkNamed {
				e.Names = e.Names[:bulkNamed]
			}
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// refusedSince lists the pushes refused in any of repoIDs since a time,
// newest first, each with its first reason.
func refusedSince(ctx context.Context, q postgres.Querier, repoIDs []string, since time.Time, limit int) ([]RefusedPush, error) {
	rows, err := q.Query(ctx, `
		SELECT repos.name, f.created_at, COALESCE(p.username, ''), COALESCE(first.ref, ''), COALESCE(first.reason, '')
		FROM push_refusals f
		JOIN repos ON repos.id = f.repo_id
		LEFT JOIN people p ON p.id = f.person_id
		LEFT JOIN LATERAL (
			SELECT ref, reason FROM push_refusal_refs WHERE refusal_id = f.id ORDER BY position LIMIT 1
		) first ON true
		WHERE f.repo_id = ANY($1) AND f.created_at >= $2
		ORDER BY f.created_at DESC
		LIMIT $3
	`, repoIDs, since, limit)
	if err != nil {
		return nil, fmt.Errorf("list refused pushes: %w", err)
	}
	defer rows.Close()
	var pushes []RefusedPush
	for rows.Next() {
		var r RefusedPush
		if err := rows.Scan(&r.RepoName, &r.At, &r.Actor, &r.Ref, &r.Reason); err != nil {
			return nil, fmt.Errorf("scan refused push: %w", err)
		}
		pushes = append(pushes, r)
	}
	return pushes, rows.Err()
}

// repoEvents lists a repository's settings changes newest first.
func repoEvents(ctx context.Context, q postgres.Querier, repoID string, limit int, cursor *feedCursor) ([]RepoEntry, error) {
	rows, err := q.Query(ctx, `
		SELECT e.id, e.created_at, COALESCE(p.username, ''), e.action, e.detail
		FROM events e
		LEFT JOIN people p ON p.id = e.person_id
		WHERE e.repo_id = $1 AND ($3::timestamptz IS NULL OR (e.created_at,'event'::text,e.id)<($3,$4::text,$5::text))
		ORDER BY e.created_at DESC, e.id DESC
		LIMIT $2
	`, append([]any{repoID, limit}, cursorArgs(cursor)...)...)
	if err != nil {
		return nil, fmt.Errorf("list repository events: %w", err)
	}
	defer rows.Close()
	var entries []RepoEntry
	for rows.Next() {
		e := RepoEntry{Kind: KindEvent}
		if err := rows.Scan(&e.id, &e.At, &e.Actor, &e.Action, &e.Detail); err != nil {
			return nil, fmt.Errorf("scan repository event: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// repoRefusals lists a repository's refused pushes newest first, each with
// the reasons it was refused for.
func repoRefusals(ctx context.Context, q postgres.Querier, repoID string, limit int, cursor *feedCursor) ([]RepoEntry, error) {
	rows, err := q.Query(ctx, `
		SELECT f.id, f.created_at, COALESCE(p.username, '')
		FROM push_refusals f
		LEFT JOIN people p ON p.id = f.person_id
		WHERE f.repo_id = $1 AND ($3::timestamptz IS NULL OR (f.created_at,'refusal'::text,f.id)<($3,$4::text,$5::text))
		ORDER BY f.created_at DESC, f.id DESC
		LIMIT $2
	`, append([]any{repoID, limit}, cursorArgs(cursor)...)...)
	if err != nil {
		return nil, fmt.Errorf("list refused pushes: %w", err)
	}
	var entries []RepoEntry
	var ids []string
	for rows.Next() {
		e := RepoEntry{Kind: KindRefusal}
		if err := rows.Scan(&e.id, &e.At, &e.Actor); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan refused push: %w", err)
		}
		entries = append(entries, e)
		ids = append(ids, e.id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list refused pushes: %w", err)
	}
	if len(entries) == 0 {
		return nil, nil
	}

	// The reasons of every listed refusal, in one query.
	reasons, err := q.Query(ctx, `
		SELECT refusal_id, ref, reason FROM push_refusal_refs
		WHERE refusal_id = ANY($1) ORDER BY refusal_id, position
	`, ids)
	if err != nil {
		return nil, fmt.Errorf("list why pushes were refused: %w", err)
	}
	defer reasons.Close()
	byID := map[string][]Refusal{}
	for reasons.Next() {
		var refusalID string
		var r Refusal
		if err := reasons.Scan(&refusalID, &r.Ref, &r.Reason); err != nil {
			return nil, fmt.Errorf("scan why a push was refused: %w", err)
		}
		r.RefKind, r.RefName, _ = git.SplitFullName(r.Ref)
		byID[refusalID] = append(byID[refusalID], r)
	}
	if err := reasons.Err(); err != nil {
		return nil, fmt.Errorf("list why pushes were refused: %w", err)
	}
	for i := range entries {
		entries[i].Refused = byID[entries[i].id]
	}
	return entries, nil
}

// onItsUpdate is true of a run whose ref change has a line of its own in
// the repository's feed, which shows the run: one a push started for a ref
// that push did not change in bulk (see repoRefChanges).
var onItsUpdate = `EXISTS (
	SELECT 1 FROM push_updates u
	WHERE u.push_id = r.push_id AND u.kind = r.ref_kind AND u.name = r.ref_name
	  AND (SELECT count(*) FROM push_updates v
	       WHERE v.push_id = u.push_id AND v.kind = u.kind AND v.is_create = u.is_create
	         AND v.is_delete = u.is_delete AND v.is_force = u.is_force) < ` + strconv.Itoa(bulkUpdates) + `)`

// repoRuns lists a repository's finished runs newest first, except those
// shown on the line of the ref change that started them.
func repoRuns(ctx context.Context, q postgres.Querier, repoID string, limit int, cursor *feedCursor) ([]RepoEntry, error) {
	rows, err := q.Query(ctx, `
		SELECT r.id, r.finished_at, COALESCE(p.username, ''), r.number, r.status, r.ref_kind, r.ref_name, r.token_name
		FROM runs r
		LEFT JOIN people p ON p.id = r.triggered_by
		WHERE r.repo_id = $1 AND r.finished_at IS NOT NULL AND NOT `+onItsUpdate+`
		  AND ($3::timestamptz IS NULL OR (r.finished_at,'run'::text,r.id)<($3,$4::text,$5::text))
		ORDER BY r.finished_at DESC, r.id DESC
		LIMIT $2
	`, append([]any{repoID, limit}, cursorArgs(cursor)...)...)
	if err != nil {
		return nil, fmt.Errorf("list repository runs: %w", err)
	}
	defer rows.Close()
	var entries []RepoEntry
	for rows.Next() {
		e := RepoEntry{Kind: KindRun}
		var kind string
		if err := rows.Scan(&e.id, &e.At, &e.Actor, &e.RunNumber, &e.RunStatus, &kind, &e.RefName, &e.Token); err != nil {
			return nil, fmt.Errorf("scan repository run: %w", err)
		}
		e.RefKind = git.Kind(kind)
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// repoDeployments lists what has been shipped from a repository, newest
// first, except what a run shown on its ref change's line shipped.
func repoDeployments(ctx context.Context, q postgres.Querier, repoID string, limit int, cursor *feedCursor) ([]RepoEntry, error) {
	rows, err := q.Query(ctx, `
		SELECT d.id, d.created_at, COALESCE(p.username, ''), d.target, d.version, d.commit_hash, COALESCE(r.number, 0)
		FROM deployments d
		LEFT JOIN people p ON p.id = d.person_id
		LEFT JOIN runs r ON r.id = d.run_id
		WHERE d.repo_id = $1 AND (r.id IS NULL OR NOT `+onItsUpdate+`)
		  AND ($3::timestamptz IS NULL OR (d.created_at,'deployment'::text,d.id)<($3,$4::text,$5::text))
		ORDER BY d.created_at DESC, d.id DESC
		LIMIT $2
	`, append([]any{repoID, limit}, cursorArgs(cursor)...)...)
	if err != nil {
		return nil, fmt.Errorf("list repository deployments: %w", err)
	}
	defer rows.Close()
	var entries []RepoEntry
	for rows.Next() {
		e := RepoEntry{Kind: KindDeployment}
		if err := rows.Scan(&e.id, &e.At, &e.Actor, &e.Target, &e.Version, &e.Commit, &e.RunNumber); err != nil {
			return nil, fmt.Errorf("scan repository deployment: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}
