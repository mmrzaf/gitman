package web

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/activity"
	"github.com/mmrzaf/gitman/internal/apperr"
	"github.com/mmrzaf/gitman/internal/auth"
	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/config"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres/pgtest"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
)

// renderingApp is an App with templates and assets but no services, for
// rendering pages from constructed data.
func renderingApp(t *testing.T) *App {
	t.Helper()
	assets, err := loadAssets()
	if err != nil {
		t.Fatal(err)
	}
	views, err := loadViews(assets)
	if err != nil {
		t.Fatalf("templates do not parse: %v", err)
	}
	return &App{assets: assets, views: views, hub: newHub(), now: time.Now,
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func sampleRun(status ci.Status) *ci.RunDetail {
	started := time.Now().Add(-90 * time.Second)
	finished := time.Now().Add(-10 * time.Second)
	code, fail := 0, 2
	run := &ci.RunDetail{
		Summary: ci.Summary{ID: "run-1", RepoName: "storefront", Number: 42, RefKind: git.KindBranch, RefName: "develop",
			Commit: strings.Repeat("a", 40), Trigger: ci.TriggerPush, Status: status, Target: "staging", Actor: "carol",
			QueuedAt: started, StartedAt: &started},
		Version: "3f2a91c",
		Steps: []ci.StepDetail{
			{ID: "s0", Index: 0, Name: "test", Status: ci.StepPassed, ExitCode: &code, StartedAt: &started, FinishedAt: &finished},
			{ID: "s1", Index: 1, Name: "deploy", Status: ci.StepFailed, ExitCode: &fail, StartedAt: &started, FinishedAt: &finished},
			{ID: "s2", Index: 2, Name: "notify", Status: ci.StepSkipped},
		},
		Results: []ci.SummaryEntry{{Key: "image", Value: "storefront:3f2a91c"}},
	}
	if status == ci.StatusFailed {
		run.Reason = `Step "deploy" exited with code 2.`
		run.FinishedAt = &finished
	}
	return run
}

func TestRunPageRenders(t *testing.T) {
	a := renderingApp(t)
	for _, status := range []ci.Status{ci.StatusFailed, ci.StatusRunning} {
		t.Run(string(status), func(t *testing.T) {
			run := sampleRun(status)
			req := httptest.NewRequest(http.MethodGet, "/storefront/runs/42", nil)
			page := runPage{CanRun: true, repoFrame: repoFrame{Repo: &reposvc.Repo{Name: "storefront"}}, Run: run, Selected: selectedStep(req, run),
				Log: splitLog("building\n<script>alert(1)</script>\n", 1), LogAfter: 3, Now: time.Now(), Duration: 80 * time.Second}
			rec := httptest.NewRecorder()
			a.render(rec, signedIn(req), http.StatusOK, "run", "#42 · storefront", page)
			body := rec.Body.String()
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d:\n%s", rec.Code, body)
			}
			for _, want := range []string{"Run #42", "develop", "staging", "deploy", "exit code 2", "storefront:3f2a91c",
				`data-log-step="s1"`, `data-log-after="3"`, "&lt;script&gt;", "1m 20s", `id="L2"`, `href="?step=0"`,
				`aria-current="step"`, `data-error-pattern="`} {
				if !strings.Contains(body, want) {
					t.Errorf("page lacks %q", want)
				}
			}
			live := strings.Contains(body, `data-live-events="/events?run=run-1"`)
			if live != (status == ci.StatusRunning) {
				t.Errorf("live stream present = %v for a %s run", live, status)
			}
			if status == ci.StatusFailed && !strings.Contains(body, "Run again") {
				t.Error("a finished run offers no way to run it again")
			}
			if status == ci.StatusRunning && !strings.Contains(body, ">Cancel<") {
				t.Error("a running run offers no way to cancel it")
			}
		})
	}
}

func TestSelectedStep(t *testing.T) {
	run := sampleRun(ci.StatusFailed)
	pick := func(query string) string {
		s := selectedStep(httptest.NewRequest(http.MethodGet, "/x"+query, nil), run)
		if s == nil {
			return ""
		}
		return s.Name
	}
	if got := pick(""); got != "deploy" {
		t.Errorf("default step = %q, want the failed one", got)
	}
	if got := pick("?step=0"); got != "test" {
		t.Errorf("?step=0 = %q", got)
	}
	if got := pick("?step=9"); got != "deploy" {
		t.Errorf("an out-of-range ?step = %q, want the default", got)
	}
	run.Steps[1].Status = ci.StepRunning
	if got := pick(""); got != "deploy" {
		t.Errorf("default step while running = %q", got)
	}
}

func TestFormatDurationAndLogCleaning(t *testing.T) {
	for d, want := range map[time.Duration]string{45 * time.Second: "45s", 185 * time.Second: "3m 05s", 3720 * time.Second: "1h 02m"} {
		if got := formatDuration(d); got != want {
			t.Errorf("formatDuration(%v) = %q, want %q", d, got, want)
		}
	}
	if got := ansiEscape.ReplaceAllString("\x1b[32mok\x1b[0m \x1b]0;title\x07done", ""); got != "ok done" {
		t.Errorf("terminal escapes left in log: %q", got)
	}
	if got := safeFileName("build & test/2"); got != "build-test-2" {
		t.Errorf("safeFileName = %q", got)
	}
}

func TestHubNeverBlocks(t *testing.T) {
	h := newHub()
	slow, unsubscribe := h.subscribe()
	defer unsubscribe()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 1000; i++ {
			h.publish(notice{channel: ci.NotifyChannel, payload: "r"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("publishing blocked on a subscriber that does not read")
	}
	if len(slow.notices) == 0 {
		t.Fatal("the subscriber received nothing")
	}
	if !slow.missed.Load() {
		t.Fatal("the notices the subscriber missed were not remembered, so it would never catch up")
	}
}

// TestEventStreamRefusesAMalformedRun keeps a stream from echoing what a
// caller put in ?run= into its own events, where a line break would
// start an event of the caller's making.
func TestEventStreamRefusesAMalformedRun(t *testing.T) {
	a := renderingApp(t)
	req := httptest.NewRequest(http.MethodGet, "/events?run="+url.QueryEscape("run-1\nevent: change\ndata: forged"), nil)
	if err := a.events(httptest.NewRecorder(), req); apperr.KindOf(err) != apperr.KindInvalid {
		t.Fatalf("events = %v; want the request refused as invalid", err)
	}
}

// eventStreamFixture is a minimal, DB-backed App for testing /events'
// notice filtering: real enough that mustReadRun/mustReadStep's
// readability checks work, without the full session/routing stack
// setup and browser build. The returned handler already carries person
// in its request context, the way page's session middleware would.
func eventStreamFixture(t *testing.T) (a *App, handler http.HandlerFunc) {
	t.Helper()
	database := pgtest.Open(t)
	store := git.NewStore(t.TempDir())
	t.Cleanup(store.Close)
	repos := reposvc.NewService(database, store, "")
	people := auth.NewService(database)
	a = &App{people: people, repos: repos, ci: ci.NewService(database), hub: newHub(), now: time.Now,
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	r, err := repos.Create(context.Background(), "demo", "", "main", "")
	if err != nil {
		t.Fatal(err)
	}
	person, err := people.Create(context.Background(), "carol", "correct-horse-battery", false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Pool.Exec(context.Background(), `
		INSERT INTO runs (id, repo_id, number, commit_hash, trigger, status, ref_kind, ref_name)
		VALUES ('run-1', $1, 1, 'abc123', 'manual', 'queued', 'branch', 'main')
	`, r.ID); err != nil {
		t.Fatal(err)
	}
	session, _, err := people.CreateSession(context.Background(), person, sessionTTL, "127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	handler = func(w http.ResponseWriter, req *http.Request) {
		req = req.WithContext(context.WithValue(req.Context(), personKey{}, person))
		req = req.WithContext(context.WithValue(req.Context(), sessionTokenKey{}, session))
		if err := a.events(w, req); err != nil {
			t.Error(err)
		}
	}
	return a, handler
}

func TestEventStreamSendsChanges(t *testing.T) {
	a, handler := eventStreamFixture(t)
	server := httptest.NewServer(handler)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/events?run=run-1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}

	lines := bufio.NewScanner(resp.Body)
	next := func() string {
		for lines.Scan() {
			if line := lines.Text(); strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "data:") {
				return line
			}
		}
		return ""
	}
	// Another run's change, and the activity feed's, are filtered out;
	// this run's arrives.
	go func() {
		time.Sleep(100 * time.Millisecond)
		a.hub.publish(notice{channel: activity.NotifyChannel, payload: "repo-1"})
		a.hub.publish(notice{channel: ci.NotifyChannel, payload: "run-2"})
		a.hub.publish(notice{channel: ci.NotifyChannel, payload: "run-1"})
	}()
	if got := next(); got != "event: change" {
		t.Fatalf("first event line = %q", got)
	}
	if got := next(); got != "data: run-1" {
		t.Fatalf("change data = %q, want run-1 only", got)
	}
}

// TestEventStreamFollowsActivity is a page with no run of its own — Home,
// or a Repository page — which must update for a push or a settings
// change, not only for runs.
func TestEventStreamFollowsActivity(t *testing.T) {
	a, handler := eventStreamFixture(t)
	server := httptest.NewServer(handler)
	defer server.Close()
	repo, err := a.repos.GetByName(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	go func() {
		time.Sleep(100 * time.Millisecond)
		a.hub.publish(notice{channel: activity.NotifyChannel, payload: repo.ID})
	}()
	lines := bufio.NewScanner(resp.Body)
	for lines.Scan() {
		if lines.Text() == "event: change" {
			return
		}
	}
	t.Fatal("no change event for a push or settings change")
}

func TestLivePagesRender(t *testing.T) {
	a := renderingApp(t)
	now := time.Now()
	run := ci.Summary{ID: "run-1", RepoName: "storefront", Number: 42, RefKind: git.KindBranch, RefName: "develop",
		Status: ci.StatusRunning, Actor: "carol", QueuedAt: now}
	feed := []activity.Entry{{Kind: activity.KindRun, RepoName: "storefront", At: now, RunNumber: 41, Status: "passed"}}
	repo := &reposvc.Repo{ID: "r1", Name: "storefront", DefaultBranch: "main"}

	pages := []struct {
		name string
		data any
		want []string
	}{
		{"home", homePage{Repos: []homeRepo{{Name: "storefront", Running: []ci.Summary{run}}}, Timeline: feed, CreateForm: newForm(nil)},
			[]string{`data-live-events="/events"`, `href="/storefront/runs/42"`, `data-live-region="repos"`}},
		{"repository", repositoryPage{repoFrame: repoFrame{Repo: repo, Section: "overview"}, CloneURL: "storefront.git", DefaultExists: true,
			Branches: []refRow{{IndexedRef: reposvc.IndexedRef{Kind: git.KindBranch, Name: "develop", Commit: strings.Repeat("b", 40), UpdatedAt: now}, LatestRun: &run}}},
			[]string{`data-live-events="/events?repo=r1"`, `href="/storefront/runs/42"`, `data-live-region="branches"`, `data-live-region="tags"`,
				`href="/storefront/commits?base=main&amp;ref=develop"`, `aria-current="page">`}},
		{"commit", commitPage{repoFrame: repoFrame{Repo: repo}, Commit: &git.Commit{Hash: strings.Repeat("c", 40), Subject: "Fix it"}, Diff: &git.Diff{}},
			[]string{"Fix it", "Browse files"}},
	}
	for _, p := range pages {
		t.Run(p.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			a.render(rec, signedIn(httptest.NewRequest(http.MethodGet, "/", nil)), http.StatusOK, p.name, p.name, p.data)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d:\n%s", rec.Code, rec.Body.String())
			}
			for _, want := range p.want {
				if !strings.Contains(rec.Body.String(), want) {
					t.Errorf("page lacks %q", want)
				}
			}
		})
	}
}

// signedIn attaches a member to r, as the page wrapper does for every
// page but the login page.
func signedIn(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), personKey{}, &auth.Person{ID: "p1", Username: "carol"}))
}

func TestRoutesRegisterAndResolve(t *testing.T) {
	a := renderingApp(t)
	mux := http.NewServeMux()
	a.register(mux) // Go's router panics here on conflicting patterns.
	for path, want := range map[string]string{
		"GET /events":                     "GET /events",
		"GET /storefront/runs/42":         "GET /{repo}/runs/{n}",
		"GET /storefront/runs/42/log":     "GET /{repo}/runs/{n}/log",
		"POST /storefront/runs/42/cancel": "POST /{repo}/runs/{n}/cancel",
		"POST /storefront/runs/42/again":  "POST /{repo}/runs/{n}/again",
		"GET /storefront":                 "GET /{repo}",
	} {
		method, target, _ := strings.Cut(path, " ")
		_, pattern := mux.Handler(httptest.NewRequest(method, target, nil))
		if pattern != want {
			t.Errorf("%s resolves to %q, want %q", path, pattern, want)
		}
	}
}

func TestFilesAtRefIsDecidedBeforeRouting(t *testing.T) {
	for target, want := range map[string]bool{
		"/storefront@main":                 true,
		"/storefront@main/runs/42":         true,
		"/storefront@release/1.2/settings": true,
		"/storefront@3f2a91c/info/refs":    true,
		"/storefront/runs/42":              false,
		"/storefront":                      false,
		"/events":                          false,
	} {
		if got := filesAtRef(httptest.NewRequest(http.MethodGet, target, nil)); got != want {
			t.Errorf("filesAtRef(GET %s) = %v, want %v", target, got, want)
		}
	}
	if filesAtRef(httptest.NewRequest(http.MethodPost, "/storefront@main/runs/42/cancel", nil)) {
		t.Error("a POST is never a file view")
	}
}

// TestShutdownEndsOpenEventStreams is Ctrl+C with a Gitman page open in
// a browser: its event stream never finishes by itself, and must not
// hold the server's graceful shutdown for the whole grace period.
func TestShutdownEndsOpenEventStreams(t *testing.T) {
	a, handler := eventStreamFixture(t)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	a.cfg = &config.Config{Retention: config.DefaultRetention(), Port: port}
	a.handler = handler
	a.listen = func(ctx context.Context, _ []string, _ func(string, string), _ func(error)) { <-ctx.Done() }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- a.Run(ctx) }()

	var resp *http.Response
	for deadline := time.Now().Add(30 * time.Second); ; {
		if resp, err = http.Get(fmt.Sprintf("http://127.0.0.1:%d/events", port)); err == nil {
			break
		}
		select {
		case err := <-stopped:
			t.Fatalf("the server ended before it answered: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server never started: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer resp.Body.Close()
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatalf("the stream did not open: %v", err)
	}

	start := time.Now()
	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("Run = %v; want a clean shutdown", err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("shutdown took %s with a stream open", took)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown waited on an open event stream")
	}
}

func TestEventStreamStopsAfterSessionRevocation(t *testing.T) {
	a, handler := eventStreamFixture(t)
	server := httptest.NewServer(handler)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/events?run=run-1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	person, err := a.people.GetByUsername(ctx, "carol")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.people.Disable(ctx, person.ID, ""); err != nil {
		t.Fatal(err)
	}
	a.hub.publish(notice{channel: ci.NotifyChannel, payload: "run-1"})
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("stream did not close after revocation: %v", err)
	}
	if strings.Contains(string(body), "event: change") {
		t.Fatalf("revoked stream sent data: %s", body)
	}
}

func TestEventStreamStopsAfterRepositoryAccessRevocation(t *testing.T) {
	a, handler := eventStreamFixture(t)
	server := httptest.NewServer(handler)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/events?run=run-1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	repo, err := a.repos.GetByName(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.repos.SetAccess(ctx, repo.ID, reposvc.VisibilityRestricted, reposvc.PushAdmins, nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	a.hub.publish(notice{channel: ci.NotifyChannel, payload: "run-1"})
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("stream did not close after access revocation: %v", err)
	}
	if strings.Contains(string(body), "event: change") {
		t.Fatalf("unauthorized stream sent data: %s", body)
	}
}

func TestLiveAdmissionLimitsAndRelease(t *testing.T) {
	h := newHub()
	var releases []func()
	for i := 0; i < livePerPerson; i++ {
		release, ok := h.admit("person")
		if !ok {
			t.Fatal("refused stream below person limit")
		}
		releases = append(releases, release)
	}
	if _, ok := h.admit("person"); ok {
		t.Fatal("exceeded person limit")
	}
	releases[0]()
	release, ok := h.admit("person")
	if !ok {
		t.Fatal("released stream retained its slot")
	}
	release()
	for _, release := range releases[1:] {
		release()
	}
	for i := 0; i < liveGlobal; i++ {
		release, ok := h.admit(fmt.Sprint(i))
		if !ok {
			t.Fatal("refused stream below global limit")
		}
		defer release()
	}
	if _, ok := h.admit("overflow"); ok {
		t.Fatal("exceeded global limit")
	}
}
