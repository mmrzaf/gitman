package web

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/activity"
	"github.com/mmrzaf/gitman/internal/apperr"
	"github.com/mmrzaf/gitman/internal/auth"
	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/config"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
)

func TestActorLabelDistinguishesAutomationFromTheCLI(t *testing.T) {
	cases := []struct{ action, actor, detail, want string }{
		{activity.ImageCachePruned, "darius", "on host: cache policy", "darius"},
		{activity.ImageCachePruned, "", "automation on host (fake): cache policy", "Gitman automation"},
		{activity.ImageCachePruned, "", "on host: cache policy", "the command line"},
		{activity.WorkerReleased, "", "host (w1), 2 run(s)", "the command line"},
		{activity.PersonAdded, "", "sara", "the command line"},
	}
	for _, c := range cases {
		if got := actorLabel(c.action, c.actor, c.detail); got != c.want {
			t.Errorf("actorLabel(%q, %q, %q) = %q, want %q", c.action, c.actor, c.detail, got, c.want)
		}
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"":                      "/",
		"/":                     "/",
		"/waiotech/runs?x=1":    "/waiotech/runs?x=1",
		"//evil.example":        "/",
		"/\\evil.example":       "/",
		"https://evil.example/": "/",
		"javascript:alert(1)":   "/",
		"/login?next=/login":    "/",
		"relative/path":         "/",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSameOrigin(t *testing.T) {
	a := &App{origin: "https://git.example.com"}
	cases := []struct {
		name    string
		method  string
		headers map[string]string
		want    bool
		token   bool
	}{
		{"safe method", http.MethodGet, map[string]string{"Sec-Fetch-Site": "cross-site"}, true, false},
		{"same-origin fetch", http.MethodPost, map[string]string{"Sec-Fetch-Site": "same-origin"}, true, false},
		{"user-typed", http.MethodPost, map[string]string{"Sec-Fetch-Site": "none"}, true, false},
		{"cross-site fetch", http.MethodPost, map[string]string{"Sec-Fetch-Site": "cross-site"}, false, false},
		{"same-site but other host", http.MethodPost, map[string]string{"Sec-Fetch-Site": "same-site"}, false, false},
		{"matching origin", http.MethodPost, map[string]string{"Origin": "https://git.example.com"}, true, false},
		{"host case differs", http.MethodPost, map[string]string{"Origin": "https://GIT.Example.COM"}, true, false},
		{"default https port", http.MethodPost, map[string]string{"Origin": "https://git.example.com:443"}, true, false},
		{"other origin", http.MethodPost, map[string]string{"Origin": "https://evil.example"}, false, false},
		{"scheme differs", http.MethodPost, map[string]string{"Origin": "http://git.example.com"}, false, false},
		{"other port", http.MethodPost, map[string]string{"Origin": "https://git.example.com:8443"}, false, false},
		{"origin with credentials", http.MethodPost, map[string]string{"Origin": "https://user@git.example.com"}, false, false},
		{"no browser headers", http.MethodPost, nil, false, false},
		{"conflicting headers", http.MethodPost, map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://evil.example"}, false, false},
		{"null origin", http.MethodPost, map[string]string{"Origin": "null"}, false, false},
		{"origin with a path", http.MethodPost, map[string]string{"Origin": "https://git.example.com/other"}, false, false},
		{"origin with a query", http.MethodPost, map[string]string{"Origin": "https://git.example.com?x=1"}, false, false},
		// A terminal with an access token sends no browser signals; a
		// browser replaying cached Basic credentials still does, and is
		// held to them.
		{"token without browser headers", http.MethodPost, nil, true, true},
		{"token from a cross-site page", http.MethodPost, map[string]string{"Sec-Fetch-Site": "cross-site"}, false, true},
		{"token from a same-site page", http.MethodPost, map[string]string{"Sec-Fetch-Site": "same-site"}, false, true},
		{"token from another origin", http.MethodPost, map[string]string{"Origin": "https://evil.example"}, false, true},
		{"token with a null origin", http.MethodPost, map[string]string{"Origin": "null"}, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(c.method, "/logout", nil)
			for k, v := range c.headers {
				r.Header.Set(k, v)
			}
			if got := a.sameOrigin(r, c.token); got != c.want {
				t.Errorf("sameOrigin = %v, want %v", got, c.want)
			}
		})
	}
}

func TestLoginLimiter(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := newLoginLimiter(func() time.Time { return now })
	for i := 0; i < loginUsernameLimit; i++ {
		if attempt, _ := l.allow("Darius ", "1.1.1.1"); attempt == nil {
			t.Fatalf("attempt %d refused too early", i+1)
		}
	}
	attempt, wait := l.allow("darius", "1.1.1.1")
	if attempt != nil || wait != loginWindow {
		t.Fatalf("after %d failures: allow=%v wait=%v", loginUsernameLimit, attempt != nil, wait)
	}
	if attempt, _ := l.allow("darius", "2.2.2.2"); attempt == nil {
		t.Error("another address should not be limited by these failures")
	}
	if attempt, _ := l.allow("sara", "1.1.1.1"); attempt == nil {
		t.Error("another username from the same address is below the address limit")
	}
	now = now.Add(loginWindow)
	if attempt, _ := l.allow("darius", "1.1.1.1"); attempt == nil {
		t.Error("expected the window to reset")
	}
}

func TestLoginLimiterAddressAndUsernameLimits(t *testing.T) {
	now := time.Now()
	l := newLoginLimiter(func() time.Time { return now })
	for i := 0; i < loginAddressLimit; i++ {
		if attempt, _ := l.allow("user"+strings.Repeat("x", i), "9.9.9.9"); attempt == nil {
			t.Fatalf("address attempt %d refused too early", i+1)
		}
	}
	if attempt, _ := l.allow("fresh", "9.9.9.9"); attempt != nil {
		t.Error("expected the address limit to apply across usernames")
	}

	// One username is limited across addresses too, but not by another
	// address's per-username budget.
	for i := 0; i < loginGlobalLimit; i++ {
		if attempt, _ := l.allow("shared", "198.51.100."+strconv.Itoa(i+1)); attempt == nil {
			t.Fatalf("global attempt %d refused too early", i+1)
		}
	}
	if attempt, _ := l.allow("shared", "203.0.113.9"); attempt != nil {
		t.Error("expected the global username limit to apply across addresses")
	}
}

func TestLoginLimiterIPv6UsesSlash64(t *testing.T) {
	now := time.Now()
	l := newLoginLimiter(func() time.Time { return now })
	for i := 0; i < loginUsernameLimit; i++ {
		addr := fmt.Sprintf("2001:db8:1:2::%x", i+1)
		if attempt, _ := l.allow("darius", addr); attempt == nil {
			t.Fatalf("attempt %d refused too early", i+1)
		}
	}
	if attempt, _ := l.allow("darius", "2001:db8:1:2::ffff"); attempt != nil {
		t.Error("rotating inside the same /64 reset the username budget")
	}
	if attempt, _ := l.allow("darius", "2001:db8:1:3::1"); attempt == nil {
		t.Error("a different /64 should not be limited by the first")
	}
}

func TestLoginLimiterSuccessRefundsAndBound(t *testing.T) {
	now := time.Now()
	l := newLoginLimiter(func() time.Time { return now })
	for i := 0; i < loginAddressLimit; i++ {
		attempt, _ := l.allow("user"+strconv.Itoa(i), "9.9.9.9")
		if attempt == nil {
			t.Fatalf("address attempt %d refused too early", i+1)
		}
		if i == 0 {
			attempt.success()
		}
	}
	if attempt, _ := l.allow("fresh", "9.9.9.9"); attempt == nil {
		t.Error("a success did not refund its address attempt")
	}
	for i := 0; i < loginLimiterKeys; i++ {
		l.allow("u"+strings.Repeat("y", i%50)+string(rune('a'+i%26)), "10.0.0.1")
	}
	if len(l.entries) > loginLimiterKeys {
		t.Errorf("limiter holds %d entries, above its bound", len(l.entries))
	}
}

func TestAgo(t *testing.T) {
	now := time.Now()
	cases := map[time.Duration]string{
		10 * time.Second: "just now",
		5 * time.Minute:  "5 min ago",
		3 * time.Hour:    "3 h ago",
		49 * time.Hour:   "2 d ago",
	}
	for d, want := range cases {
		if got := ago(now.Add(-d)); got != want {
			t.Errorf("ago(-%v) = %q, want %q", d, got, want)
		}
	}
	old := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	if got := ago(old); got != "2025-03-04" {
		t.Errorf("ago(old) = %q", got)
	}
	// A time still to come, such as a token's expiry, is not "just now".
	if got := ago(now.Add(3*24*time.Hour + time.Hour)); got != "in 3 d" {
		t.Errorf("ago(in 3 days) = %q, want \"in 3 d\"", got)
	}
}

func TestNewFieldNeverEchoesPasswords(t *testing.T) {
	f := newForm(url.Values{"username": {"darius"}, "password": {"secret"}})
	f.Fail("password", "Wrong.")
	if got := newField(f, "username", "Username", "text", "required", "autocomplete:username"); got.Value != "darius" || !got.Required || got.Autocomplete != "username" {
		t.Errorf("username field = %+v", got)
	}
	if got := newField(f, "password", "Password", "password"); got.Value != "" || got.Error != "Wrong." {
		t.Errorf("password field = %+v", got)
	}
}

func TestAssetsAreFingerprinted(t *testing.T) {
	a, err := loadAssets()
	if err != nil {
		t.Fatal(err)
	}
	u, err := a.url("css/gitman.css")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u, "/assets/static/gitman.") || !strings.HasSuffix(u, ".css") || strings.Count(u, "/") != 3 {
		t.Errorf("url = %q, want a fingerprinted name", u)
	}
	if _, err := a.url("css/missing.css"); err == nil {
		t.Error("expected an unknown asset to be an error")
	}
}

func TestRawContentNeverRunsAsAPage(t *testing.T) {
	h := http.Header{}
	setRawHeaders(h, "text/plain; charset=utf-8", `we"ird;name.txt`)
	if got := h.Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
		t.Errorf("raw responses must be sandboxed, got CSP %q", got)
	}
	if h.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("raw responses must forbid content sniffing")
	}
	if _, params, err := mime.ParseMediaType(h.Get("Content-Disposition")); err != nil || params["filename"] != `we"ird;name.txt` {
		t.Errorf("Content-Disposition %q does not round-trip the filename: %v", h.Get("Content-Disposition"), err)
	}
	h = http.Header{}
	setRawHeaders(h, "application/octet-stream", "tool.bin")
	if !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") {
		t.Errorf("a binary is not downloaded: %q", h.Get("Content-Disposition"))
	}
}

// TestSlowRequestBodiesAreCutOff sends a sign-in whose body never
// arrives in full, as a client holding connections open would: the page
// deadline must end the request instead of waiting forever.
func TestSlowRequestBodiesAreCutOff(t *testing.T) {
	app, err := New(&config.Config{Retention: config.DefaultRetention(), PublicURL: "http://gitman.test", Port: 8080}, Services{},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	app.pageReadTimeout = 200 * time.Millisecond
	server := httptest.NewServer(app.handler)
	defer server.Close()

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "POST /login HTTP/1.1\r\nHost: gitman.test\r\nSec-Fetch-Site: same-origin\r\nContent-Type: application/x-www-form-urlencoded\r\n"+
		"Content-Length: 1000\r\n\r\nusername=a")
	start := time.Now()
	_ = conn.SetReadDeadline(start.Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no response to a stalled request body: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity || time.Since(start) > 3*time.Second {
		t.Fatalf("stalled body answered %d after %s", resp.StatusCode, time.Since(start))
	}
}

// TestPartialsRead renders shared pieces of pages as a person reads them:
// the timeline's wording, a diff whose patch was left out, and Home's
// runs in progress beside their repository.
func TestPartialsRead(t *testing.T) {
	assets, err := loadAssets()
	if err != nil {
		t.Fatal(err)
	}
	views, err := loadViews(assets)
	if err != nil {
		t.Fatal(err)
	}
	render := func(name string, data any) string {
		t.Helper()
		var buf strings.Builder
		if err := views.pages["home"].ExecuteTemplate(&buf, name, data); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}

	out := render("feed", map[string]any{"ShowRepo": false, "Entries": []activity.Entry{
		{Kind: activity.KindPush, RepoName: "w", Actor: "darius", UpdateCount: 3, At: time.Now()},
	}})
	if !strings.Contains(out, "3 refs pushed by <span") {
		t.Errorf("a push of several refs reads:\n%s", out)
	}

	out = render("diff", map[string]any{"Diff": &git.Diff{Files: []git.DiffFile{
		{Status: git.StatusModified, OldPath: "a", NewPath: "a", Additions: 5, PatchTruncated: true},
	}}})
	if !strings.Contains(out, "the diff reached its size limit") || strings.Contains(out, "No line changes") {
		t.Errorf("a file whose patch was left out reads:\n%s", out)
	}

	out = render("content", pageData{Person: &auth.Person{Username: "darius"}, Data: homePage{
		CreateForm: newForm(nil),
		Repos:      []homeRepo{{Name: "w", Running: []ci.Summary{{RepoName: "w", Number: 7, RefKind: git.KindBranch, RefName: "develop", Status: ci.StatusQueued, QueuedAt: time.Now()}}}},
	}})
	if !strings.Contains(out, `href="/w/runs/7"`) || !strings.Contains(out, "queued") {
		t.Errorf("a run in progress reads:\n%s", out)
	}
	if strings.Contains(out, "Running now") {
		t.Errorf("Home still has a Running now panel:\n%s", out)
	}
}

// TestRenderErrorMapsPoolExhaustionToServiceUnavailable is a database
// call refused for want of a free connection: it reaches the person as
// 503 with a Retry-After header, distinct from an ordinary 500.
func TestRenderErrorMapsPoolExhaustionToServiceUnavailable(t *testing.T) {
	a := renderingApp(t)
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantRetry  bool
	}{
		{"pool exhausted", fmt.Errorf("list repos: %w", postgres.ErrUnavailable), http.StatusServiceUnavailable, true},
		{"kind unavailable directly", apperr.New(apperr.KindUnavailable, "try again"), http.StatusServiceUnavailable, true},
		{"not found stays not found", postgres.ErrNotFound, http.StatusNotFound, false},
		{"a plain error stays internal", errors.New("boom"), http.StatusInternalServerError, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			a.renderError(w, r, c.err)
			if w.Code != c.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, c.wantStatus)
			}
			if got := w.Header().Get("Retry-After"); c.wantRetry && got == "" {
				t.Error("expected a Retry-After header")
			} else if !c.wantRetry && got != "" {
				t.Errorf("unexpected Retry-After header: %q", got)
			}
		})
	}
}

// TestRefURLEscapesNamesThatEndAPath is a branch or file whose name holds
// "#" or "?": a link to it must reach it, not stop where a fragment or a
// query would begin.
func TestRefURLEscapesNamesThatEndAPath(t *testing.T) {
	cases := map[[3]string]string{
		{"w", "feat#1", ""}:                "/w@feat%231",
		{"w", "main", "docs/a#b.txt"}:      "/w@main/docs/a%23b.txt",
		{"w", "release/1.2", "q?x.txt"}:    "/w@release/1.2/q%3Fx.txt",
		{"w", "main", "space in name.txt"}: "/w@main/space%20in%20name.txt",
	}
	for in, want := range cases {
		if got := refURL(in[0], in[1], in[2]); got != want {
			t.Errorf("refURL%q = %q, want %q", in, got, want)
		}
	}
}

func TestRawStreamingTypesAndBytes(t *testing.T) {
	for _, test := range []struct{ name, data, kind string }{
		{"html", "<html><script>alert(1)</script></html>", "text/plain; charset=utf-8"},
		{"text", strings.Repeat("hello\n", 1000), "text/plain; charset=utf-8"},
		{"png", "\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 600), "image/png"},
		{"binary", "\x00\x01\x02", "application/octet-stream"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			writer := &rawWriter{dst: response, header: response.Header(), filename: test.name}
			// Small writes cross the sniffing boundary independently of stream blocks.
			for data := test.data; len(data) > 0; {
				n := min(13, len(data))
				if _, err := writer.Write([]byte(data[:n])); err != nil {
					t.Fatal(err)
				}
				data = data[n:]
			}
			if err := writer.flush(); err != nil {
				t.Fatal(err)
			}
			if response.Body.String() != test.data {
				t.Fatal("stream changed file bytes")
			}
			if got := response.Header().Get("Content-Type"); got != test.kind {
				t.Fatalf("type=%s want %s", got, test.kind)
			}
			if got := response.Header().Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
				t.Fatalf("CSP=%s", got)
			}
		})
	}
}
