package web

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/auth"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
)

// tokenRoutes is every route an access token reaches. A route registered
// with tokenPage or tokenStream and missing here, or listed here and
// registered without them, fails TestTokenRoutesAreExactlyTheAllowlist.
var tokenRoutes = []string{
	"GET /{repo}",
	"GET /{repo}/runs",
	"POST /{repo}/runs",
	"GET /{repo}/runs/{n}",
	"GET /{repo}/runs/{n}/log",
	"POST /{repo}/runs/{n}/cancel",
	"POST /{repo}/runs/{n}/again",
	"GET /{repo}/deployments",
	"POST /{repo}/deployments/{id}/again",
	"GET /events",
}

func TestTokenRoutesAreExactlyTheAllowlist(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "routes.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Handle" {
			return true
		}
		wrap, ok := call.Args[1].(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := wrap.Fun.(*ast.SelectorExpr); !ok || (sel.Sel.Name != "tokenPage" && sel.Sel.Name != "tokenStream") {
			return true
		}
		pattern, _ := strconv.Unquote(call.Args[0].(*ast.BasicLit).Value)
		found = append(found, pattern)
		return true
	})
	want := slices.Clone(tokenRoutes)
	slices.Sort(found)
	slices.Sort(want)
	if !slices.Equal(found, want) {
		t.Fatalf("routes a token reaches = %q, want %q", found, want)
	}
}

// tokenClient is a terminal: it sends a username and an access token as
// HTTP Basic credentials, no cookies and no browser fetch metadata.
type tokenClient struct {
	t        *testing.T
	base     string
	username string
	token    string
	// elsewhere is set while requesting routes a token does not reach,
	// which answer exactly as they do a signed-out browser, cookies and all.
	elsewhere bool
}

func (f *matrixFixture) tokenFor(t *testing.T, username string, scope auth.Scope, repos ...*reposvc.Repo) *tokenClient {
	t.Helper()
	person := mustPerson(t, f.database, username)
	var ids []string
	for _, r := range repos {
		ids = append(ids, r.ID)
	}
	ttl := 24 * time.Hour
	plain, _, err := auth.NewService(f.database).CreateToken(context.Background(), person.ID, "deploy-bot", scope, &ttl, ids)
	if err != nil {
		t.Fatal(err)
	}
	return &tokenClient{t: t, base: f.admin.server.URL, username: username, token: plain}
}

// do sends a request asking for JSON unless headers say otherwise.
func (c *tokenClient) do(method, path string, form url.Values, headers map[string]string) (*http.Response, string) {
	c.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		c.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(c.username, c.token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if cookies := resp.Header.Values("Set-Cookie"); len(cookies) > 0 && !c.elsewhere {
		c.t.Errorf("%s %s with a token set cookies: %q", method, path, cookies)
	}
	if resp.Header.Get("WWW-Authenticate") != "" {
		c.t.Errorf("%s %s with a token challenged the client", method, path)
	}
	return resp, string(data)
}

func decode[T any](t *testing.T, resp *http.Response, body string, status int) T {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("status = %d, want %d\n%s", resp.StatusCode, status, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json\n%s", ct, body)
	}
	var v T
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode: %v\n%s", err, body)
	}
	return v
}

func expectProblem(t *testing.T, resp *http.Response, body string, status int, category string) Problem {
	t.Helper()
	p := decode[Problem](t, resp, body, status)
	if p.Category != category || p.Message == "" {
		t.Fatalf("problem = %+v, want category %q with a message", p, category)
	}
	return p
}

func TestTokenReachesEveryRunRoute(t *testing.T) {
	f := newMatrixFixture(t)
	c := f.tokenFor(t, "lead", auth.ScopeWrite)
	name := f.everyone.Name

	resp, body := c.do(http.MethodGet, "/"+name, nil, nil)
	repo := decode[Repository](t, resp, body, http.StatusOK)
	if repo.ID != f.everyone.ID || repo.Name != name || repo.DefaultBranch != "main" || len(repo.Refs) != 1 || !repo.Refs[0].CanRun || repo.Targets == nil {
		t.Fatalf("repository = %+v", repo)
	}
	if len(resp.Header.Values(VersionHeader)) == 0 {
		t.Error("response carries no Gitman-Version")
	}

	resp, body = c.do(http.MethodGet, "/"+name+"/runs", nil, nil)
	list := decode[RunList](t, resp, body, http.StatusOK)
	if len(list.Runs) != 1 || list.Runs[0].Number != 1 || list.Runs[0].Commit != f.commit || list.Next != "" {
		t.Fatalf("runs = %+v", list)
	}

	resp, body = c.do(http.MethodGet, "/"+name+"/runs?commit="+f.commit, nil, nil)
	if list = decode[RunList](t, resp, body, http.StatusOK); len(list.Runs) != 1 {
		t.Fatalf("runs of the commit = %+v", list)
	}
	resp, body = c.do(http.MethodGet, "/"+name+"/runs?commit="+strings.Repeat("0", 40), nil, nil)
	if list = decode[RunList](t, resp, body, http.StatusOK); len(list.Runs) != 0 {
		t.Fatalf("runs of another commit = %+v", list)
	}

	resp, body = c.do(http.MethodGet, "/"+name+"/runs/1", nil, nil)
	run := decode[Run](t, resp, body, http.StatusOK)
	if run.ID == "" || run.Status != "queued" || run.URL != "http://gitman.test/"+name+"/runs/1" || run.Steps == nil {
		t.Fatalf("run = %+v", run)
	}
	if _, err := f.database.Pool.Exec(context.Background(),
		`INSERT INTO steps (id, run_id, index, name, status) VALUES ('everyone-step0', $1, 0, 'build', 'running')`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.database.Pool.Exec(context.Background(),
		`INSERT INTO step_logs (repo_id, step_id, sequence, content, byte_len, line_count) VALUES ($1, 'everyone-step0', 0, $2, 10, 1)`, f.everyone.ID, "compiling\n"); err != nil {
		t.Fatal(err)
	}
	resp, body = c.do(http.MethodGet, "/"+name+"/runs/1", nil, nil)
	run = decode[Run](t, resp, body, http.StatusOK)
	if len(run.Steps) != 1 || run.Steps[0].Name != "build" || run.Steps[0].LogURL != run.URL+"/log?step=0" {
		t.Fatalf("steps = %+v", run.Steps)
	}
	resp, body = c.do(http.MethodGet, "/"+name+"/runs/1/log?step=0", nil, map[string]string{"Accept": "text/plain, application/json"})
	if resp.StatusCode != http.StatusOK || body != "compiling\n" {
		t.Fatalf("log: %d %q", resp.StatusCode, body)
	}

	resp, body = c.do(http.MethodPost, "/"+name+"/runs/1/cancel", url.Values{}, nil)
	if run = decode[Run](t, resp, body, http.StatusOK); run.Status != "cancelled" || run.Reason != "Cancelled by lead, token deploy-bot." {
		t.Fatalf("cancelled run = %+v", run)
	}
	resp, body = c.do(http.MethodPost, "/"+name+"/runs/1/again", url.Values{}, nil)
	again := decode[Run](t, resp, body, http.StatusCreated)
	if again.Number != 2 || again.Commit != f.commit || resp.Header.Get("Location") != again.URL {
		t.Fatalf("again = %+v, Location %q", again, resp.Header.Get("Location"))
	}
	resp, body = c.do(http.MethodPost, "/"+name+"/runs", url.Values{"ref": {"refs/heads/main"}}, nil)
	if started := decode[Run](t, resp, body, http.StatusCreated); started.Number != 3 || started.Trigger != "manual" || started.StartedBy != "lead" || started.Token != "deploy-bot" {
		t.Fatalf("started = %+v", started)
	}
	// The pages name the token beside the person who started the run with it.
	resp, body = f.admin.do(http.MethodGet, "/"+name+"/runs/3", nil, nil)
	expect(t, resp, body, http.StatusOK, `<span class="person">lead</span>, token deploy-bot`)
	resp, body = f.admin.do(http.MethodGet, "/"+name+"/runs", nil, nil)
	expect(t, resp, body, http.StatusOK, `<span class="person">lead</span><span class="muted">, token deploy-bot</span>`)
	c.do(http.MethodPost, "/"+name+"/runs/3/cancel", url.Values{}, nil)
	for _, feed := range []string{"/", "/" + name} {
		resp, body = f.admin.do(http.MethodGet, feed, nil, nil)
		expect(t, resp, body, http.StatusOK, `muted">· <span class="person">lead</span>, token deploy-bot</span>`)
	}

	stream := c.open(t, "/events?repo="+repo.ID)
	if !strings.HasPrefix(stream, "retry: ") {
		t.Fatalf("event stream began %q", stream)
	}
}

// open reads the start of an event stream and closes it.
func (c *tokenClient) open(t *testing.T, path string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	req.SetBasicAuth(c.username, c.token)
	req.Header.Set("Accept", "text/event-stream, application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return strconv.Itoa(resp.StatusCode) + " " + string(data)
	}
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	return string(buf[:n])
}

func TestReadTokenCannotChangeRuns(t *testing.T) {
	f := newMatrixFixture(t)
	c := f.tokenFor(t, "lead", auth.ScopeRead)
	name := f.everyone.Name
	if resp, body := c.do(http.MethodGet, "/"+name+"/runs/1", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("read token reading a run: %d\n%s", resp.StatusCode, body)
	}
	for _, path := range []string{"/" + name + "/runs", "/" + name + "/runs/1/again", "/" + name + "/runs/1/cancel", "/" + name + "/deployments/any/again"} {
		resp, body := c.do(http.MethodPost, path, url.Values{"ref": {"refs/heads/main"}}, nil)
		if p := expectProblem(t, resp, body, http.StatusForbidden, "forbidden"); !strings.Contains(p.Message, "can only read") {
			t.Errorf("POST %s: %q", path, p.Message)
		}
	}
	resp, body := c.do(http.MethodGet, "/"+name+"/runs", nil, nil)
	if list := decode[RunList](t, resp, body, http.StatusOK); len(list.Runs) != 1 || list.Runs[0].Status != "queued" {
		t.Fatalf("a refused request changed the runs: %+v", list)
	}
}

func TestTokenForAnotherRepositoryFindsNothing(t *testing.T) {
	f := newMatrixFixture(t)
	// The admin can read both repositories; the token reaches only one.
	c := f.tokenFor(t, "lead", auth.ScopeWrite, f.everyone)
	if resp, body := c.do(http.MethodGet, "/"+f.everyone.Name+"/runs/1", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("the token's own repository: %d\n%s", resp.StatusCode, body)
	}
	other := f.restricted.Name
	for _, path := range []string{"/%s", "/%s/runs", "/%s/runs/1", "/%s/runs/1/log?step=0", "/%s/deployments"} {
		resp, body := c.do(http.MethodGet, strings.Replace(path, "%s", other, 1), nil, nil)
		got := expectProblem(t, resp, body, http.StatusNotFound, "not_found")
		resp, body = c.do(http.MethodGet, strings.Replace(path, "%s", "no-such-repo", 1), nil, nil)
		missing := expectProblem(t, resp, body, http.StatusNotFound, "not_found")
		if strings.ReplaceAll(got.Message, other, "X") != strings.ReplaceAll(missing.Message, "no-such-repo", "X") {
			t.Errorf("%s: %q differs from a missing repository's %q", path, got.Message, missing.Message)
		}
	}
	resp, body := c.do(http.MethodPost, "/"+other+"/runs/1/cancel", url.Values{}, nil)
	expectProblem(t, resp, body, http.StatusNotFound, "not_found")

	var runID string
	if err := f.database.Pool.QueryRow(context.Background(), `SELECT id FROM runs WHERE repo_id = $1`, f.restricted.ID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/events?repo=" + f.restricted.ID, "/events?run=" + runID} {
		if got := c.open(t, path); !strings.HasPrefix(got, "404 ") {
			t.Errorf("%s with a token for another repository: %q", path, got)
		}
	}
}

func TestTokenIsIgnoredOutsideTheRunRoutes(t *testing.T) {
	f := newMatrixFixture(t)
	c := f.tokenFor(t, "lead", auth.ScopeWrite)
	c.elsewhere = true
	name := f.everyone.Name
	same := map[string]string{"Sec-Fetch-Site": "same-origin"}
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/"},
		{http.MethodGet, "/me"},
		{http.MethodPost, "/me/tokens"},
		{http.MethodGet, "/" + name + "/settings"},
		{http.MethodPost, "/" + name + "/settings/secrets"},
		{http.MethodGet, "/" + name + "/commits"},
		{http.MethodGet, "/" + name + "@main/README.md"},
		{http.MethodGet, "/people"},
		{http.MethodGet, "/variables"},
	} {
		var form url.Values
		if route.method == http.MethodPost {
			form = url.Values{"name": {"x"}, "key": {"X"}, "value": {"y"}}
		}
		resp, body := c.do(route.method, route.path, form, same)
		if resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(resp.Header.Get("Location"), "/login") {
			t.Errorf("%s %s with only a token: %d %q, want the sign-in redirect\n%s", route.method, route.path, resp.StatusCode, resp.Header.Get("Location"), body)
		}
	}
	tokens, err := auth.NewService(f.database).ListTokens(context.Background(), mustPerson(t, f.database, "lead").ID)
	if err != nil || len(tokens) != 1 {
		t.Fatalf("tokens after the refused requests = %d, %v", len(tokens), err)
	}
}

func TestTokenNeverUsesTheSessionCookie(t *testing.T) {
	f := newMatrixFixture(t)
	// The outsider's browser is signed in; its cookies go with a token of
	// the admin's. The token decides, in both directions.
	adminToken := f.tokenFor(t, "lead", auth.ScopeWrite)
	path := "/" + f.restricted.Name + "/runs/1"
	headers := map[string]string{
		"Authorization": basic("lead", adminToken.token),
		"Accept":        "application/json",
	}
	if resp, body := f.outsider.do(http.MethodGet, path, nil, headers); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin token beside the outsider's cookie: %d\n%s", resp.StatusCode, body)
	}
	headers["Authorization"] = basic("lead", "not-a-token")
	resp, body := f.admin.do(http.MethodGet, path, nil, headers)
	expectProblem(t, resp, body, http.StatusUnauthorized, "unauthenticated")
}

func basic(username, secret string) string {
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	r.SetBasicAuth(username, secret)
	return r.Header.Get("Authorization")
}

func TestUnusableTokensAreUnauthenticated(t *testing.T) {
	f := newMatrixFixture(t)
	path := "/" + f.everyone.Name + "/runs/1"
	people := auth.NewService(f.database)
	lead := mustPerson(t, f.database, "lead")

	expired := f.tokenFor(t, "lead", auth.ScopeWrite)
	if _, err := f.database.Pool.Exec(context.Background(), `UPDATE tokens SET expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	resp, body := expired.do(http.MethodGet, path, nil, nil)
	expectProblem(t, resp, body, http.StatusUnauthorized, "unauthenticated")

	revoked := f.tokenFor(t, "lead", auth.ScopeWrite)
	tokens, err := people.ListTokens(context.Background(), lead.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range tokens {
		if _, err := people.RevokeToken(context.Background(), lead.ID, tok.ID); err != nil {
			t.Fatal(err)
		}
	}
	resp, body = revoked.do(http.MethodGet, path, nil, nil)
	expectProblem(t, resp, body, http.StatusUnauthorized, "unauthenticated")

	wrongName := f.tokenFor(t, "lead", auth.ScopeWrite)
	wrongName.username = "reader"
	resp, body = wrongName.do(http.MethodGet, path, nil, nil)
	expectProblem(t, resp, body, http.StatusUnauthorized, "unauthenticated")

	// A browser asking for the page gets the error page, still without a
	// challenge that would open a password dialog.
	resp, body = revoked.do(http.MethodGet, path, nil, map[string]string{"Accept": "text/html"})
	expect(t, resp, body, http.StatusUnauthorized, "<!doctype html>")

	// Without credentials, a JSON request is told to sign in, not sent to
	// the sign-in page.
	anonymous := &tokenClient{t: t, base: f.admin.server.URL}
	req, _ := http.NewRequest(http.MethodGet, anonymous.base+path, nil)
	req.Header.Set("Accept", "application/json")
	plain, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(plain.Body)
	_ = plain.Body.Close()
	expectProblem(t, plain, string(data), http.StatusUnauthorized, "unauthenticated")
}

func TestCrossSitePostWithATokenIsRefused(t *testing.T) {
	f := newMatrixFixture(t)
	c := f.tokenFor(t, "lead", auth.ScopeWrite)
	path := "/" + f.everyone.Name + "/runs/1/cancel"
	for _, headers := range []map[string]string{
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Site": "same-site"},
		{"Origin": "https://evil.example"},
	} {
		resp, body := c.do(http.MethodPost, path, url.Values{}, headers)
		expectProblem(t, resp, body, http.StatusForbidden, "forbidden")
	}
	resp, body := c.do(http.MethodGet, "/"+f.everyone.Name+"/runs/1", nil, nil)
	if run := decode[Run](t, resp, body, http.StatusOK); run.Status != "queued" {
		t.Fatalf("a refused cancel changed the run: %+v", run)
	}
}

func TestTokenAnswersTheSamePageAsASession(t *testing.T) {
	f := newMatrixFixture(t)
	c := f.tokenFor(t, "lead", auth.ScopeWrite)
	// The first page shows the browser's pending sign-in notice; a token
	// request never has one.
	f.admin.do(http.MethodGet, "/", nil, nil)
	for _, path := range []string{"/" + f.everyone.Name, "/" + f.everyone.Name + "/runs", "/" + f.everyone.Name + "/runs/1"} {
		_, session := f.admin.do(http.MethodGet, path, nil, nil)
		resp, tokenPage := c.do(http.MethodGet, path, nil, map[string]string{"Accept": "text/html"})
		if resp.StatusCode != http.StatusOK || tokenPage != session {
			t.Errorf("%s: the token's page differs from the session's", path)
			diffLines(t, session, tokenPage)
		}
	}
	// A JSON request on any other page still gets the page.
	resp, body := f.admin.do(http.MethodGet, "/"+f.everyone.Name+"/commits", nil, map[string]string{"Accept": "application/json"})
	expect(t, resp, body, http.StatusOK, "<!doctype html>")
}

func TestJSONErrorsCarryTheirStatus(t *testing.T) {
	f := newMatrixFixture(t)
	c := f.tokenFor(t, "lead", auth.ScopeWrite)
	name := f.everyone.Name
	resp, body := c.do(http.MethodGet, "/"+name+"/runs/99", nil, nil)
	expectProblem(t, resp, body, http.StatusNotFound, "not_found")
	resp, body = c.do(http.MethodGet, "/"+name+"/runs?commit=abc", nil, nil)
	expectProblem(t, resp, body, http.StatusUnprocessableEntity, "invalid")
	resp, body = c.do(http.MethodPost, "/"+name+"/runs", url.Values{"ref": {"refs/heads/no-such-branch"}}, nil)
	expectProblem(t, resp, body, http.StatusNotFound, "not_found")
	resp, body = c.do(http.MethodPost, "/"+name+"/runs/1/cancel", url.Values{}, nil)
	decode[Run](t, resp, body, http.StatusOK)
	resp, body = c.do(http.MethodPost, "/"+name+"/runs/1/cancel", url.Values{}, nil)
	expectProblem(t, resp, body, http.StatusConflict, "conflict")
}

func diffLines(t *testing.T, a, b string) {
	t.Helper()
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(al) && i < len(bl); i++ {
		if al[i] != bl[i] {
			t.Logf("line %d:\n session: %s\n token:   %s", i, al[i], bl[i])
			return
		}
	}
	t.Logf("lengths %d and %d", len(al), len(bl))
}
