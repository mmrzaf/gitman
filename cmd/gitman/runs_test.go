package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/activity"
	"github.com/mmrzaf/gitman/internal/auth"
	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/config"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
	"github.com/mmrzaf/gitman/internal/postgres/pgtest"
	"github.com/mmrzaf/gitman/internal/push"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
	"github.com/mmrzaf/gitman/internal/web"
)

// The run verbs are tested against the real web handlers, a real
// database and real pushes. A test plays the worker through ci.Service,
// exactly as a worker records a run.

// gitmanBinary is this command, built once: the push hooks a test server
// installs exec it as "gitman hook", as a real instance's do.
var gitmanBinary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gitman-cli-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	gitmanBinary = filepath.Join(dir, "gitman")
	build := exec.Command("go", "build", "-o", gitmanBinary, "github.com/mmrzaf/gitman/cmd/gitman")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build gitman: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// pipeline passes build and test, then deploys main to production. A
// commit whose test.txt says "fail" fails its test step.
const pipeline = `image: alpine:3.20
targets:
  production:
    branch: main
steps:
  - name: build
    run: 'true'
  - name: test
    run: 'true'
  - name: deploy
    type: deploy
    when: target
    run: 'true'
`

// trackingListener remembers its connections so a test can cut them all,
// as a restart or a dropped network would, and counts the event streams
// opened over them.
type trackingListener struct {
	net.Listener
	mu      sync.Mutex
	conns   []net.Conn
	streams int
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.conns = append(l.conns, c)
	return &trackingConn{Conn: c, l: l}, nil
}

func (l *trackingListener) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

func (l *trackingListener) opened() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.streams
}

// streamRequest starts a request for /events.
var streamRequest = []byte("GET /events?")

// trackingConn counts the requests for /events that arrive on it. A
// request line can arrive split over reads: while a handler answers, the
// server keeps a one-byte read pending on the connection, and the next
// request's first byte lands there. So the search runs over the bytes
// carried from the previous read as well.
type trackingConn struct {
	net.Conn
	l    *trackingListener
	tail []byte
}

func (c *trackingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	seen := append(c.tail, p[:n]...)
	if found := bytes.Count(seen, streamRequest); found > 0 {
		c.l.mu.Lock()
		c.l.streams += found
		c.l.mu.Unlock()
	}
	c.tail = append([]byte(nil), seen[max(0, len(seen)-len(streamRequest)+1):]...)
	return n, err
}

// verbs are the commands a checkout uses.
var verbs = map[string]func(*terminal, context.Context, []string) error{
	"status": (*terminal).status, "deployments": (*terminal).deployments, "runs": (*terminal).runs,
	"wait": (*terminal).wait, "log": (*terminal).log, "run": (*terminal).run,
}

type cliEnv struct {
	t        *testing.T
	db       *postgres.DB
	ci       *ci.Service
	people   *auth.Service
	repos    *reposvc.Service
	repo     *reposvc.Repo
	alice    *auth.Person
	token    string
	base     string
	checkout string
	listener *trackingListener
}

// newCLIEnv starts a Gitman web server with a repository, example-app,
// whose main branch runs and deploys on push, and a checkout of it whose
// Gitman remote is called "deploy" and whose Git credential is alice's
// write token, deploy-bot.
func newCLIEnv(t *testing.T) *cliEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	database := pgtest.Open(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "Alice"}, {"GIT_AUTHOR_EMAIL", "alice@example.com"},
		{"GIT_COMMITTER_NAME", "Alice"}, {"GIT_COMMITTER_EMAIL", "alice@example.com"},
	} {
		t.Setenv(kv[0], kv[1])
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &trackingListener{Listener: ln}
	base := "http://" + ln.Addr().String()
	cfg := &config.Config{
		Retention: config.DefaultRetention(), DatabaseURL: database.Pool.Config().ConnString(),
		DataDir: t.TempDir(), PublicURL: base, Port: 8080, LogLevel: "info", LogFormat: "text",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := push.Install(cfg.HooksPath(), gitmanBinary); err != nil {
		t.Fatal(err)
	}
	store := git.NewStore(cfg.ReposPath())
	t.Cleanup(store.Close)
	people, repos, runs := auth.NewService(database), reposvc.NewService(database, store, ""), ci.NewService(database)
	app, err := web.New(cfg, web.Services{
		People: people, Repos: repos, CI: runs, Refs: push.NewRefs(database, people, repos, runs),
		Activity: activity.NewService(database), Ping: database.Ping, Listen: database.Listen, Version: version,
	}, slog.New(slog.NewTextHandler(serverLog(t), &slog.HandlerOptions{Level: slog.LevelWarn})))
	if err != nil {
		t.Fatal(err)
	}
	serving, stop := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = app.Serve(serving, listener)
	}()
	t.Cleanup(func() {
		stop()
		<-served
	})

	ctx := context.Background()
	alice, err := people.Create(ctx, "alice", "correct-horse-battery", false, "")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := repos.Create(ctx, "example-app", "", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := repos.SaveRule(ctx, repo.ID, reposvc.Rule{
		Kind: git.KindBranch, Pattern: "*", PushPolicy: reposvc.PushEveryone, RunOnPush: true, AllowDeploy: true,
	}, ""); err != nil {
		t.Fatal(err)
	}
	if err := runs.RegisterWorker(ctx, "w1", "host"); err != nil {
		t.Fatal(err)
	}
	token, _, err := people.CreateToken(ctx, alice.ID, "deploy-bot", auth.ScopeWrite, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	e := &cliEnv{
		t: t, db: database, ci: runs, people: people, repos: repos, repo: repo, alice: alice, token: token,
		base: base, checkout: filepath.Join(t.TempDir(), "example-app"), listener: listener,
	}
	e.git("init", "--quiet", "-b", "main", e.checkout)
	e.git("remote", "add", "deploy", base+"/example-app.git")
	e.useToken(token)
	e.commit("first", "pass")
	return e
}

// serverLog collects what the server logs, and shows it when the test
// fails.
func serverLog(t *testing.T) io.Writer {
	var mu sync.Mutex
	var buf bytes.Buffer
	t.Cleanup(func() {
		if t.Failed() {
			mu.Lock()
			defer mu.Unlock()
			t.Logf("server log:\n%s", buf.String())
		}
	})
	return writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// useToken makes token the Git credential the checkout's helper returns.
func (e *cliEnv) useToken(token string) {
	e.git("config", "--replace-all", "credential.helper", "!f() { echo username=alice; echo password="+token+"; }; f")
}

// git runs Git in the checkout.
func (e *cliEnv) git(args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	if args[0] != "init" {
		cmd.Dir = e.checkout
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit commits the pipeline with test.txt saying outcome.
func (e *cliEnv) commit(message, outcome string) string {
	e.t.Helper()
	for name, content := range map[string]string{".gitman.yml": pipeline, "test.txt": outcome + "\n"} {
		if err := os.WriteFile(filepath.Join(e.checkout, name), []byte(content), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
	e.git("add", "-A")
	e.git("commit", "--quiet", "--allow-empty", "-m", message)
	return e.git("rev-parse", "HEAD")
}

// push pushes HEAD to a branch of the Gitman remote.
func (e *cliEnv) push(branch string) {
	e.t.Helper()
	e.git("push", "--quiet", "deploy", "HEAD:refs/heads/"+branch)
}

// work plays the worker for the next queued run: every step passes,
// except test when the commit's test.txt says "fail".
func (e *cliEnv) work() *ci.Claim {
	e.t.Helper()
	ctx := context.Background()
	claim, err := e.ci.ClaimNext(ctx, "w1", 30*time.Minute, []string{"alpine:3.20"})
	if err != nil || claim == nil {
		e.t.Fatalf("ClaimNext = %+v, %v", claim, err)
	}
	fail := strings.Contains(e.git("show", claim.Commit+":test.txt"), "fail")
	status := ci.StatusPassed
	for _, step := range claim.Steps {
		if step.Skipped {
			continue
		}
		if status == ci.StatusFailed {
			break
		}
		if err := e.ci.StepStarted(ctx, claim.RunID, step.ID); err != nil {
			e.t.Fatal(err)
		}
		if step.Type == ci.StepDeploy {
			if err := e.ci.BeginDeployment(ctx, claim.RunID, step.ID); err != nil {
				e.t.Fatal(err)
			}
		}
		code := 0
		stepStatus := ci.StepPassed
		output := step.Name + " ok\n"
		if step.Name == "test" && fail {
			code, stepStatus, status = 1, ci.StepFailed, ci.StatusFailed
			output = strings.Repeat("noise\n", 50) + "FAIL: TestCheckout\n"
		}
		if err := e.ci.AppendLog(ctx, claim.RunID, step.ID, 0, output); err != nil {
			e.t.Fatal(err)
		}
		if err := e.ci.StepFinished(ctx, claim.RunID, step.ID, stepStatus, &code); err != nil {
			e.t.Fatal(err)
		}
	}
	reason := ""
	if status == ci.StatusFailed {
		reason = "Step test failed."
	}
	if err := e.ci.Finish(ctx, claim.RunID, ci.Outcome{Status: status, Reason: reason}); err != nil {
		e.t.Fatal(err)
	}
	return claim
}

// workRun waits until run number exists, then works it.
func (e *cliEnv) workRun(number int64) {
	e.t.Helper()
	waitFor(e.t, func() bool {
		_, err := e.ci.Run(context.Background(), e.repo.ID, number)
		return err == nil
	})
	if claim := e.work(); claim.Number != number {
		e.t.Fatalf("worked run #%d, want #%d", claim.Number, number)
	}
}

// result is how a verb ended.
type result struct {
	code        int
	out, errOut string
}

// cli runs a verb in the checkout as main would, with ctx standing in for
// Ctrl-C.
func (e *cliEnv) cli(ctx context.Context, name string, args ...string) result {
	var out, errOut bytes.Buffer
	t := &terminal{dir: e.checkout, out: &out, errOut: &errOut}
	code := 0
	if err := verbs[name](t, ctx, args); err != nil {
		code = report(err, &errOut)
	}
	return result{code: code, out: out.String(), errOut: errOut.String()}
}

// start runs a verb in the background; its result arrives on the channel.
// The verb ends with the test, so one that a failed test left following
// never runs on into the next test.
func (e *cliEnv) start(ctx context.Context, name string, args ...string) <-chan result {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan result, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		done <- e.cli(ctx, name, args...)
	}()
	e.t.Cleanup(func() {
		cancel()
		<-exited
	})
	return done
}

func (e *cliEnv) await(done <-chan result) result {
	e.t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(30 * time.Second):
		e.t.Fatal("the verb did not finish")
	}
	return result{}
}

func expectExit(t *testing.T, r result, code int, out ...string) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit %d, want %d\nstdout:\n%s\nstderr:\n%s", r.code, code, r.out, r.errOut)
	}
	for _, s := range out {
		if !strings.Contains(r.out+r.errOut, s) {
			t.Fatalf("output lacks %q\nstdout:\n%s\nstderr:\n%s", s, r.out, r.errOut)
		}
	}
}

func TestWaitFollowsAPushToItsOutcome(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	done := e.start(context.Background(), "wait")
	e.work()
	r := e.await(done)
	expectExit(t, r, exitPassed, "Run #1 of branch main", "#1 passed    build", "#1 passed    deploy", "Run #1 passed in", e.base+"/example-app/runs/1")
	if r.errOut != "" {
		t.Errorf("a passing wait wrote diagnostics: %q", r.errOut)
	}

	// Waiting again for the finished run says once where it is and once
	// how it ended.
	again := e.cli(context.Background(), "wait")
	expectExit(t, again, exitPassed)
	if n := strings.Count(again.out, e.base+"/example-app/runs/1"); n != 1 {
		t.Errorf("the run's address is printed %d times, want once:\n%s", n, again.out)
	}
	if n := strings.Count(again.out, "Run #1 passed"); n != 1 || strings.Contains(again.out, "(passed)") {
		t.Errorf("the run's outcome is printed %d times, want once at the end:\n%s", n, again.out)
	}
}

func TestWaitReportsAFailureWithItsLogTail(t *testing.T) {
	e := newCLIEnv(t)
	e.commit("break the checkout", "fail")
	e.push("main")
	done := e.start(context.Background(), "wait")
	e.work()
	r := e.await(done)
	expectExit(t, r, exitFailed, "#1 failed    test", "Run #1 failed", "Step test failed.", "--- last 40 lines of test ---", "FAIL: TestCheckout", e.base+"/example-app/runs/1")
	if strings.Count(r.out, "noise") != 39 {
		t.Errorf("tail shows %d noise lines, want 39 (40 lines with the failure)", strings.Count(r.out, "noise"))
	}
}

func TestWaitExitCodes(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	if err := e.ci.Cancel(context.Background(), e.repo.ID, 1, "alice"); err != nil {
		t.Fatal(err)
	}
	expectExit(t, e.cli(context.Background(), "wait"), exitCancelled, "Run #1 cancelled", "Cancelled by alice.")
	expectExit(t, e.cli(context.Background(), "wait", "1"), exitCancelled)

	e.commit("not pushed", "pass")
	expectExit(t, e.cli(context.Background(), "wait"), exitNoAnswer, "has no run of")
	expectExit(t, e.cli(context.Background(), "wait", "9"), exitNoAnswer, "example-app has no run #9.")
	expectExit(t, e.cli(context.Background(), "wait", "one"), exitNoAnswer, "usage: gitman wait")
}

func TestWaitFollowsEveryRefOfTheCommit(t *testing.T) {
	e := newCLIEnv(t)
	e.commit("break the checkout", "fail")
	e.push("main")
	e.work() // #1 on main fails
	// The same commit on two more branches: one run cancelled, one failing.
	e.push("release")
	if r := e.cli(context.Background(), "run", "--json", "--cancel", "2"); r.code != exitPassed {
		t.Fatalf("cancel: %+v", r)
	}
	e.push("hotfix")
	done := e.start(context.Background(), "wait", "--json")
	e.work() // #3 on hotfix fails too
	r := e.await(done)
	expectExit(t, r, exitFailed)
	var runs []web.Run
	if err := json.Unmarshal([]byte(r.out), &runs); err != nil {
		t.Fatalf("stdout is not the runs as JSON: %v\n%s", err, r.out)
	}
	got := map[string]string{}
	for _, run := range runs {
		got[run.RefName] = fmt.Sprintf("#%d %s", run.Number, run.Status)
	}
	if len(runs) != 3 || got["main"] != "#1 failed" || got["release"] != "#2 cancelled" || got["hotfix"] != "#3 failed" {
		t.Fatalf("followed %v", got)
	}
	if !strings.Contains(r.errOut, "#3 failed    test") {
		t.Errorf("progress did not go to stderr with --json:\n%s", r.errOut)
	}
}

func TestWaitAfterARerunFollowsOnlyTheRerun(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	ctx := context.Background()
	claim, err := e.ci.ClaimNext(ctx, "w1", 30*time.Minute, []string{"alpine:3.20"})
	if err != nil || claim == nil {
		t.Fatal(claim, err)
	}
	if err := e.ci.Finish(ctx, claim.RunID, ci.Outcome{Status: ci.StatusFailed, Reason: "The worker's host went away."}); err != nil {
		t.Fatal(err)
	}
	done := e.start(ctx, "run", "--again", "1")
	e.workRun(2)
	expectExit(t, e.await(done), exitPassed, "Run #2 passed")
	expectExit(t, e.cli(ctx, "wait"), exitPassed, "Run #2 passed")
}

func TestWaitSurvivesAStreamThatDrops(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	done := e.start(context.Background(), "wait")
	waitFor(t, func() bool { return e.listener.opened() > 0 })
	e.listener.cut()
	// The run is worked only once the stream is back: a read cut off with it
	// is asked again by itself, and would otherwise see the run finished.
	waitFor(t, func() bool { return e.listener.opened() > 1 })
	e.work()
	expectExit(t, e.await(done), exitPassed, "#1 passed    deploy", "Run #1 passed")
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWaitEndsWhenTheTokenIsRevoked(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	done := e.start(context.Background(), "wait")
	waitFor(t, func() bool { return e.listener.opened() > 0 })
	tokens, err := e.people.ListTokens(context.Background(), e.alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range tokens {
		if _, err := e.people.RevokeToken(context.Background(), e.alice.ID, tok.ID); err != nil {
			t.Fatal(err)
		}
	}
	expectExit(t, e.await(done), exitNoAnswer, "access token is invalid, expired or revoked")
}

func TestInterruptStopsWatchingNotTheRun(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	ctx, interrupt := context.WithCancel(context.Background())
	done := e.start(ctx, "wait")
	waitFor(t, func() bool { return e.listener.opened() > 0 })
	interrupt()
	expectExit(t, e.await(done), exitInterrupted, "stopped watching; run #1 goes on: "+e.base+"/example-app/runs/1")
	run, err := e.ci.Run(context.Background(), e.repo.ID, 1)
	if err != nil || run.Status != ci.StatusQueued {
		t.Fatalf("run after the interrupt = %v, %v", run.Status, err)
	}
}

func TestNoStoredCredentialFailsAtOnce(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	e.git("config", "--unset-all", "credential.helper")
	// Askpass programs are ignored too: nothing may wait on a person.
	t.Setenv("GIT_ASKPASS", "/bin/false")
	t.Setenv("SSH_ASKPASS", "/bin/false")
	started := time.Now()
	r := e.cli(context.Background(), "wait")
	expectExit(t, r, exitNoAnswer, "Git has no stored credential for "+e.base)
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("took %s to give up", took)
	}
	if r.out != "" {
		t.Errorf("a diagnostic went to stdout: %q", r.out)
	}
}

func TestRemoteResolution(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	e.work()
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)
	e.git("remote", "add", "origin", other.URL+"/alice/example-app.git")
	e.git("remote", "add", "laptop", "/srv/git/example-app.git")
	expectExit(t, e.cli(context.Background(), "status"), exitPassed, "production")

	e.git("remote", "add", "mirror", e.base+"/example-app.git")
	expectExit(t, e.cli(context.Background(), "status"), exitNoAnswer, "remotes deploy, mirror all answer as Gitman servers; choose one with --remote")
	expectExit(t, e.cli(context.Background(), "status", "--remote", "mirror"), exitPassed, "production")
	expectExit(t, e.cli(context.Background(), "status", "--remote", "origin"), exitNoAnswer, `remote "origin" (`+other.URL+"/alice/example-app.git) does not answer as a Gitman server")

	e.git("remote", "remove", "mirror")
	e.git("remote", "remove", "deploy")
	expectExit(t, e.cli(context.Background(), "status"), exitNoAnswer, "no remote answers as a Gitman server", "laptop (not an HTTP address)")
}

func TestStatusShowsWhatIsLive(t *testing.T) {
	e := newCLIEnv(t)
	first := e.git("rev-parse", "HEAD")
	e.push("main")
	e.work()
	e.commit("second", "pass")
	e.push("main")

	r := e.cli(context.Background(), "status")
	expectExit(t, r, exitPassed, "production  -  "+first[:7], "from branch main", "run #1", "alice", "main is 1 commit ahead", "run #1 passed")
	// The deploy step succeeded and a later one failed: the version is live,
	// and nothing here may read as if all were well.
	if _, err := e.db.Pool.Exec(context.Background(), `UPDATE deployments SET outcome = 'failed'`); err != nil {
		t.Fatal(err)
	}
	expectExit(t, e.cli(context.Background(), "status"), exitPassed, "run #1 FAILED after deploying")
	expectExit(t, e.cli(context.Background(), "deployments"), exitPassed, "* production  -  "+first[:7], "run #1 FAILED after deploying")
	expectExit(t, e.cli(context.Background(), "deployments", "nowhere"), exitNoAnswer, `Nothing has been deployed to "nowhere"`)

	r = e.cli(context.Background(), "status", "--json")
	expectExit(t, r, exitPassed)
	var repo web.Repository
	if err := json.Unmarshal([]byte(r.out), &repo); err != nil {
		t.Fatalf("status --json: %v\n%s", err, r.out)
	}
	if len(repo.Targets) != 1 || repo.Targets[0].Commit != first || repo.Targets[0].Comparison.NotDeployed != 1 {
		t.Fatalf("targets = %+v", repo.Targets)
	}
}

func TestLogPrintsARunsOutput(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	e.work()
	expectExit(t, e.cli(context.Background(), "log"), exitPassed, "== build (passed) ==\nbuild ok\n== test (passed) ==\ntest ok\n")
	r := e.cli(context.Background(), "log", "--step", "test", "1")
	expectExit(t, r, exitPassed)
	if r.out != "test ok\n" {
		t.Fatalf("log --step test = %q", r.out)
	}
	expectExit(t, e.cli(context.Background(), "log", "--step", "lint", "1"), exitNoAnswer, `run #1 has no step named "lint"; its steps are: build, test, deploy`)
	// Flags may follow the run number, and "--" ends them.
	if r := e.cli(context.Background(), "log", "1", "--step", "test"); r.code != exitPassed || r.out != "test ok\n" {
		t.Fatalf("log 1 --step test = %d %q %q", r.code, r.out, r.errOut)
	}
	expectExit(t, e.cli(context.Background(), "log", "--", "--step"), exitNoAnswer, `"--step" is not a run number`)
	expectExit(t, e.cli(context.Background(), "log", "1", "2"), exitNoAnswer, "usage: gitman log")
}

// A step skipped when the run starts is printed in its place in the
// pipeline, not first.
func TestWaitPrintsStepsInPipelineOrder(t *testing.T) {
	e := newCLIEnv(t)
	e.push("release") // no target: deploy is skipped from the start
	done := e.start(context.Background(), "wait")
	e.workRun(1)
	r := e.await(done)
	expectExit(t, r, exitPassed)
	build, test, deploy := strings.Index(r.out, " build"), strings.Index(r.out, " test"), strings.Index(r.out, "skipped   deploy")
	if build < 0 || test < build || deploy < test {
		t.Fatalf("steps out of pipeline order:\n%s", r.out)
	}
}

func TestRunsListsRecentRuns(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	e.work()
	e.push("release")
	expectExit(t, e.cli(context.Background(), "runs"), exitPassed, "#2  queued", "#1  passed", "branch main", "alice")
	for _, c := range []struct {
		args    []string
		shows   string
		missing string
	}{
		{[]string{"--status", "passed"}, "#1  passed", "#2"},
		{[]string{"--ref", "release"}, "#2  queued", "#1"},
		{[]string{"--target", "production"}, "#1  passed", "#2"},
		{[]string{"--status", "failed"}, "No runs match.", "#"},
	} {
		r := e.cli(context.Background(), "runs", c.args...)
		expectExit(t, r, exitPassed, c.shows)
		if strings.Contains(r.out, c.missing) {
			t.Errorf("runs %v shows %s:\n%s", c.args, c.missing, r.out)
		}
	}
	expectExit(t, e.cli(context.Background(), "runs", "--status", "broken"), exitNoAnswer, `There is no run status "broken"`)
	r := e.cli(context.Background(), "runs", "--json")
	var list web.RunList
	if err := json.Unmarshal([]byte(r.out), &list); err != nil || len(list.Runs) != 2 {
		t.Fatalf("runs --json: %v\n%s", err, r.out)
	}
}

func TestRunStartsARunOfARefAndWaits(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	e.work()
	done := e.start(context.Background(), "run")
	e.workRun(2)
	expectExit(t, e.await(done), exitPassed, "Run #2 of branch main", "#2 passed    deploy", "Run #2 passed")
	run, err := e.ci.Run(context.Background(), e.repo.ID, 2)
	if err != nil || run.Trigger != ci.TriggerManual || run.Actor != "alice" || run.Token != "deploy-bot" {
		t.Fatalf("run #2 = %+v, %v", run, err)
	}
	expectExit(t, e.cli(context.Background(), "runs"), exitPassed, "manual  alice, token deploy-bot", "push    alice  ")
	expectExit(t, e.cli(context.Background(), "run", "no-such-ref"), exitNoAnswer, `example-app has no branch or tag named "no-such-ref"`)
}

func TestRunAgainRollsBackToAnOlderCommit(t *testing.T) {
	e := newCLIEnv(t)
	first := e.git("rev-parse", "HEAD")
	e.push("main")
	e.work()
	second := e.commit("second", "pass")
	e.push("main")
	e.work()
	expectExit(t, e.cli(context.Background(), "status"), exitPassed, second[:7], "up to date with main")

	done := e.start(context.Background(), "run", "--again", "1")
	e.workRun(3)
	expectExit(t, e.await(done), exitPassed, "Run #3 of branch main at "+first[:7], "Run #3 passed")
	r := e.cli(context.Background(), "status")
	expectExit(t, r, exitPassed, first[:7], "run #3", "main is 1 commit ahead")
}

func TestRunCancelledFromAnotherTerminalExits2(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	e.work()
	done := e.start(context.Background(), "run", "main")
	waitFor(t, func() bool { return e.listener.opened() > 0 })
	expectExit(t, e.cli(context.Background(), "run", "--cancel", "2"), exitPassed, "Cancelled run #2")
	expectExit(t, e.await(done), exitCancelled, "Run #2 cancelled", "Cancelled by alice, token deploy-bot.")
	expectExit(t, e.cli(context.Background(), "run", "--cancel", "2"), exitNoAnswer, "Run #2 had already finished.")
	expectExit(t, e.cli(context.Background(), "run", "--cancel", "2", "--again", "1"), exitNoAnswer, "usage: gitman run")
}

func TestRunOnARefThePersonMayNotPushIsRefused(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	e.push("locked")
	if err := e.repos.SaveRule(context.Background(), e.repo.ID, reposvc.Rule{
		Kind: git.KindBranch, Pattern: "locked", PushPolicy: reposvc.PushAdmins, RunOnPush: true,
	}, ""); err != nil {
		t.Fatal(err)
	}
	expectExit(t, e.cli(context.Background(), "run", "locked"), exitNoAnswer, "You may not push to branch locked, so you may not run it.")
	expectExit(t, e.cli(context.Background(), "run", "--again", "2"), exitNoAnswer, "You may not push to branch locked, so you may not run it.")
}

func TestReadTokenCannotRun(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	read, _, err := e.people.CreateToken(context.Background(), e.alice.ID, "reader", auth.ScopeRead, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.useToken(read)
	expectExit(t, e.cli(context.Background(), "runs"), exitPassed, "#1  queued")
	for _, args := range [][]string{{"main"}, {"--again", "1"}, {"--cancel", "1"}} {
		expectExit(t, e.cli(context.Background(), "run", args...), exitNoAnswer, "This access token can only read.")
	}
}

func TestTokenForAnotherRepositoryFindsNothing(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	other, err := e.repos.Create(context.Background(), "billing", "", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	scoped, _, err := e.people.CreateToken(context.Background(), e.alice.ID, "billing-bot", auth.ScopeWrite, nil, []string{other.ID})
	if err != nil {
		t.Fatal(err)
	}
	e.useToken(scoped)
	for _, verb := range []string{"status", "runs", "wait", "run"} {
		expectExit(t, e.cli(context.Background(), verb), exitNoAnswer, `There is no repository named “example-app”.`)
	}
}

// A client of another version says so once, on stderr, and carries on.
func TestVersionMismatchIsSaidOnce(t *testing.T) {
	e := newCLIEnv(t)
	e.push("main")
	server := version
	version = "1.2.0"
	t.Cleanup(func() { version = server })
	done := e.start(context.Background(), "wait")
	waitFor(t, func() bool { return e.listener.opened() > 0 })
	e.listener.cut()
	e.work()
	r := e.await(done)
	expectExit(t, r, exitPassed, "Run #1 passed")
	warning := "gitman: this client is 1.2.0 and the server is " + server + "; carrying on\n"
	if strings.Count(r.errOut, warning) != 1 || strings.Contains(r.out, "carrying on") {
		t.Fatalf("the warning is not once on stderr:\nstdout:\n%s\nstderr:\n%s", r.out, r.errOut)
	}
}

// Help asked for is the answer, on stdout, exit 0; a wrong invocation gets
// the command's usage on stderr, exit 3. Neither needs a checkout.
func TestVerbsAnswerHelpAndRefuseWrongUse(t *testing.T) {
	for name, verb := range verbs {
		for _, c := range []struct {
			args        []string
			code        int
			out, errOut string
		}{
			{[]string{"--help"}, exitPassed, "usage: gitman " + name, ""},
			{[]string{"--no-such-flag"}, exitNoAnswer, "", "usage: gitman " + name},
			{[]string{"1", "2", "3"}, exitNoAnswer, "", "usage: gitman " + name},
		} {
			var out, errOut bytes.Buffer
			code := report(verb(&terminal{dir: t.TempDir(), out: &out, errOut: &errOut}, context.Background(), c.args), &errOut)
			if code != c.code || !strings.Contains(out.String(), c.out) || !strings.Contains(errOut.String(), c.errOut) ||
				(c.out == "" && out.Len() > 0) || (c.errOut == "" && errOut.Len() > 0) {
				t.Errorf("gitman %s %v: exit %d\nstdout:\n%s\nstderr:\n%s", name, c.args, code, out.String(), errOut.String())
			}
		}
	}
}
