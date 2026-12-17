// Package web is Gitman's user interface: server-rendered HTML pages,
// forms that redirect after every successful POST, and a few small
// scripts that only ever enhance a page that already works without them.
package web

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mmrzaf/gitman/internal/activity"
	"github.com/mmrzaf/gitman/internal/apperr"
	"github.com/mmrzaf/gitman/internal/auth"
	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/config"
	"github.com/mmrzaf/gitman/internal/postgres"
	"github.com/mmrzaf/gitman/internal/push"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
)

// App is Gitman's web process: the HTTP server carrying the Git smart
// HTTP transport, health checks and the web interface. It reaches data
// only through the domain services, never the database directly.
type App struct {
	cfg      *config.Config
	people   *auth.Service
	repos    *reposvc.Service
	ci       *ci.Service
	refs     *push.Refs
	activity *activity.Service
	ping     func(context.Context) error
	listen   ListenFunc
	hub      *hub
	log      *slog.Logger
	views    *views
	assets   *assets
	limiter  *loginLimiter
	// passwordLimiter counts wrong current-password checks on the
	// account page, which bcrypt makes worth guessing against.
	passwordLimiter *loginLimiter
	// Short-lived, one-time credential displays are bound to a browser session.
	reveals *revealStore
	// Ephemeral signing key prevents a browser from forging status notices.
	flashSignKey []byte
	handler      http.Handler
	// proxyWarn lets the first request from a private peer without
	// configured trusted proxies explain the shared rate-limit bucket
	// once, rather than on every request.
	proxyWarn sync.Once
	// gitSlots bounds how many Git HTTP requests run at once; gitMu
	// makes the reserved-capacity check atomic with taking a slot.
	gitSlots chan struct{}
	gitMu    sync.Mutex
	// origin is the scheme and host of the public URL, which every
	// state-changing request must come from.
	origin string
	secure bool
	now    func() time.Time
	// version is the running build's version, shown in the account menu, and
	// releases are the notes its What's new page lists.
	version  string
	releases []releaseNote
	// pageReadTimeout and pageWriteTimeout bound reading one page
	// request and writing its response, so a client cannot hold a
	// connection open by sending or reading slowly. The server itself has
	// no such timeouts, because Git transfers run for as long as they take.
	pageReadTimeout  time.Duration
	pageWriteTimeout time.Duration
}

// Default page deadlines.
const (
	pageReadTimeout  = 30 * time.Second
	pageWriteTimeout = 2 * time.Minute
)

// Services are what the web process works with.
type Services struct {
	People   *auth.Service
	Repos    *reposvc.Service
	CI       *ci.Service
	Refs     *push.Refs
	Activity *activity.Service
	// Ping reports whether the database is reachable, for /readyz.
	Ping func(context.Context) error
	// Listen delivers database notifications, for live pages.
	Listen ListenFunc
	// Version is the running build's version, as "gitman version" prints it.
	Version string
}

// ListenFunc delivers PostgreSQL notifications on channels until ctx
// ends, reporting each lost connection to failed before it reconnects;
// postgres.DB.Listen is the implementation.
type ListenFunc func(ctx context.Context, channels []string, notify func(channel, payload string), failed func(error))

// New builds the App and its full route table. It fails if the web
// interface's templates or assets are malformed, so a broken template
// stops the process at startup instead of on the page that uses it.
func New(cfg *config.Config, services Services, log *slog.Logger) (*App, error) {
	public, err := url.Parse(cfg.PublicURL)
	if err != nil {
		return nil, fmt.Errorf("parse public URL: %w", err)
	}
	a := &App{
		cfg:             cfg,
		people:          services.People,
		repos:           services.Repos,
		ci:              services.CI,
		refs:            services.Refs,
		activity:        services.Activity,
		ping:            services.Ping,
		listen:          services.Listen,
		hub:             newHub(),
		log:             log,
		limiter:         newLoginLimiter(time.Now),
		passwordLimiter: newLoginLimiter(time.Now),
		reveals:         newRevealStore(time.Now),
		gitSlots:        make(chan struct{}, gitConcurrencyLimit),
		origin:          public.Scheme + "://" + public.Host,
		secure:          public.Scheme == "https",
		now:             time.Now,
		version:         services.Version,

		pageReadTimeout:  pageReadTimeout,
		pageWriteTimeout: pageWriteTimeout,
	}
	a.flashSignKey = make([]byte, 32)
	if _, err = rand.Read(a.flashSignKey); err != nil {
		return nil, fmt.Errorf("generate flash signing key: %w", err)
	}
	if a.releases, err = loadReleaseNotes(); err != nil {
		return nil, err
	}
	if a.assets, err = loadAssets(); err != nil {
		return nil, err
	}
	if a.views, err = loadViews(a.assets); err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	a.register(mux)
	a.handler = a.versioned(a.recoverPanics(a.clientIPMiddleware(a.logRequests(canonicalNames(a.routeFilesAtRef(mux))))))
	return a, nil
}

// access is who may open a page.
type access int

const (
	// anyone may open the page, signed in or not: only the login page.
	anyone access = iota
	// member pages need any signed-in person.
	member
	// admin pages need a signed-in admin.
	admin
)

// handler is a page handler. Returning an error renders the matching
// error page; handlers only write a response themselves on success.
type handler func(w http.ResponseWriter, r *http.Request) error

// route is how a page is served: who may open it, how long it may take
// (zero for a stream, which sets its own deadlines), and whether an
// access token reaches it.
type route struct {
	level  access
	budget time.Duration
	tokens bool
}

// pageBudget is how long an ordinary page request may take.
const pageBudget = 15 * time.Second

// page wraps a handler with what every page needs: deadlines, security
// headers, the cross-origin check for state-changing requests, the
// signed-in person, the pending flash message, and the access check.
func (a *App) page(level access, h handler) http.Handler {
	return a.serve(route{level: level, budget: pageBudget}, h)
}

func (a *App) stream(level access, h handler) http.Handler {
	return a.serve(route{level: level}, h)
}

func (a *App) pageWithBudget(level access, h handler, budget time.Duration) http.Handler {
	return a.serve(route{level: level, budget: budget}, h)
}

// tokenPage and tokenStream are page and stream for the routes an access
// token reaches: a repository's overview and its runs. They are the only
// routes that look at a request's Basic credentials; every other page
// ignores them. Each answers JSON to a request that asks for it.
func (a *App) tokenPage(h handler) http.Handler {
	return a.serve(route{level: member, budget: pageBudget, tokens: true}, h)
}

func (a *App) tokenStream(h handler) http.Handler {
	return a.serve(route{level: member, tokens: true}, h)
}

func (a *App) serve(rt route, h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rt.budget > 0 {
			ctx, cancel := context.WithTimeout(r.Context(), rt.budget)
			defer cancel()
			r = r.WithContext(ctx)
		}
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(a.pageReadTimeout))
		_ = rc.SetWriteDeadline(time.Now().Add(a.pageWriteTimeout))
		setSecurityHeaders(w.Header(), a.secure)

		username, secret, basic := r.BasicAuth()
		withToken := rt.tokens && basic
		if rt.tokens {
			w.Header().Add("Vary", "Accept")
			if acceptsJSON(r) {
				r = r.WithContext(context.WithValue(r.Context(), jsonKey{}, true))
			}
		}

		if !a.sameOrigin(r, withToken) {
			a.renderError(w, r, apperr.New(apperr.KindForbidden,
				"This request came from another site, so it was not carried out."))
			return
		}

		// A request with a token is the token's alone: no session cookie is
		// read, cleared or set, and no flash message is shown or kept.
		var err error
		if withToken {
			r, err = a.withToken(r, username, secret)
		} else {
			r, err = a.withSession(w, r)
			if err == nil {
				r = a.withFlash(w, r)
			}
		}
		if err != nil {
			a.renderError(w, r, err)
			return
		}

		person := personFrom(r)
		switch {
		case rt.level >= member && person == nil:
			a.requireSignIn(w, r)
			return
		case rt.level == admin && !person.IsAdmin:
			message := "Only admins can open this page."
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				message = "Only admins can do that."
			}
			a.renderError(w, r, apperr.New(apperr.KindForbidden, message))
			return
		}
		if token := tokenFrom(r); token != nil && !safeMethod(r) && !token.Scope.Satisfies(auth.ScopeWrite) {
			a.renderError(w, r, apperr.New(apperr.KindForbidden,
				"This access token can only read. Starting, re-running or cancelling a run needs a token with write access."))
			return
		}

		if person != nil && person.BootstrapExpiresAt != nil && r.URL.Path != "/me" && r.URL.Path != "/me/password" && r.URL.Path != "/logout" {
			http.Redirect(w, r, "/me?tab=password", http.StatusSeeOther)
			return
		}

		if a.fencedMutation(r) {
			// Read the form before taking an admission slot: a client
			// trickling a body must not hold a fenced slot, and a body
			// too large to accept is refused before it costs one.
			if err := parseForm(w, r); err != nil {
				a.renderError(w, r, err)
				return
			}
			ctx, release, err := a.repos.AdmitMutation(r.Context())
			if err != nil {
				a.renderError(w, r, err)
				return
			}
			defer release()
			r = r.WithContext(ctx)
		}
		if err := h(w, r); err != nil {
			a.renderError(w, r, err)
		}
	})
}

func safeMethod(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
}

// fencedMutation reports whether a state-changing request must hold the
// admission fence that backs up maintenance. Authentication pages and
// account and person credential changes are deliberately outside it:
// they cannot change a repository or an execution, and they can spend
// their time in bcrypt. Login in particular is unauthenticated, so
// admitting it would let anyone hold every slot with a slow body.
func (a *App) fencedMutation(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions || a.repos == nil {
		return false
	}
	path := r.URL.Path
	switch {
	case path == "/login" || path == "/logout":
		return false
	case path == "/me" || strings.HasPrefix(path, "/me/"):
		return false
	case path == "/people" || strings.HasPrefix(path, "/people/"):
		return false
	}
	return true
}

// requireSignIn sends a signed-out visitor to the login page. A page
// they were opening is returned to after signing in; an action they were
// submitting is not replayed, since the form's contents cannot survive
// the detour.
func (a *App) requireSignIn(w http.ResponseWriter, r *http.Request) {
	if wantsJSON(r) {
		a.renderError(w, r, apperr.New(apperr.KindUnauthenticated,
			"Sign in, or send your username and an access token as HTTP Basic credentials."))
		return
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	a.redirect(w, r, "/login", flashInfo, "Sign in to continue.")
}

// statusFor maps an error kind to its HTTP status.
func statusFor(kind apperr.Kind) int {
	switch kind {
	case apperr.KindInvalid:
		return http.StatusUnprocessableEntity
	case apperr.KindForbidden:
		return http.StatusForbidden
	case apperr.KindNotFound:
		return http.StatusNotFound
	case apperr.KindConflict:
		return http.StatusConflict
	case apperr.KindTooLarge:
		return http.StatusRequestEntityTooLarge
	case apperr.KindTooMany:
		return http.StatusTooManyRequests
	case apperr.KindUnavailable:
		return http.StatusServiceUnavailable
	case apperr.KindUnauthenticated:
		return http.StatusUnauthorized
	}
	return http.StatusInternalServerError
}

var errorTitles = map[int]string{
	http.StatusUnauthorized:        "Not signed in",
	http.StatusNotFound:            "Not found",
	http.StatusForbidden:           "Not allowed",
	http.StatusTooManyRequests:     "Too many attempts",
	http.StatusServiceUnavailable:  "Too busy",
	http.StatusInternalServerError: "Something went wrong",
}

// renderError shows an error page. Only errors built with apperr carry a
// message meant for people; anything else is logged in full and shown as
// a generic failure, so internal details never reach the page.
func (a *App) renderError(w http.ResponseWriter, r *http.Request, err error) {
	status := statusFor(apperr.KindOf(err))
	message := apperr.PublicMessage(err)
	if errors.Is(err, postgres.ErrNotFound) {
		status = http.StatusNotFound
	}
	if errors.Is(err, postgres.ErrUnavailable) {
		status = http.StatusServiceUnavailable
	}
	// One check for 503 regardless of how it was reached — apperr.New
	// with KindUnavailable directly, or postgres.ErrUnavailable above —
	// so neither path can drift from the other's Retry-After and message.
	if status == http.StatusServiceUnavailable {
		message = "Gitman is too busy right now. Try again in a moment."
		w.Header().Set("Retry-After", "5")
	}
	if status == http.StatusInternalServerError {
		a.log.Error("page failed", "method", r.Method, "path", r.URL.Path, "error", err)
		message = "The server could not finish this request. It has been logged."
	}
	if wantsJSON(r) {
		writeJSON(w, status, problemFor(status, message))
		return
	}
	title := errorTitles[status]
	if title == "" {
		title = http.StatusText(status)
	}
	a.render(w, r, status, "error", title, errorPage{Status: status, Message: message})
}

// Problem is the body of every JSON error: what kind of failure it is, a
// sentence for a person, and whether the same request may succeed later.
// A client decides from Category and Retryable; Message is for display.
type Problem struct {
	// Category is one of unauthenticated, forbidden, not_found, invalid,
	// conflict, too_large, too_many, unavailable and internal.
	Category  string `json:"category"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func problemFor(status int, message string) Problem {
	category := map[int]string{
		http.StatusUnauthorized:          "unauthenticated",
		http.StatusForbidden:             "forbidden",
		http.StatusNotFound:              "not_found",
		http.StatusUnprocessableEntity:   "invalid",
		http.StatusConflict:              "conflict",
		http.StatusRequestEntityTooLarge: "too_large",
		http.StatusTooManyRequests:       "too_many",
		http.StatusServiceUnavailable:    "unavailable",
	}[status]
	if category == "" {
		category = "internal"
	}
	retryable := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
	return Problem{Category: category, Message: message, Retryable: retryable}
}

type errorPage struct {
	Status  int
	Message string
}
