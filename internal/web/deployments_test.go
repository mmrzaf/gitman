package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mmrzaf/gitman/internal/auth"
)

// deployed gives the matrix fixture's open repository a target that ran one
// sound version and now runs one whose run failed after deploying it.
func (f *matrixFixture) deployed(t *testing.T) {
	t.Helper()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO workers (id, hostname) VALUES ('w1', 'host')`, nil},
		{`INSERT INTO runs (id, repo_id, number, commit_hash, ref_kind, ref_name, trigger, status, target, worker_id, started_at, finished_at)
		  VALUES ('bad', $1, 2, $2, 'branch', 'main', 'push', 'failed', 'production', 'w1', now(), now())`, []any{f.everyone.ID, f.commit}},
		{`UPDATE repos SET run_counter = 2 WHERE id = $1`, []any{f.everyone.ID}},
		// The sound version's run is gone: retention removed it.
		{`INSERT INTO deployments (id, repo_id, target, version, commit_hash, run_id, source_kind, source_name, outcome, created_at) VALUES
		  ('sound', $1, 'production', 'v1.0.0', $2, NULL, 'branch', 'main', 'passed', now() - interval '2 days'),
		  ('gone', $1, 'production', 'v1.1.0', $3, NULL, 'tag', 'v1.1.0', 'passed', now() - interval '3 days'),
		  ('live', $1, 'production', 'v2.0.0', $4, 'bad', 'branch', 'main', 'failed', now())`,
			[]any{f.everyone.ID, f.commit, strings.Repeat("c", 40), strings.Repeat("d", 40)}},
	} {
		if _, err := f.database.Pool.Exec(context.Background(), q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
}

// allowDeploy lets main deploy.
func (f *matrixFixture) allowDeploy(t *testing.T) {
	t.Helper()
	resp, body := f.admin.do(http.MethodPost, "/"+f.everyone.Name+"/settings/rules", url.Values{
		"kind": {"branch"}, "pattern": {"main"}, "push_policy": {"everyone"}, "allow_run": {"1"}, "allow_deploy": {"1"},
	}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save rule: %d\n%s", resp.StatusCode, body)
	}
}

func TestDeploymentsSayWhatIsLiveAndHowToGoBack(t *testing.T) {
	f := newMatrixFixture(t)
	page := "/" + f.everyone.Name + "/deployments"
	resp, body := f.admin.do(http.MethodGet, page, nil, nil)
	expect(t, resp, body, http.StatusOK, "Nothing deployed yet")

	f.deployed(t)
	const again = `action="/everyone-repo/deployments/sound/again"`
	// No rule lets main deploy, so nothing offers to.
	resp, body = f.admin.do(http.MethodGet, page, nil, nil)
	expect(t, resp, body, http.StatusOK, "its run failed after deploying it", `<span class="version">v2.0.0</span>`, "Live")
	if strings.Contains(body, "/again\"") {
		t.Error("a deployment no rule allows is offered")
	}

	f.allowDeploy(t)
	resp, body = f.admin.do(http.MethodGet, page, nil, nil)
	expect(t, resp, body, http.StatusOK, again, "Deploy v1.0.0 again")
	if strings.Contains(body, "/deployments/live/again") {
		t.Error("what is live already is offered again")
	}
	if strings.Contains(body, "/deployments/gone/again") {
		t.Error("a commit the repository no longer has is offered")
	}

	// Home and the Overview say the same of it.
	resp, body = f.admin.do(http.MethodGet, "/", nil, nil)
	expect(t, resp, body, http.StatusOK, "production runs v2.0.0, but its run failed after deploying it.", "Failed after deploy")
	resp, body = f.admin.do(http.MethodGet, "/everyone-repo", nil, nil)
	expect(t, resp, body, http.StatusOK, "Failed after deploy", `href="/everyone-repo/deployments?target=production"`)

	resp, _ = f.admin.do(http.MethodGet, page+"?target=nowhere", nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a target nothing was deployed to: %d", resp.StatusCode)
	}

	resp, _ = f.admin.do(http.MethodPost, page+"/sound/again", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/everyone-repo/runs/3" {
		t.Errorf("deploying again: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestDeploymentsForATerminal(t *testing.T) {
	f := newMatrixFixture(t)
	f.deployed(t)
	f.allowDeploy(t)
	c := f.tokenFor(t, "lead", auth.ScopeWrite)

	resp, body := c.do(http.MethodGet, "/everyone-repo/deployments?target=production", nil, nil)
	list := decode[DeploymentList](t, resp, body, http.StatusOK)
	if len(list.Deployments) != 3 || list.Next != "" {
		t.Fatalf("deployments = %+v", list)
	}
	if d := list.Deployments[0]; !d.Live || d.Version != "v2.0.0" || d.Outcome != "failed" || d.RunNumber != 2 {
		t.Errorf("live = %+v", d)
	}
	if d := list.Deployments[1]; d.Live || d.Version != "v1.0.0" || d.Outcome != "passed" || d.RunNumber != 0 {
		t.Errorf("previous = %+v", d)
	}
	resp, body = c.do(http.MethodGet, "/everyone-repo", nil, nil)
	repo := decode[Repository](t, resp, body, http.StatusOK)
	if len(repo.Targets) != 1 || repo.Targets[0].Outcome != "failed" || repo.Targets[0].HistoryURL == "" {
		t.Errorf("targets = %+v", repo.Targets)
	}

	resp, body = c.do(http.MethodPost, "/everyone-repo/deployments/sound/again", url.Values{}, nil)
	if run := decode[Run](t, resp, body, http.StatusCreated); run.Number != 3 || run.Commit != f.commit || run.RefName != "main" {
		t.Errorf("run = %+v", run)
	}
	resp, body = c.do(http.MethodPost, "/everyone-repo/deployments/nothing/again", url.Values{}, nil)
	expectProblem(t, resp, body, http.StatusNotFound, "not_found")
}

func TestRunsAreFiltered(t *testing.T) {
	f := newMatrixFixture(t)
	f.deployed(t)
	c := f.tokenFor(t, "lead", auth.ScopeRead)
	for query, want := range map[string][]int64{
		"":                               {2, 1},
		"?status=failed":                 {2},
		"?status=queued":                 {1},
		"?target=production":             {2},
		"?ref=main":                      {2, 1},
		"?ref=refs/heads/main":           {2, 1},
		"?ref=refs/tags/main":            {},
		"?ref=main&status=passed":        {},
		"?status=failed&target=staging":  {},
		"?commit=" + f.commit + "&ref=x": {},
	} {
		resp, body := c.do(http.MethodGet, "/everyone-repo/runs"+query, nil, nil)
		got := []int64{}
		for _, run := range decode[RunList](t, resp, body, http.StatusOK).Runs {
			got = append(got, run.Number)
		}
		if len(got) != len(want) || len(got) > 0 && got[0] != want[0] {
			t.Errorf("runs%s = %v, want %v", query, got, want)
		}
	}
	resp, body := f.admin.do(http.MethodGet, "/everyone-repo/runs?status=passed", nil, nil)
	expect(t, resp, body, http.StatusOK, "No runs match", `href="/everyone-repo/runs"`)

	// A page of older runs leads back to the newest, with the filter.
	resp, body = f.admin.do(http.MethodGet, "/everyone-repo/runs?ref=main&before=2", nil, nil)
	expect(t, resp, body, http.StatusOK, `href="/everyone-repo/runs?ref=main" data-swap>Newest</a>`)
}
