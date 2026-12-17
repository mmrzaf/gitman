package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mmrzaf/gitman/internal/auth"
)

func TestAdminOnlyPagesRequireAnAdmin(t *testing.T) {
	database, admin := setup(t)
	signIn(t, database, admin, "lead", true)
	member := newBrowser(t, admin.server)
	signIn(t, database, member, "member", false)
	signedOut := newBrowser(t, admin.server)

	for _, page := range []struct {
		path, title string
	}{
		{"/operations", "Repository recovery"},
		{"/workers", "Workers"},
		{"/sessions", "Sessions"},
		{"/variables", "Variables"},
	} {
		t.Run(page.path, func(t *testing.T) {
			resp, body := admin.do(http.MethodGet, page.path, nil, nil)
			expect(t, resp, body, http.StatusOK, page.title, "<h1")

			resp, body = member.do(http.MethodGet, page.path, nil, nil)
			expect(t, resp, body, http.StatusForbidden, "Only admins can open this page.")

			resp, _ = signedOut.do(http.MethodGet, page.path, nil, nil)
			if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login?next=") {
				t.Fatalf("signed-out %s = %d %q", page.path, resp.StatusCode, resp.Header.Get("Location"))
			}
		})
	}
}

func TestRepoSettingsMaintenanceRunsForAnAdminOnly(t *testing.T) {
	database, admin := setup(t)
	signIn(t, database, admin, "lead", true)
	member := newBrowser(t, admin.server)
	signIn(t, database, member, "member", false)
	resp, body := admin.do(http.MethodPost, "/repos", url.Values{"name": {"maintained"}}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create repository: %d\n%s", resp.StatusCode, body)
	}

	resp, body = admin.do(http.MethodGet, "/maintained/settings?tab=maintenance", nil, nil)
	expect(t, resp, body, http.StatusOK, "Maintenance", "Size on disk", "/maintained/settings/maintenance")

	resp, body = member.do(http.MethodGet, "/maintained/settings?tab=maintenance", nil, nil)
	expect(t, resp, body, http.StatusForbidden, "Only admins may manage")

	resp, _ = admin.do(http.MethodPost, "/maintained/settings/maintenance", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/maintained/settings?tab=maintenance" {
		t.Fatalf("maintenance = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body = admin.do(http.MethodGet, "/maintained/settings?tab=maintenance", nil, nil)
	if !strings.Contains(body, "Repository maintenance finished") {
		t.Fatal("maintenance result was not shown")
	}
}

func TestSessionsPageListsAndRevokesAnotherPersonsSession(t *testing.T) {
	database, admin := setup(t)
	signIn(t, database, admin, "lead", true)
	member := newBrowser(t, admin.server)
	signIn(t, database, member, "member", false)

	sessions, err := auth.NewService(database).ListSessions(context.Background(), mustPerson(t, database, "member").ID)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("member sessions = %+v, %v", sessions, err)
	}
	resp, body := admin.do(http.MethodGet, "/sessions", nil, nil)
	expect(t, resp, body, http.StatusOK, "member", sessions[0].ID, "127.0.0.1", "this session",
		"Revoke this session?", "This is the session you are using, so you will be signed out.",
		"That browser is signed out at once.")

	resp, _ = admin.do(http.MethodPost, "/sessions/"+sessions[0].ID+"/revoke", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/sessions" {
		t.Fatalf("revoke session = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body = admin.do(http.MethodGet, "/sessions", nil, nil)
	if !strings.Contains(body, "Revoked member") {
		t.Fatal("the revocation flash was not shown")
	}

	resp, _ = member.do(http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
		t.Fatalf("revoked member still signed in: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestAccountPageMarksAndRevokesItsOwnSessions(t *testing.T) {
	database, b := setup(t)
	signIn(t, database, b, "darius", false)
	other := newBrowser(t, b.server)
	resp, body := login(other, "darius", "correct-horse-battery", "/")
	expect(t, resp, body, http.StatusSeeOther)

	sessions, err := auth.NewService(database).ListSessions(context.Background(), mustPerson(t, database, "darius").ID)
	if err != nil || len(sessions) != 2 {
		t.Fatalf("sessions = %+v, %v", sessions, err)
	}
	resp, body = b.do(http.MethodGet, "/me?tab=sessions", nil, nil)
	expect(t, resp, body, http.StatusOK, "this session", "Sessions")

	_, currentID, err := auth.NewService(database).SessionIdentity(context.Background(), b.cookies["gitman_session"].Value)
	if err != nil {
		t.Fatal(err)
	}
	var target string
	for _, session := range sessions {
		if session.ID != currentID {
			target = session.ID
		}
	}
	if target == "" {
		t.Fatal("could not tell the two sessions apart")
	}
	resp, _ = b.do(http.MethodPost, "/me/sessions/"+target+"/revoke", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/me?tab=sessions" {
		t.Fatalf("revoke own session = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body = b.do(http.MethodGet, "/me?tab=sessions", nil, nil)
	if !strings.Contains(body, "Revoked that session.") {
		t.Fatal("the revocation flash was not shown")
	}
	resp, _ = other.do(http.MethodGet, "/", nil, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("the other session still works: %d", resp.StatusCode)
	}
}

func TestWorkersPageSummarizesBlockedQueuedRuns(t *testing.T) {
	database, admin := setup(t)
	signIn(t, database, admin, "lead", true)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO repos (id, name, default_branch) VALUES ('r1', 'demo', 'main')`,
		`INSERT INTO runs (id, repo_id, number, commit_hash, ref_kind, ref_name, trigger, status, required_images)
		 VALUES ('run1', 'r1', 1, repeat('a', 40), 'branch', 'main', 'push', 'queued', '{docker.io/library/alpine:3.20}')`,
		`INSERT INTO workers (id, hostname, ready, readiness_reason, readiness_at, images) VALUES ('w1', 'build-host', true, 'Ready', now(), '{other:1}')`,
	} {
		if _, err := database.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	resp, body := admin.do(http.MethodGet, "/workers", nil, nil)
	expect(t, resp, body, http.StatusOK, "1 queued run: No ready worker has the required image docker.io/library/alpine:3.20", "Operations")
}

func TestVariablesPageSetsChangesAndRemovesAVariable(t *testing.T) {
	database, admin := setup(t)
	signIn(t, database, admin, "lead", true)
	member := newBrowser(t, admin.server)
	signIn(t, database, member, "member", false)

	// A member can neither change nor remove one.
	for _, attempt := range []struct {
		path   string
		values url.Values
	}{
		{"/variables", url.Values{"name": {"MIRROR"}, "value": {"https://mirror.invalid"}}},
		{"/variables/delete", url.Values{"name": {"MIRROR"}}},
	} {
		resp, body := member.do(http.MethodPost, attempt.path, attempt.values, nil)
		expect(t, resp, body, http.StatusForbidden, "Only admins")
	}

	resp, body := admin.do(http.MethodGet, "/variables", nil, nil)
	expect(t, resp, body, http.StatusOK, "No variables yet", "New variable")

	resp, body = admin.do(http.MethodPost, "/variables", url.Values{"name": {"GITMAN_REPO"}, "value": {"x"}}, nil)
	expect(t, resp, body, http.StatusUnprocessableEntity, "reserved for Gitman", `id="variable-new"`, "GITMAN_REPO")

	resp, _ = admin.do(http.MethodPost, "/variables", url.Values{"name": {"MIRROR"}, "value": {" https://mirror.invalid/<b> "}}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("set = %d", resp.StatusCode)
	}
	resp, body = admin.do(http.MethodGet, "/variables", nil, nil)
	expect(t, resp, body, http.StatusOK, "MIRROR", "https://mirror.invalid/&lt;b&gt;", "by <span class=\"mono\">lead</span>")

	resp, body = admin.do(http.MethodGet, "/variables?dialog=variable-edit&name=MIRROR", nil, nil)
	expect(t, resp, body, http.StatusOK, `id="variable-edit"`, `value=" https://mirror.invalid/&lt;b&gt; "`)
	resp, body = admin.do(http.MethodGet, "/variables?dialog=variable-edit&name=NOT_SET", nil, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(body, `id="variable-edit"`) {
		t.Fatalf("an edit link for a missing variable opened a dialog: %d", resp.StatusCode)
	}

	resp, body = admin.do(http.MethodPost, "/variables", url.Values{"mode": {"edit"}, "name": {"MIRROR"}, "value": {"line\nbreak"}}, nil)
	expect(t, resp, body, http.StatusUnprocessableEntity, `id="variable-edit"`, "control character")

	resp, _ = admin.do(http.MethodPost, "/variables/delete", url.Values{"name": {"MIRROR"}}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	resp, body = admin.do(http.MethodGet, "/variables", nil, nil)
	expect(t, resp, body, http.StatusOK, "Removed MIRROR", "No variables yet")
}

// TestWorkersPageReleasesADeploymentHeldByALostWorker: a worker stopped
// heartbeating mid-deploy, so its run still owns staging. Only an admin
// can release it, and only once it is not heartbeating.
func TestWorkersPageReleasesADeploymentHeldByALostWorker(t *testing.T) {
	database, admin := setup(t)
	signIn(t, database, admin, "lead", true)
	member := newBrowser(t, admin.server)
	signIn(t, database, member, "member", false)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := database.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO repos (id, name) VALUES ('r1', 'shop')`)
	exec(`INSERT INTO workers (id, hostname, heartbeat_at) VALUES ('w-lost', 'build-host', now() - interval '1 hour')`)
	exec(`INSERT INTO runs (id, repo_id, number, commit_hash, ref_kind, ref_name, trigger, status, target, worker_id, started_at)
	      VALUES ('run1', 'r1', 4, repeat('a',40), 'branch', 'main', 'push', 'running', 'staging', 'w-lost', now() - interval '1 hour')`)
	exec(`INSERT INTO steps (id, run_id, index, name, status, type) VALUES ('s1', 'run1', 0, 'deploy', 'running', 'deploy')`)
	exec(`INSERT INTO deployment_targets (repo_id, target, owner_run_id, owner_step_id) VALUES ('r1', 'staging', 'run1', 's1')`)

	resp, body := admin.do(http.MethodGet, "/workers", nil, nil)
	expect(t, resp, body, http.StatusOK, "Deployments held by workers that stopped responding", "build-host",
		"shop staging cannot deploy: run #4 still owns it", `action="/workers/w-lost/release"`)

	resp, body = member.do(http.MethodPost, "/workers/w-lost/release", url.Values{}, nil)
	expect(t, resp, body, http.StatusForbidden, "Only admins")

	exec(`UPDATE workers SET heartbeat_at = now() WHERE id = 'w-lost'`)
	resp, _ = admin.do(http.MethodPost, "/workers/w-lost/release", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("release of a live worker = %d", resp.StatusCode)
	}
	_, body = admin.do(http.MethodGet, "/workers", nil, nil)
	if !strings.Contains(body, "heartbeating again") {
		t.Fatal("releasing a live worker was not refused")
	}

	exec(`UPDATE workers SET heartbeat_at = now() - interval '1 hour' WHERE id = 'w-lost'`)
	resp, _ = admin.do(http.MethodPost, "/workers/w-lost/release", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("release = %d", resp.StatusCode)
	}
	_, body = admin.do(http.MethodGet, "/workers", nil, nil)
	if !strings.Contains(body, "Released the worker and 1 of its runs") || strings.Contains(body, "Deployments held by workers") {
		t.Fatal("the held deployment was not released")
	}
	var actor string
	if err := database.Pool.QueryRow(ctx, `SELECT p.username FROM events e JOIN people p ON p.id = e.person_id WHERE e.action = 'worker.released'`).Scan(&actor); err != nil || actor != "lead" {
		t.Fatalf("release recorded as %q, %v", actor, err)
	}
}

// An unfinished repository operation is named, with the repository it
// works on, whether it creates or deletes it.
func TestOperationsPageNamesRepositoryOperations(t *testing.T) {
	database, admin := setup(t)
	signIn(t, database, admin, "lead", true)
	for _, q := range []string{
		`INSERT INTO repos (id, name, default_branch) VALUES ('r1', 'example-app', 'main')`,
		`INSERT INTO repository_operations (id, repo_id, kind, name, payload)
		 VALUES ('op1', 'r1', 'delete', '', '{"Name": "example-app"}')`,
	} {
		if _, err := database.Pool.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	resp, body := admin.do(http.MethodGet, "/operations", nil, nil)
	expect(t, resp, body, http.StatusOK, "Delete repository", `<span title="r1">example-app</span>`)
}
