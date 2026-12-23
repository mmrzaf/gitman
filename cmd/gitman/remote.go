package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mmrzaf/gitman/internal/web"
)

// The run verbs talk to the Gitman server a checkout pushes to, through
// the same pages a browser opens: they ask for JSON and sign in with the
// access token Git already stores for that remote.

// Exit codes of the run verbs.
const (
	exitPassed      = 0
	exitFailed      = 1
	exitCancelled   = 2
	exitNoAnswer    = 3
	exitInterrupted = 130
)

// exitError ends the process with code, after printing err when there is
// one. A command that has already told the person what went wrong returns
// one without err.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err == nil {
		return "exit status " + strconv.Itoa(e.code)
	}
	return e.err.Error()
}

func (e *exitError) Unwrap() error { return e.err }

// noAnswer is the error of everything that leaves a question unanswered:
// no server, no credential, not allowed, nothing found, or bad usage.
func noAnswer(format string, args ...any) error {
	return &exitError{code: exitNoAnswer, err: fmt.Errorf(format, args...)}
}

// terminal is where a run verb runs: the checkout Git is asked about, and
// the streams results and diagnostics go to.
type terminal struct {
	dir    string
	out    io.Writer
	errOut io.Writer
}

func newTerminal() *terminal { return &terminal{out: os.Stdout, errOut: os.Stderr} }

// git runs a Git command in the checkout and returns its trimmed output.
// stdin, when not empty, is all Git reads; its standard input is then
// closed, so Git can never wait on a person.
func (t *terminal) git(ctx context.Context, stdin string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = t.dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", errors.New(msg)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// server is a Gitman server and one of its repositories, reached with an
// access token.
type server struct {
	base     string
	repo     string
	username string
	token    string
	client   *http.Client
	stream   *http.Client
}

// probeTimeout bounds how long a remote has to answer as Gitman.
const probeTimeout = 5 * time.Second

// candidate is one remote of the checkout that Gitman could serve.
type candidate struct {
	name    string
	url     *url.URL
	base    string
	repo    string
	version string
	gitman  bool
	// err is why the remote gave no answer; nil when it answered, as Gitman
	// or as something else.
	err error
}

// connect finds the Gitman server among the checkout's remotes, and the
// credential Git stores for it. Remotes are asked without a credential;
// only the one that answers as Gitman is ever sent one.
func (t *terminal) connect(ctx context.Context, remote string) (*server, error) {
	names := []string{remote}
	if remote == "" {
		out, err := t.git(ctx, "", nil, "remote")
		if err != nil {
			return nil, noAnswer("cannot list this checkout's remotes: %v", err)
		}
		names = strings.Fields(out)
		if len(names) == 0 {
			return nil, noAnswer("this checkout has no remotes; add the Gitman server's with git remote add")
		}
	}
	candidates := make([]*candidate, 0, len(names))
	for _, name := range names {
		raw, err := t.git(ctx, "", nil, "remote", "get-url", "--push", name)
		if err != nil {
			return nil, noAnswer("no remote named %q", name)
		}
		c := &candidate{name: name}
		if u, err := url.Parse(raw); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			path := strings.TrimSuffix(u.Path, "/")
			i := strings.LastIndex(path, "/")
			c.url, c.repo = u, strings.TrimSuffix(path[i+1:], ".git")
			c.base = u.Scheme + "://" + u.Host + path[:i]
		}
		candidates = append(candidates, c)
	}

	found := probeAll(ctx, candidates)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var silent []string
	for _, c := range candidates {
		if c.err != nil {
			silent = append(silent, fmt.Sprintf("%s (%s): %v", c.name, describe(c), c.err))
		}
	}
	switch {
	case len(found) == 0 && len(silent) > 0:
		return nil, noAnswer("cannot reach %s", strings.Join(silent, "; "))
	case len(found) == 0 && remote != "":
		return nil, noAnswer("remote %q (%s) does not answer as a Gitman server; Gitman serves Git over HTTP(S)", remote, describe(candidates[0]))
	case len(found) == 0:
		list := make([]string, len(candidates))
		for i, c := range candidates {
			list[i] = c.name + " (" + describe(c) + ")"
		}
		return nil, noAnswer("no remote answers as a Gitman server: %s; name one with --remote", strings.Join(list, ", "))
	case len(found) > 1:
		list := make([]string, len(found))
		for i, c := range found {
			list[i] = c.name
		}
		return nil, noAnswer("remotes %s all answer as Gitman servers; choose one with --remote", strings.Join(list, ", "))
	}
	c := found[0]
	if c.version != version {
		fmt.Fprintf(t.errOut, "gitman: this client is %s and the server is %s; carrying on\n", version, c.version)
	}
	username, token, err := t.credential(ctx, c.url)
	if err != nil {
		return nil, err
	}
	return &server{
		base: c.base, repo: c.repo, username: username, token: token,
		client: &http.Client{Timeout: 30 * time.Second, CheckRedirect: noRedirects},
		stream: &http.Client{CheckRedirect: noRedirects},
	}, nil
}

// describe names a remote's address without any credential in it.
func describe(c *candidate) string {
	if c.url == nil {
		return "not an HTTP address"
	}
	return c.url.Scheme + "://" + c.url.Host + c.url.Path
}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// probeAll asks every candidate at once whether it is Gitman and returns
// those that are. Remotes that gave no answer are asked again only while
// none has answered as Gitman, so a dead mirror does not slow every command.
func probeAll(ctx context.Context, candidates []*candidate) []*candidate {
	for attempt := 0; ; attempt++ {
		var wg sync.WaitGroup
		for _, c := range candidates {
			if c.url == nil || c.repo == "" || attempt > 0 && c.err == nil {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				c.version, c.gitman, c.err = probe(ctx, c.base)
			}()
		}
		wg.Wait()
		var found []*candidate
		silent := false
		for _, c := range candidates {
			if c.gitman {
				found = append(found, c)
			}
			silent = silent || c.err != nil
		}
		if len(found) > 0 || !silent || !pause(ctx, attempt) {
			return found
		}
	}
}

// probe reports whether base answers as a Gitman server, and its version.
// An error means there was no answer to judge.
func probe(ctx context.Context, base string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("User-Agent", "gitman/"+version)
	resp, err := (&http.Client{CheckRedirect: noRedirects}).Do(req)
	if err != nil {
		return "", false, cause(err)
	}
	_ = resp.Body.Close()
	if values := resp.Header.Values(web.VersionHeader); len(values) > 0 {
		return values[0], true, nil
	}
	if gatewayError(resp.StatusCode) {
		return "", false, fmt.Errorf("it answered %s", resp.Status)
	}
	return "", false, nil
}

// readPauses is how long a read waits before each further attempt. Only
// reads are repeated: a request that starts or cancels a run may have done
// so before its answer was lost.
var readPauses = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}

// pause waits before attempt+1, and reports false when there is none or
// the command was interrupted.
func pause(ctx context.Context, attempt int) bool {
	if attempt >= len(readPauses) {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(readPauses[attempt]):
		return true
	}
}

// gatewayError reports whether a status is a proxy saying that the server
// behind it is away, as during a restart.
func gatewayError(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// cause is a request's error without the method and address Go puts first,
// which the message around it already names.
func cause(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		if failed.Timeout() {
			return errors.New("no answer in time")
		}
		return failed.Err
	}
	return err
}

// credential asks Git for the credential it stores for a remote. It never
// prompts: no terminal, no askpass program, and nothing to read after the
// request. It never changes what Git stores.
func (t *terminal) credential(ctx context.Context, remote *url.URL) (string, string, error) {
	env := []string{"GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS="}
	out, err := t.git(ctx, "url="+remote.String()+"\n\n", env, "credential", "fill")
	if err != nil {
		return "", "", noAnswer("Git has no stored credential for %s://%s; push to it once with your username and an access token, or set up a credential helper", remote.Scheme, remote.Host)
	}
	var username, password string
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "username":
			username = value
		case "password":
			password = value
		}
	}
	if username == "" || password == "" {
		return "", "", noAnswer("Git's stored credential for %s://%s has no username or no token", remote.Scheme, remote.Host)
	}
	return username, password, nil
}

// request sends one request to the repository's pages.
func (s *server) request(ctx context.Context, client *http.Client, method, path string, form url.Values, accept string, header http.Header) (*http.Response, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, body)
	if err != nil {
		return nil, noAnswer("%v", err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "gitman/"+version)
	req.SetBasicAuth(s.username, s.token)
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &exitError{code: exitNoAnswer, err: &unreachable{base: s.base, err: cause(err)}}
	}
	return resp, nil
}

// unreachable is a request that got no answer at all: the network or the
// server went away. While following a stream it is worth waiting out.
type unreachable struct {
	base string
	err  error
}

func (u *unreachable) Error() string { return fmt.Sprintf("cannot reach %s: %v", u.base, u.err) }

// refused turns an error answer into the server's own message.
func refused(resp *http.Response) error {
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var p web.Problem
	if json.Unmarshal(data, &p) == nil && p.Message != "" {
		return noAnswer("%s", p.Message)
	}
	return noAnswer("the server answered %s", resp.Status)
}

// read requests a page, again after a pause when the server gave no
// answer or says it is too busy. When Gitman itself still says so at the
// end, that is the answer, with its reason.
func (s *server) read(ctx context.Context, client *http.Client, path, accept string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := s.request(ctx, client, http.MethodGet, path, nil, accept, nil)
		if err == nil && gatewayError(resp.StatusCode) {
			if resp.Header.Get(web.VersionHeader) != "" && !pause(ctx, attempt) {
				return resp, nil
			}
			_ = resp.Body.Close()
			if resp.Header.Get(web.VersionHeader) != "" {
				continue
			}
			err = &exitError{code: exitNoAnswer, err: &unreachable{base: s.base, err: fmt.Errorf("it answered %s", resp.Status)}}
		}
		if err == nil {
			return resp, nil
		}
		var gone *unreachable
		if !errors.As(err, &gone) || !pause(ctx, attempt) {
			return nil, err
		}
	}
}

// get reads one page as JSON into v.
func (s *server) get(ctx context.Context, path string, v any) error {
	resp, err := s.read(ctx, s.client, path, "application/json")
	if err != nil {
		return err
	}
	return s.decode(resp, path, v)
}

// post submits a form, as the page's button does, and reads the answer
// into v. It is sent once.
func (s *server) post(ctx context.Context, path string, form url.Values, v any) error {
	resp, err := s.request(ctx, s.client, http.MethodPost, path, form, "application/json", nil)
	var gone *unreachable
	var dial *net.OpError
	if errors.As(err, &gone) && (!errors.As(gone.err, &dial) || dial.Op != "dial") {
		return noAnswer("%w; the server may have done it, so look at gitman runs before trying again", gone)
	}
	if err != nil {
		return err
	}
	return s.decode(resp, path, v)
}

func (s *server) decode(resp *http.Response, path string, v any) error {
	if resp.StatusCode/100 != 2 {
		return refused(resp)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		return noAnswer("unreadable answer from %s%s: %v", s.base, path, err)
	}
	return nil
}

// text reads a step's output, passing each block to w as it arrives.
func (s *server) text(ctx context.Context, path string, w io.Writer) error {
	resp, err := s.read(ctx, s.stream, path, "text/plain, application/json;q=0.5")
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return refused(resp)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(w, resp.Body); err != nil {
		return noAnswer("reading %s%s: %v", s.base, path, err)
	}
	return nil
}

// repoPath is a path under the repository.
func (s *server) repoPath(rest string) string { return "/" + s.repo + rest }

// event is one server-sent event.
type event struct {
	name, data string
}

// Stream timing. The server comments every five seconds, so a stream
// quiet for streamIdle is gone even if no error says so.
const (
	streamIdle       = 30 * time.Second
	streamGiveUp     = 5 * time.Minute
	streamRetryFloor = 500 * time.Millisecond
)

// errStreamDone ends follow without an error.
var errStreamDone = errors.New("stream done")

// follow reads /events at path as the browser does. Each time the
// stream opens, and again after every reconnect, it calls opened before
// any event: changes during the gap are never replayed, so the caller
// reads the state again. It reconnects with Last-Event-ID whenever the
// stream ends or goes quiet, and stops when on returns errStreamDone, on
// any other error, or when the server refuses the credential.
func (s *server) follow(ctx context.Context, path string, errOut io.Writer, opened func() error, on func(event) error) error {
	retry := 3 * time.Second
	lastID := ""
	var downSince time.Time
	told := false
	for {
		header := http.Header{}
		if lastID != "" {
			header.Set("Last-Event-ID", lastID)
		}
		streamCtx, cancel := context.WithCancel(ctx)
		resp, err := s.request(streamCtx, s.stream, http.MethodGet, path, nil, "text/event-stream, application/json;q=0.5", header)
		wait := retry
		switch {
		case err != nil && ctx.Err() != nil:
			cancel()
			return ctx.Err()
		case err != nil:
		case resp.StatusCode == http.StatusOK:
			err = opened()
			if err == nil {
				downSince, told = time.Time{}, false
				lastID, retry, err = readEvents(streamCtx, cancel, resp.Body, lastID, retry, on)
			}
			_ = resp.Body.Close()
			cancel()
			var gone *unreachable
			switch {
			case errors.Is(err, errStreamDone):
				return nil
			case ctx.Err() != nil:
				return ctx.Err()
			case errors.As(err, &gone):
				// The server went away while the state was being read:
				// wait it out like a dropped stream, and read it again.
			case err != nil:
				return err
			default:
				continue
			}
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
			if seconds, convErr := strconv.Atoi(resp.Header.Get("Retry-After")); convErr == nil && seconds > 0 {
				wait = time.Duration(seconds) * time.Second
			}
			_ = resp.Body.Close()
		case resp.StatusCode >= 500:
			_ = resp.Body.Close()
		default:
			cancel()
			return refused(resp)
		}
		cancel()
		if downSince.IsZero() {
			downSince = time.Now()
		}
		if time.Since(downSince) > streamGiveUp {
			return noAnswer("lost %s for over %s", s.base, streamGiveUp)
		}
		if !told {
			fmt.Fprintf(errOut, "gitman: lost the event stream from %s; reconnecting\n", s.base)
			told = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// readEvents passes each event of one connection to on, until the stream
// ends, goes quiet for streamIdle, or on returns an error. It returns the
// last event ID and retry delay seen.
func readEvents(ctx context.Context, cancel context.CancelFunc, body io.Reader, lastID string, retry time.Duration, on func(event) error) (string, time.Duration, error) {
	lines := make(chan string)
	go func() {
		defer close(lines)
		r := bufio.NewReaderSize(body, 64<<10)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			select {
			case lines <- strings.TrimRight(line, "\r\n"):
			case <-ctx.Done():
				return
			}
		}
	}()
	idle := time.NewTimer(streamIdle)
	defer idle.Stop()
	var ev event
	var data []string
	for {
		select {
		case <-idle.C:
			cancel()
			return lastID, retry, nil
		case line, ok := <-lines:
			if !ok {
				return lastID, retry, nil
			}
			idle.Reset(streamIdle)
			if line == "" {
				if ev.name != "" || len(data) > 0 {
					ev.data = strings.Join(data, "\n")
					if ev.name == "" {
						ev.name = "message"
					}
					if err := on(ev); err != nil {
						cancel()
						return lastID, retry, err
					}
				}
				ev, data = event{}, nil
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				ev.name = value
			case "data":
				data = append(data, value)
			case "id":
				lastID = value
			case "retry":
				if ms, err := strconv.Atoi(value); err == nil {
					retry = max(time.Duration(ms)*time.Millisecond, streamRetryFloor)
				}
			}
		}
	}
}
