package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/web"
)

// quickPauses keeps the repeated reads of a test from waiting for real.
func quickPauses(t *testing.T) {
	t.Helper()
	before := readPauses
	readPauses = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { readPauses = before })
}

// flaky answers the first n requests as the given handler does, then as
// Gitman, and counts them all.
func flaky(t *testing.T, n int32, away http.HandlerFunc) (*server, *atomic.Int32) {
	t.Helper()
	var asked atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked.Add(1) <= n {
			away(w, r)
			return
		}
		w.Header().Set(web.VersionHeader, version)
		_ = json.NewEncoder(w).Encode(web.Repository{Name: "example-app"})
	}))
	t.Cleanup(ts.Close)
	return &server{base: ts.URL, repo: "example-app", client: ts.Client(), stream: ts.Client()}, &asked
}

func badGateway(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }

// hangUp closes the connection without an answer.
func hangUp(w http.ResponseWriter, _ *http.Request) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

func TestReadsSurviveAServerThatIsBrieflyAway(t *testing.T) {
	quickPauses(t)
	for name, away := range map[string]http.HandlerFunc{"bad gateway": badGateway, "dropped connection": hangUp} {
		s, asked := flaky(t, 2, away)
		var repo web.Repository
		if err := s.get(context.Background(), "/example-app", &repo); err != nil || repo.Name != "example-app" {
			t.Errorf("%s: %v, %+v after %d requests", name, err, repo, asked.Load())
		}
	}

	s, asked := flaky(t, 100, badGateway)
	err := s.get(context.Background(), "/example-app", &web.Repository{})
	if err == nil || !strings.Contains(err.Error(), "cannot reach "+s.base+": it answered 502") || asked.Load() != 4 {
		t.Errorf("after %d requests: %v", asked.Load(), err)
	}

	// Gitman saying it is busy is asked again, and quoted in the end.
	s, asked = flaky(t, 100, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(web.VersionHeader, version)
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(web.Problem{Category: "unavailable", Message: "Gitman is busy."})
	})
	if err := s.get(context.Background(), "/example-app", &web.Repository{}); err == nil || err.Error() != "Gitman is busy." || asked.Load() != 4 {
		t.Errorf("a busy Gitman: %v after %d requests", err, asked.Load())
	}

	// An answer is an answer: a refusal is not asked again.
	s, asked = flaky(t, 100, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	if err := s.get(context.Background(), "/example-app", &web.Repository{}); err == nil || asked.Load() != 1 {
		t.Errorf("a refusal: %v after %d requests", err, asked.Load())
	}
}

func TestStartingARunIsNeverRepeated(t *testing.T) {
	quickPauses(t)
	s, asked := flaky(t, 100, hangUp)
	err := s.post(context.Background(), "/example-app/runs", url.Values{}, &web.Run{})
	if err == nil || !strings.Contains(err.Error(), "the server may have done it") {
		t.Errorf("an unanswered request: %v", err)
	}
	if asked.Load() != 1 {
		t.Errorf("asked %d times", asked.Load())
	}

	// Nothing was listening, so nothing can have been done.
	s.base = "http://" + closedAddress(t)
	err = s.post(context.Background(), "/example-app/runs", url.Values{}, &web.Run{})
	if err == nil || !strings.Contains(err.Error(), "cannot reach") || strings.Contains(err.Error(), "may have") {
		t.Errorf("a refused connection: %v", err)
	}
}

// closedAddress is an address nothing listens on.
func closedAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

func TestAServerThatIsAwayIsNotCalledSomethingElse(t *testing.T) {
	quickPauses(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	term := newTerminal()
	term.dir = t.TempDir()
	for _, args := range [][]string{{"init", "--quiet"}, {"remote", "add", "origin", "http://" + closedAddress(t) + "/example-app.git"}} {
		if _, err := term.git(context.Background(), "", nil, args...); err != nil {
			t.Fatal(err)
		}
	}
	_, err := term.connect(context.Background(), "")
	if err == nil || !strings.HasPrefix(err.Error(), "cannot reach origin (http://127.0.0.1:") || strings.Contains(err.Error(), "does not answer as") {
		t.Fatalf("connect = %v", err)
	}
}

func TestAProbeWaitsOutARestart(t *testing.T) {
	quickPauses(t)
	s, asked := flaky(t, 2, badGateway)
	u, err := url.Parse(s.base + "/example-app.git")
	if err != nil {
		t.Fatal(err)
	}
	found := probeAll(context.Background(), []*candidate{{name: "origin", url: u, base: s.base, repo: "example-app"}})
	if len(found) != 1 || asked.Load() != 3 {
		t.Fatalf("found %d servers after %d probes", len(found), asked.Load())
	}
}
