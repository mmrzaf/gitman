package web

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestOwnVersion(t *testing.T) {
	commit := "3f2a91c0b7d84e5f6a1b2c3d4e5f60718293a4b5"
	for _, tc := range []struct {
		version string
		want    bool
	}{
		{commit[:12], false}, // what a branch deploy's version is
		{commit, false},
		{commit[:7], false},
		{"v1.0.0", true}, // a tag
		{"release-1.2", true},
		{"3f2a91c-rc1", true},
		{"", false},
	} {
		if got := ownVersion(tc.version, commit); got != tc.want {
			t.Errorf("ownVersion(%q, commit) = %v, want %v", tc.version, got, tc.want)
		}
	}
}

// TestADeploymentShowsItsVersionOnlyWhenItIsNotTheCommit ships a branch,
// whose version is its commit's first characters, and a tag, whose version
// is its name, and looks at every place a deployment is shown.
func TestADeploymentShowsItsVersionOnlyWhenItIsNotTheCommit(t *testing.T) {
	database, store, b := setupWithStore(t)
	ctx := context.Background()
	signIn(t, database, b, "carol", false)
	repo := seedFilesRepo(t, database, store, b)
	gitRepo := mustOpen(t, store, repo)
	main, tagged := mustResolve(t, gitRepo, "main"), mustResolve(t, gitRepo, "v1.0.0")
	person := mustPerson(t, database, "carol")

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := database.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workers (id, hostname) VALUES ('w1', 'host')`)
	exec(`INSERT INTO runs (id, repo_id, number, commit_hash, ref_kind, ref_name, trigger, triggered_by, status, target, worker_id, started_at, finished_at)
	      VALUES ('r1', $1, 1, $2, 'branch', 'main', 'push', $3, 'passed', 'staging', 'w1', now(), now()),
	             ('r2', $1, 2, $4, 'tag', 'v1.0.0', 'push', $3, 'passed', 'production', 'w1', now(), now())`,
		repo.ID, main, person.ID, tagged)
	exec(`INSERT INTO deployments (id, repo_id, target, version, commit_hash, run_id, person_id, source_kind, source_name)
	      VALUES ('d1', $1, 'staging', $2, $3, 'r1', $5, 'branch', 'main'),
	             ('d2', $1, 'production', 'v1.0.0', $4, 'r2', $5, 'tag', 'v1.0.0')`,
		repo.ID, main[:12], main, tagged, person.ID)

	resp, body := b.do(http.MethodGet, "/storefront", nil, nil)
	expect(t, resp, body, http.StatusOK,
		// The tag's version is shown as itself, beside its commit, in the list of
		// what is deployed, in its row and in the feed.
		`<td data-label="Version" class="cell-shrink cell-plain"><div class="table-cell"><span class="version">v1.0.0</span> <a class="hash" href="/storefront/commit/`+tagged+`"`,
		// The branch's leads with nothing but its commit, which says all there is to say.
		`<td data-label="Version" class="cell-shrink cell-plain"><div class="table-cell"><a class="hash" href="/storefront/commit/`+main+`"`,
		// Its own row says where it went: its name is the version already.
		`<td data-label="Last deployed" class="cell-shrink cell-spare"><div class="table-cell">production</div></td>`,
		`deployed <span class="version">v1.0.0</span> to <strong>production</strong>`,
		// The branch's is its commit, which is shown as a commit.
		`<td data-label="Last deployed" class="cell-shrink cell-spare"><div class="table-cell">staging</div></td>`,
		`deployed <a class="hash" href="/storefront/commit/`+main+`" title="`+main+`">`+main[:7]+`</a> to <strong>staging</strong>`)
	if strings.Contains(body, `class="version">`+main[:12]) {
		t.Error("the Overview shows a branch deploy's commit as its version")
	}

	resp, body = b.do(http.MethodGet, "/", nil, nil)
	expect(t, resp, body, http.StatusOK, `>production</a>`, `>staging</a>`, `<span class="version">v1.0.0</span>`)
	if n := strings.Count(body, `class="version">`); n != 2 {
		// One in the list of deployments, one in the feed's deployed line.
		t.Errorf("Home shows %d versions, want the tag's in the list and in the feed", n)
	}
	if strings.Contains(body, `class="version">`+main[:12]) {
		t.Error("Home shows a branch deploy's commit as its version")
	}
	expect(t, resp, body, http.StatusOK, `deployed <a class="hash" href="/storefront/commit/`+main+`"`)
}
