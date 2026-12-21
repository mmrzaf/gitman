package web

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/auth"
	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
)

const runsPipeline = "image: alpine:3.20\nsteps:\n  - name: test\n    run: 'true'\n"

func TestRunActions(t *testing.T) {
	database, store, b := setupWithStore(t)
	ctx := context.Background()
	signIn(t, database, b, "carol", false)
	repo := seedFilesRepo(t, database, store, b)

	barePath, err := store.Path(repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	runGit(t, work, "clone", "--quiet", barePath, ".")
	writeFile(t, work, ci.FileName, []byte(runsPipeline))
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "--quiet", "-m", "Add pipeline")
	runGit(t, work, "push", "--quiet", "origin", "main")
	commit := runGit(t, work, "rev-parse", "HEAD")
	syncRepoRefs(t, database, store, repo.ID)

	resp, body := b.do(http.MethodPost, "/storefront/runs", url.Values{"ref": {"refs/heads/main"}}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/storefront/runs/1" {
		t.Fatalf("run main: %d %q\n%s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	resp, body = b.do(http.MethodGet, "/storefront/runs/1", nil, nil)
	expect(t, resp, body, http.StatusOK, "Started run #1.", "run #1", "queued", ">Cancel<", `data-live-events="/events?run=`)

	resp, _ = b.do(http.MethodPost, "/storefront/runs/1/cancel", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("cancel: %d", resp.StatusCode)
	}
	resp, body = b.do(http.MethodGet, "/storefront/runs/1", nil, nil)
	expect(t, resp, body, http.StatusOK, "Cancelled by carol.", "Run again")
	if strings.Contains(body, "data-live-events") {
		t.Error("a finished run still streams updates")
	}

	resp, _ = b.do(http.MethodPost, "/storefront/runs/1/again", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/storefront/runs/2" {
		t.Fatalf("run again: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// A run of a protected ref can be started again only by someone who
	// may push to it.
	if err := reposvc.NewService(database, store, "").SaveRule(ctx, repo.ID, reposvc.Rule{
		Kind: git.KindBranch, Pattern: "main", PushPolicy: reposvc.PushAdmins,
	}, ""); err != nil {
		t.Fatal(err)
	}
	gitRepo, err := store.Open(repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ci.NewService(database).Start(ctx, ci.StartParams{
		RepoID: repo.ID, Git: gitRepo, Commit: commit, RefKind: git.KindBranch, RefName: "main",
	}); err != nil {
		t.Fatal(err)
	}
	resp, body = b.do(http.MethodPost, "/storefront/runs/3/again", url.Values{}, nil)
	expect(t, resp, body, http.StatusForbidden, "may not push to branch main")
	// Nor can they cancel it: stopping a protected ref's run, which may be
	// shipping, takes the same permission as starting one.
	resp, body = b.do(http.MethodPost, "/storefront/runs/3/cancel", url.Values{}, nil)
	expect(t, resp, body, http.StatusForbidden, "may not push to branch main, so you may not cancel its runs")
	if run, err := ci.NewService(database).Run(ctx, repo.ID, 3); err != nil || run.Status != ci.StatusQueued {
		t.Fatalf("run #3 after a refused cancel = %+v, %v", run, err)
	}

	resp, body = b.do(http.MethodGet, "/storefront/runs/99", nil, nil)
	expect(t, resp, body, http.StatusNotFound, "no run #99")
	resp, _ = b.do(http.MethodGet, "/storefront/runs/1/log?step=0", nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("raw log: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

// TestRefusedRunShowsRuleErrorInDialog covers starting a run the ref's
// rule cannot allow: the Runs page comes back with the Run dialog open,
// the chosen ref still selected and the reason inline. Admins get a link
// to add or edit the rule; others are told to ask an admin.
func TestRefusedRunShowsRuleErrorInDialog(t *testing.T) {
	database, store, b := setupWithStore(t)
	ctx := context.Background()
	signIn(t, database, b, "lead", true)
	if resp, body := b.do(http.MethodPost, "/repos", url.Values{"name": {"demo"}}, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create repo: %d\n%s", resp.StatusCode, body)
	}
	repo := mustRepo(t, database, "demo")
	barePath, err := store.Path(repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	runGit(t, work, "clone", "--quiet", barePath, ".")
	writeFile(t, work, ci.FileName, []byte("image: docker:29-cli\ndocker: true\nsteps:\n  - name: build\n    run: docker build .\n"))
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "--quiet", "-m", "Add Docker pipeline")
	runGit(t, work, "push", "--quiet", "origin", "main")
	runGit(t, work, "push", "--quiet", "origin", "main:refs/heads/develop")
	syncRepoRefs(t, database, store, repo.ID)
	saveRule := func(allowDocker bool) {
		t.Helper()
		if err := reposvc.NewService(database, store, "").SaveRule(ctx, repo.ID, reposvc.Rule{
			Kind: git.KindBranch, Pattern: "main", PushPolicy: reposvc.PushEveryone, AllowDocker: allowDocker, AllowDeploy: true,
		}, ""); err != nil {
			t.Fatal(err)
		}
	}
	saveRule(false)

	// The picker marks what each ref's rule lacks.
	resp, body := b.do(http.MethodGet, "/demo/runs", nil, nil)
	expect(t, resp, body, http.StatusOK,
		`<option value="refs/heads/main">main (default, no Docker)</option>`,
		`<option value="refs/heads/develop">develop (no rule)</option>`)

	// No rule matches develop: the dialog stays open with the reason and
	// a link that opens a new rule for it, not yet allowing Docker.
	resp, body = b.do(http.MethodPost, "/demo/runs", url.Values{"ref": {"refs/heads/develop"}}, nil)
	expect(t, resp, body, http.StatusUnprocessableEntity,
		`id="run-new" aria-labelledby="run-new-title" data-dialog open>`,
		`role="alert"`,
		"The pipeline uses Docker, but no rule matches branch develop, so Docker is not allowed.",
		`<a href="/demo/settings?dialog=rule-new&amp;kind=branch&amp;pattern=develop&amp;tab=rules">Add a rule for branch “develop”</a>`,
		`<option value="refs/heads/develop" selected>develop (no rule)</option>`)
	if strings.Contains(body, "ERROR 422") {
		t.Error("a refused run replaced the page with an error page")
	}
	resp, body = b.do(http.MethodGet, "/demo/settings?tab=rules&dialog=rule-new&kind=branch&pattern=develop", nil, nil)
	expect(t, resp, body, http.StatusOK,
		`id="rule-new" aria-labelledby="rule-new-title" data-dialog data-dialog-params="kind pattern" open>`,
		`name="kind" value="branch" checked>`, `name="pattern" value="develop"`)
	if strings.Contains(body, `name="allow_docker" checked`) {
		t.Error("the prefilled rule came back allowing Docker before it was saved")
	}

	// A rule that exists but does not allow Docker links to editing it.
	resp, body = b.do(http.MethodPost, "/demo/runs", url.Values{"ref": {"refs/heads/main"}}, nil)
	expect(t, resp, body, http.StatusUnprocessableEntity,
		`role="alert"`, "does not allow Docker.",
		`<a href="/demo/settings?dialog=rule-edit&amp;kind=branch&amp;pattern=main&amp;tab=rules">Edit the rule for branch “main”</a>`,
		`<option value="refs/heads/main" selected>main (default, no Docker)</option>`)

	// Someone who cannot edit rules is told to ask an admin instead.
	member := newBrowser(t, b.server)
	signIn(t, database, member, "carol", false)
	resp, body = member.do(http.MethodPost, "/demo/runs", url.Values{"ref": {"refs/heads/develop"}}, nil)
	expect(t, resp, body, http.StatusUnprocessableEntity,
		"Ask an admin to add a rule for branch “develop”, or choose another ref.")
	if strings.Contains(body, "/demo/settings?") {
		t.Error("a person who cannot edit rules was linked to the rule settings")
	}

	// A terminal asking JSON gets the same refusal as a JSON problem.
	plain, _, err := auth.NewService(database).CreateToken(ctx, mustPerson(t, database, "lead").ID, "deploy-bot", auth.ScopeWrite, nil, []string{repo.ID})
	if err != nil {
		t.Fatal(err)
	}
	terminal := &tokenClient{t: t, base: b.server.URL, username: "lead", token: plain}
	resp, body = terminal.do(http.MethodPost, "/demo/runs", url.Values{"ref": {"refs/heads/develop"}}, nil)
	if problem := expectProblem(t, resp, body, http.StatusUnprocessableEntity, "invalid"); !strings.Contains(problem.Message, "Run not started: The pipeline uses Docker") || !strings.Contains(problem.Message, "Add a rule for branch “develop”") {
		t.Fatalf("refused run JSON message = %q", problem.Message)
	}

	var recorded int
	if err := database.Pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE repo_id = $1`, repo.ID).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded != 0 {
		t.Fatalf("refused runs recorded %d runs", recorded)
	}

	// Run again on an existing run returns to the run with the reason,
	// instead of a bare error page.
	saveRule(true)
	resp, body = b.do(http.MethodPost, "/demo/runs", url.Values{"ref": {"refs/heads/main"}}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/demo/runs/1" {
		t.Fatalf("run main with Docker allowed: %d %q\n%s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	saveRule(false)
	resp, body = b.do(http.MethodPost, "/demo/runs/1/again", url.Values{}, nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/demo/runs/1" {
		t.Fatalf("refused run again: %d %q\n%s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	resp, body = b.do(http.MethodGet, "/demo/runs/1", nil, nil)
	expect(t, resp, body, http.StatusOK,
		"Run not started: The pipeline uses Docker",
		"does not allow Docker.",
		"Edit the rule for branch “main”, or choose another ref.")
	if err := database.Pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE repo_id = $1`, repo.ID).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if recorded != 1 {
		t.Fatalf("refused run again recorded %d runs, want 1", recorded)
	}
}

// runningRun starts a run of the seeded repository's pipeline and has a
// worker take it and start its first step, returning the run and that
// step, ready for output.
func runningRun(t *testing.T, b *browser, database *postgres.DB, repo *reposvc.Repo, store *git.Store, svc *ci.Service) (*ci.Claim, string) {
	t.Helper()
	ctx := context.Background()
	barePath, err := store.Path(repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	runGit(t, work, "clone", "--quiet", barePath, ".")
	writeFile(t, work, ci.FileName, []byte(runsPipeline))
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "--quiet", "-m", "Add pipeline")
	runGit(t, work, "push", "--quiet", "origin", "main")
	syncRepoRefs(t, database, store, repo.ID)
	if resp, body := b.do(http.MethodPost, "/storefront/runs", url.Values{"ref": {"refs/heads/main"}}, nil); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("start a run: %d\n%s", resp.StatusCode, body)
	}
	if err := svc.RegisterWorker(ctx, "w1", "host"); err != nil {
		t.Fatal(err)
	}
	claim, err := svc.ClaimNext(ctx, "w1", 30*time.Minute, []string{"alpine:3.20"})
	if err != nil || claim == nil {
		t.Fatalf("ClaimNext = %v, %v", claim, err)
	}
	step := claim.Steps[0].ID
	if err := svc.StepStarted(ctx, claim.RunID, step); err != nil {
		t.Fatal(err)
	}
	return claim, step
}

// TestRunPageNumbersTheEndOfALongLog covers a log longer than the page
// shows: its end is shown, each line still numbered as in the whole log,
// so a link to a line points at the same line the raw log has there.
func TestRunPageNumbersTheEndOfALongLog(t *testing.T) {
	database, store, b := setupWithStore(t)
	signIn(t, database, b, "carol", false)
	repo := seedFilesRepo(t, database, store, b)
	svc := ci.NewService(database)
	claim, step := runningRun(t, b, database, repo, store, svc)

	const total = 40000
	var chunk strings.Builder
	sequence := 0
	for n := 1; n <= total; n++ {
		fmt.Fprintf(&chunk, "line %06d of the output, padded to a steady width\n", n)
		if chunk.Len() >= 32<<10 || n == total {
			if err := svc.AppendLog(context.Background(), claim.RunID, step, sequence, chunk.String()); err != nil {
				t.Fatal(err)
			}
			sequence++
			chunk.Reset()
		}
	}

	resp, body := b.do(http.MethodGet, "/storefront/runs/1?step=0", nil, nil)
	expect(t, resp, body, http.StatusOK, "Only the end of this output is shown.", fmt.Sprintf(`id="L%d"`, total))
	first := regexp.MustCompile(`class="line" id="L(\d+)"><a href="#L\d+" tabindex="-1" aria-hidden="true">\d+</a>line (\d+) `).FindStringSubmatch(body)
	if first == nil {
		t.Fatal("no numbered line in the page")
	}
	if n, _ := strconv.Atoi(first[1]); n <= 1 || fmt.Sprintf("%06d", n) != first[2] {
		t.Fatalf("the first line shown is numbered %s but is line %s of the log", first[1], first[2])
	}
}

// TestRunPageTimersTickOnlyWhileRunning is a running run: its own time and
// its running step's, in the step list and above the output, are marked to
// tick in the browser, and a step that has not started is not. Once the run
// has finished, nothing ticks.
func TestRunPageTimersTickOnlyWhileRunning(t *testing.T) {
	database, store, b := setupWithStore(t)
	signIn(t, database, b, "carol", false)
	repo := seedFilesRepo(t, database, store, b)
	svc := ci.NewService(database)
	claim, step := runningRun(t, b, database, repo, store, svc)

	resp, body := b.do(http.MethodGet, "/storefront/runs/1?step=0", nil, nil)
	expect(t, resp, body, http.StatusOK, " so far")
	if n := strings.Count(body, "data-elapsed="); n != 3 {
		t.Fatalf("%d ticking timers on a running run's page, want 3: the run, and its running step in the list and above the output", n)
	}

	ctx := context.Background()
	code := 0
	if err := svc.StepFinished(ctx, claim.RunID, step, ci.StepPassed, &code); err != nil {
		t.Fatal(err)
	}
	if err := svc.Finish(ctx, claim.RunID, ci.Outcome{Status: ci.StatusPassed}); err != nil {
		t.Fatal(err)
	}
	resp, body = b.do(http.MethodGet, "/storefront/runs/1?step=0", nil, nil)
	expect(t, resp, body, http.StatusOK)
	if strings.Contains(body, "data-elapsed=") || strings.Contains(body, " so far") {
		t.Fatal("a finished run's page still has a ticking timer")
	}
}

// TestLogLinesThatLookLikeFailuresAreMarked is a failing step's output:
// the lines that say so are the ones marked, on the page and for the
// page's script, which marks streamed lines with the same pattern.
func TestLogLinesThatLookLikeFailuresAreMarked(t *testing.T) {
	lines := splitLog("ok  pkg/a\n--- FAIL: TestCharge\npanic: nil map\nerrors.New is fine\nstill going", 7)
	marked := map[int]bool{}
	for _, l := range lines {
		marked[l.Number] = l.Error
	}
	want := map[int]bool{7: false, 8: true, 9: true, 10: false, 11: false}
	for n, isError := range want {
		if marked[n] != isError {
			t.Errorf("line %d marked = %v, want %v", n, marked[n], isError)
		}
	}
	if len(lines) != 5 || lines[4].Text != "still going" {
		t.Fatalf("lines = %+v; a last line without a newline is still a line", lines)
	}
	if _, err := regexp.Compile("(?i)" + runPage{}.ErrorPattern()); err != nil {
		t.Fatalf("the pattern handed to the page's script does not compile: %v", err)
	}
	for _, testcase := range []struct {
		line string
		want bool
	}{
		{"ModuleNotFoundError: No module named 'app.workers'", true},
		{"TypeError: missing argument", true},
		{"Traceback (most recent call last):", true},
		{"INFO: build complete", false},
		{"errors.New is fine", false},
	} {
		if got := errorLine.MatchString(testcase.line); got != testcase.want {
			t.Errorf("error match %q = %t, want %t", testcase.line, got, testcase.want)
		}
	}
}

// TestEventStreamStripsTerminalEscapes is streamed output with colour
// codes in it: they are removed before the page gets them, the same as
// from a log rendered with the page.
func TestEventStreamStripsTerminalEscapes(t *testing.T) {
	database, store, b := setupWithStore(t)
	signIn(t, database, b, "carol", false)
	repo := seedFilesRepo(t, database, store, b)
	svc := ci.NewService(database)
	claim, step := runningRun(t, b, database, repo, store, svc)
	if err := svc.AppendLog(context.Background(), claim.RunID, step, 0, "\x1b[32mok\x1b[0m done\n"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, b.server.URL+"/events?run="+claim.RunID+"&step="+step, nil)
	for _, c := range b.cookies {
		req.AddCookie(c)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
			if data != `{"content":"ok done\n"}` {
				t.Fatalf("log event = %s", data)
			}
			return
		}
	}
	t.Fatal("no log event")
}

func TestRunsTableShowsCommitDurationWhoAndTarget(t *testing.T) {
	database, store, b := setupWithStore(t)
	ctx := context.Background()
	signIn(t, database, b, "carol", false)
	repo := seedFilesRepo(t, database, store, b)
	mina := mustPerson(t, database, "carol")

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := database.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(c byte) string { return strings.Repeat(string(c), 40) }
	exec(`INSERT INTO workers (id, hostname) VALUES ('w1', 'host')`)
	// Run 1 ran for 3m05s and shipped to staging; run 2 passed without a
	// target; run 3 failed after 12s with a target it did not ship to; run 4
	// waits; run 5 failed before it started.
	exec(`INSERT INTO runs (id, repo_id, number, commit_hash, ref_kind, ref_name, trigger, triggered_by, status, target, worker_id, started_at, finished_at)
	      VALUES ('r1', $1, 1, $2, 'branch', 'main', 'push', $3, 'passed', 'staging', 'w1', now() - interval '10 minutes', now() - interval '10 minutes' + interval '185 seconds'),
	             ('r2', $1, 2, $4, 'tag', 'v1.0.0', 'manual', $3, 'passed', '', 'w1', now() - interval '9 minutes', now() - interval '9 minutes' + interval '1 second'),
	             ('r3', $1, 3, $5, 'branch', 'release', 'push', $3, 'failed', 'staging', 'w1', now() - interval '8 minutes', now() - interval '8 minutes' + interval '12 seconds')`,
		repo.ID, commit('a'), mina.ID, commit('b'), commit('c'))
	exec(`INSERT INTO deployments (id, repo_id, target, version, commit_hash, run_id, person_id)
	      VALUES ('d1', $1, 'staging', 'aaaaaaa', $2, 'r1', $3)`, repo.ID, commit('a'), mina.ID)
	exec(`INSERT INTO runs (id, repo_id, number, commit_hash, ref_kind, ref_name, trigger, triggered_by, status)
	      VALUES ('r4', $1, 4, $2, 'branch', 'main', 'manual', $3, 'queued')`, repo.ID, commit('d'), mina.ID)
	exec(`INSERT INTO runs (id, repo_id, number, commit_hash, ref_kind, ref_name, trigger, triggered_by, status, reason, finished_at)
	      VALUES ('r5', $1, 5, $2, 'branch', 'main', 'push', NULL, 'failed', 'There is no .gitman.yml.', now())`, repo.ID, commit('e'))

	resp, body := b.do(http.MethodGet, "/storefront/runs", nil, nil)
	expect(t, resp, body, http.StatusOK,
		`<th scope="col">Commit</th>`, `<th scope="col">Started by</th>`, `<th scope="col">Took</th>`, `<th scope="col">Deployment</th>`)

	// One row per run, by number, each read as the cells of its own row.
	row := func(n int) string {
		start := strings.Index(body, `href="/storefront/runs/`+strconv.Itoa(n)+`"`)
		if start < 0 {
			t.Fatalf("no row for run #%d", n)
		}
		end := strings.Index(body[start:], "</tr>")
		return stripTags(body[start : start+end])
	}
	for n, wants := range map[int][]string{
		1: {"#1", "aaaaaaa", "Pushed by carol", "3m 05s", "staging"},
		2: {"#2", "bbbbbbb", "Started by carol", "1s", "—"},
		3: {"#3", "ccccccc", "12s", "—"},
		4: {"#4", "ddddddd", "Started by carol", "—"},
		5: {"#5", "eeeeeee", "Pushed by someone", "—"},
	} {
		got := row(n)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("run #%d's row lacks %q: %s", n, want, got)
			}
		}
	}
	// Only a run that passed shipped anywhere.
	if strings.Contains(row(3), "staging") || strings.Contains(row(4), "staging") {
		t.Error("a run that did not pass shows a target it shipped to")
	}
	if !strings.Contains(body, `href="/storefront/commit/`+commit('a')+`"`) {
		t.Error("a run's commit does not link to it")
	}
}

func TestRunPageListsTheInstanceVariablesTheRunGot(t *testing.T) {
	database, store, b := setupWithStore(t)
	signIn(t, database, b, "carol", false)
	repo := seedFilesRepo(t, database, store, b)
	svc := ci.NewService(database)
	if err := svc.SetVariable(context.Background(), "MIRROR", "https://mirror.invalid", ""); err != nil {
		t.Fatal(err)
	}
	runningRun(t, b, database, repo, store, svc)
	if err := svc.SetVariable(context.Background(), "LATER", "not this run's", ""); err != nil {
		t.Fatal(err)
	}
	resp, body := b.do(http.MethodGet, "/storefront/runs/1", nil, nil)
	expect(t, resp, body, http.StatusOK, "Instance variables", "MIRROR", "https://mirror.invalid")
	if strings.Contains(body, "LATER") {
		t.Fatal("the run page shows a variable set after the run was created")
	}
}

func TestRunsTableShowsEachRunsCommitSubject(t *testing.T) {
	database, store, b := setupWithStore(t)
	signIn(t, database, b, "carol", false)
	repo := seedFilesRepo(t, database, store, b)
	runningRun(t, b, database, repo, store, ci.NewService(database))
	resp, body := b.do(http.MethodGet, "/storefront/runs", nil, nil)
	expect(t, resp, body, http.StatusOK, `<span class="run-subject" title="Add pipeline">Add pipeline</span>`)
}
