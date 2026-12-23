package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mmrzaf/gitman/internal/apperr"
	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
)

type runPage struct {
	CanRun bool
	repoFrame
	Run      *ci.RunDetail
	Selected *ci.StepDetail
	Log      []logLine
	// LogAfter is the sequence number of the last log chunk shown, for
	// the live stream to continue from; -1 when none was.
	LogAfter int
	// LogCut reports that the start of the log was left out.
	LogCut bool
	// LogOpen reports that the log's last line has no newline yet: output
	// still being written continues it.
	LogOpen  bool
	Duration time.Duration
	Now      time.Time
	// Block is why a queued run is not starting; nil when it is only
	// waiting its turn.
	Block *ci.Blocker
	// Shipped says what a run that did not pass had already deployed, and
	// whether that is what its target runs now; empty when it deployed
	// nothing.
	Shipped string
}

// logLine is one numbered line of a step's output. Numbers count from
// the start of the whole log, so a line keeps its number, and its link,
// when the start of a long log is left out of the page.
type logLine struct {
	Number int
	Text   string
	Error  bool
}

// errorLinePattern picks out lines that look like a failure — the ones
// worth finding first in a long log. The Run page hands it to its script,
// which marks lines streamed in later the same way.
// Catch conventional error words and typed exception names such as
// ModuleNotFoundError: or TypeError:. A visual match is a navigation hint,
// not a claim that the step actually failed.
const errorLinePattern = `(?i)(\b(error|failed|failure|panic|fatal|exception|traceback)\b|\bFAIL:|\b[A-Za-z][A-Za-z0-9_]*(Error|Exception):)`

var errorLine = regexp.MustCompile(errorLinePattern)

// ErrorPattern is errorLinePattern for the page's script: JavaScript
// spells case-insensitivity as a flag, not an inline group.
func (runPage) ErrorPattern() string { return strings.TrimPrefix(errorLinePattern, "(?i)") }

// splitLog numbers text's lines from first. A final line without a
// newline is still a line: output still being written.
func splitLog(text string, first int) []logLine {
	if text == "" {
		return nil
	}
	parts := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	lines := make([]logLine, len(parts))
	for i, part := range parts {
		lines[i] = logLine{Number: first + i, Text: part, Error: errorLine.MatchString(part)}
	}
	return lines
}

// LiveEvents is the event stream a Run page listens to while anything on
// it can still change.
func (p runPage) LiveEvents() string {
	if p.Run.Finished() {
		return ""
	}
	return "/events?run=" + p.Run.ID
}

// runsPageSize is how many runs a repository's Runs page shows at once.
const runsPageSize = 30

type runsPage struct {
	repoFrame
	Runs []ci.Summary
	// Runnable are the branches and tags the signed-in person may run,
	// for the "Run" dialog; Dialog is "run-new" when it is open.
	Runnable []runnableRef
	Dialog   string
	// RunRef is the ref the Run dialog keeps selected, and RunError why
	// the last attempt to run it was refused.
	RunRef   string
	RunError *runRefusalView
	// Before is the ?before= value that produced this page, for the
	// "Older" link to keep going from.
	Before int64
	// Filter is what the address limits the page to, and Targets what its
	// form offers to choose from.
	Filter  ci.RunFilter
	Targets []string
	Refs    []reposvc.IndexedRef
	// More is the run number the "Older" link continues from, or 0 when
	// this is the last page.
	More int64
	// Subjects are the runs' commit subjects by hash; a commit the
	// repository no longer has is left out.
	Subjects map[string]string
}

// anyDeployed and anyRan report whether any run of a list shipped to a target,
// or ran at all: a column nothing would fill is left out.
func anyDeployed(runs []ci.Summary) bool {
	return slices.ContainsFunc(runs, func(r ci.Summary) bool { return r.Deployed })
}

func anyRan(runs []ci.Summary) bool {
	return slices.ContainsFunc(runs, func(r ci.Summary) bool { return r.Ran() })
}

// Filtered reports whether the page leaves any runs out.
func (p runsPage) Filtered() bool { return p.Filter != ci.RunFilter{} }

// ShowsRef reports whether the filter is on this ref.
func (p runsPage) ShowsRef(kind git.Kind, name string) bool {
	return p.Filter.RefName == name && (p.Filter.RefKind == "" || p.Filter.RefKind == kind)
}

// UnlistedRef is the filter's ref when the repository no longer has it, so
// the form still shows what the list is limited to.
func (p runsPage) UnlistedRef() string {
	if p.Filter.RefName == "" || slices.ContainsFunc(p.Refs, func(ref reposvc.IndexedRef) bool { return p.ShowsRef(ref.Kind, ref.Name) }) {
		return ""
	}
	return filterQuery(ci.RunFilter{RefKind: p.Filter.RefKind, RefName: p.Filter.RefName}).Get("ref")
}

// OlderURL is where the next, older page of runs is, keeping the filter;
// empty on the last page.
func (p runsPage) OlderURL() string {
	if p.More == 0 {
		return ""
	}
	q := filterQuery(p.Filter)
	q.Set("before", strconv.FormatInt(p.More, 10))
	return "/" + p.Repo.Name + "/runs?" + q.Encode()
}

// AnyCommitURL is the page without its commit filter.
func (p runsPage) AnyCommitURL() string {
	f := p.Filter
	f.Commit = ""
	return p.filteredURL(f)
}

// NewestURL is the first page of the same list; empty on it.
func (p runsPage) NewestURL() string {
	if p.Before == 0 {
		return ""
	}
	return p.filteredURL(p.Filter)
}

func (p runsPage) filteredURL(f ci.RunFilter) string {
	path := "/" + p.Repo.Name + "/runs"
	if q := filterQuery(f); len(q) > 0 {
		path += "?" + q.Encode()
	}
	return path
}

func filterQuery(f ci.RunFilter) url.Values {
	q := url.Values{}
	ref := f.RefName
	if f.RefKind != "" {
		ref = git.FullName(f.RefKind, f.RefName)
	}
	for key, value := range map[string]string{"commit": f.Commit, "status": string(f.Status), "ref": ref, "target": f.Target} {
		if value != "" {
			q.Set(key, value)
		}
	}
	return q
}

// runFilterFrom reads the filter an address asks for. ref is a branch or
// tag by its short name, or by its full one where both exist.
func runFilterFrom(r *http.Request) (ci.RunFilter, error) {
	q := r.URL.Query()
	f := ci.RunFilter{Commit: q.Get("commit"), Status: ci.Status(q.Get("status")), RefName: q.Get("ref"), Target: q.Get("target")}
	if f.Commit != "" && !git.IsHash(f.Commit) {
		return f, apperr.New(apperr.KindInvalid, "Give a commit by its full hash.")
	}
	if f.Status != "" && !slices.Contains(ci.Statuses, f.Status) {
		return f, apperr.New(apperr.KindInvalid, fmt.Sprintf("There is no run status %q.", f.Status))
	}
	if kind, name, ok := git.SplitFullName(f.RefName); ok {
		f.RefKind, f.RefName = kind, name
	}
	return f, nil
}

// LiveEvents keeps the Runs page's in-progress rows current.
func (p runsPage) LiveEvents() string { return "/events?repo=" + p.Repo.ID }

func (a *App) runs(w http.ResponseWriter, r *http.Request) error {
	repo, err := a.repoByName(r)
	if err != nil {
		return err
	}
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	filter, err := runFilterFrom(r)
	if err != nil {
		return err
	}
	page, err := a.runsBase(r, repo, before, filter)
	if err != nil {
		return err
	}
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, a.runListJSON(page))
		return nil
	}
	if err := a.fillRunsPage(r, repo, &page); err != nil {
		return err
	}
	if len(page.Runnable) > 0 {
		page.Dialog = dialogFrom(r, "run-new")
	}
	a.render(w, r, http.StatusOK, "runs", repo.Name+" runs", page)
	return nil
}

// runsBase loads the page of runs the Runs page lists, without the ref
// picker and commit subjects that only its HTML form needs.
func (a *App) runsBase(r *http.Request, repo *reposvc.Repo, before int64, filter ci.RunFilter) (runsPage, error) {
	runs, err := a.ci.RunsForRepo(r.Context(), repo.ID, filter, before, runsPageSize)
	if err != nil {
		return runsPage{}, err
	}
	page := runsPage{repoFrame: repoFrame{Repo: repo, Section: "runs"}, Runs: runs, Before: before, Filter: filter}
	if len(runs) == runsPageSize {
		page.More = runs[len(runs)-1].Number
	}
	return page, nil
}

// fillRunsPage adds what only the HTML page shows: the choices of its
// filter and of the Run dialog, and the subject of each run's commit.
func (a *App) fillRunsPage(r *http.Request, repo *reposvc.Repo, page *runsPage) error {
	var err error
	if page.Refs, err = a.repos.ListRefs(r.Context(), repo.ID); err != nil {
		return err
	}
	rules, err := a.repos.ListRules(r.Context(), repo.ID)
	if err != nil {
		return err
	}
	page.Runnable = runnableRefsFor(r, repo, page.Refs, rules)
	if page.Targets, err = a.ci.RunTargets(r.Context(), repo.ID); err != nil {
		return err
	}
	if page.Subjects, err = a.commitSubjects(r.Context(), repo, page.Runs); err != nil {
		return err
	}
	return nil
}

// rerenderRunsRefused shows the Runs page again with the Run dialog open,
// its ref kept selected and the reason it was refused. A form error stays
// in the form instead of replacing the page with an error page.
func (a *App) rerenderRunsRefused(w http.ResponseWriter, r *http.Request, repo *reposvc.Repo, ref string, refusal *runRefusal) error {
	page, err := a.runsBase(r, repo, 0, ci.RunFilter{})
	if err != nil {
		return err
	}
	if err := a.fillRunsPage(r, repo, &page); err != nil {
		return err
	}
	page.Dialog = "run-new"
	page.RunRef = ref
	view := refusal.view(repo.Name, personFrom(r).IsAdmin)
	page.RunError = &view
	a.render(w, r, http.StatusUnprocessableEntity, "runs", repo.Name+" runs", page)
	return nil
}

// commitSubjects reads the subject of each run's commit. A commit that is
// gone, such as one a force-push left behind and maintenance removed, has
// none; the run still lists its hash.
func (a *App) commitSubjects(ctx context.Context, repo *reposvc.Repo, runs []ci.Summary) (map[string]string, error) {
	subjects := map[string]string{}
	if len(runs) == 0 {
		return subjects, nil
	}
	gitRepo, err := a.repos.Open(repo)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		if _, seen := subjects[run.Commit]; seen {
			continue
		}
		commit, err := gitRepo.Commit(ctx, run.Commit)
		switch {
		case errors.Is(err, git.ErrNotFound):
			continue
		case err != nil:
			return nil, err
		}
		subjects[run.Commit] = commit.Subject
	}
	return subjects, nil
}

// runByNumber resolves the {repo} and {n} path values.
func (a *App) runByNumber(r *http.Request) (*reposvc.Repo, *ci.RunDetail, error) {
	repo, err := a.repoByName(r)
	if err != nil {
		return nil, nil, err
	}
	number, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
	if err != nil || number < 1 {
		return nil, nil, notFound("There is no run %q.", r.PathValue("n"))
	}
	run, err := a.ci.Run(r.Context(), repo.ID, number)
	if errors.Is(err, postgres.ErrNotFound) {
		return nil, nil, notFound("%s has no run #%d.", repo.Name, number)
	}
	return repo, run, err
}

// selectedStep is the step whose log a Run page shows: the one asked for
// with ?step=, else the one running, else the one that failed, else the
// last one that ran.
func selectedStep(r *http.Request, run *ci.RunDetail) *ci.StepDetail {
	if i, err := strconv.Atoi(r.URL.Query().Get("step")); err == nil && i >= 0 && i < len(run.Steps) {
		return &run.Steps[i]
	}
	for _, status := range []ci.StepStatus{ci.StepRunning, ci.StepFailed, ci.StepCancelled} {
		for i := range run.Steps {
			if run.Steps[i].Status == status {
				return &run.Steps[i]
			}
		}
	}
	for i := len(run.Steps) - 1; i >= 0; i-- {
		if run.Steps[i].StartedAt != nil {
			return &run.Steps[i]
		}
	}
	return nil
}

// ansiEscape matches terminal color and cursor sequences, which build
// tools print and a web page cannot show.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

func (a *App) runView(w http.ResponseWriter, r *http.Request) error {
	repo, run, err := a.runByNumber(r)
	if err != nil {
		return err
	}
	now := a.now()
	page := runPage{repoFrame: repoFrame{Repo: repo}, Run: run, Selected: selectedStep(r, run), LogAfter: -1, Now: now}
	decision, err := a.mayRun(r, repo, run.RefKind, run.RefName, "run it")
	if err != nil && apperr.KindOf(err) != apperr.KindForbidden {
		return err
	}
	page.CanRun = decision.CanPush
	if run.StartedAt != nil {
		end := now
		if run.FinishedAt != nil {
			end = *run.FinishedAt
		}
		page.Duration = end.Sub(*run.StartedAt).Round(time.Second)
	}
	if run.Deployed && (run.Status == ci.StatusFailed || run.Status == ci.StatusCancelled) {
		live, err := a.ci.LiveForRepo(r.Context(), repo.ID)
		if err != nil {
			return err
		}
		page.Shipped = shipped(run, live)
	}
	if page.Block, err = a.heldBy(r.Context(), run); err != nil {
		return err
	}
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, a.runJSON(repo, run, page.Block))
		return nil
	}
	if page.Selected != nil && page.Selected.LogsExpiredAt == nil && r.Header.Get("X-Gitman-Refresh") != "regions" {
		tail, err := a.ci.LogTail(r.Context(), page.Selected.ID)
		if err != nil {
			return err
		}
		page.LogAfter, page.LogCut = tail.After, tail.Cut
		text := ansiEscape.ReplaceAllString(tail.Text, "")
		page.Log, page.LogOpen = splitLog(text, tail.First), text != "" && !strings.HasSuffix(text, "\n")
	}
	a.render(w, r, http.StatusOK, "run", fmt.Sprintf("#%d · %s", run.Number, repo.Name), page)
	return nil
}

// shipped words what a run that did not pass left behind on its target.
func shipped(run *ci.RunDetail, live []ci.Deployment) string {
	version := versionName(ci.Deployment{Version: run.Version, Commit: run.Commit})
	for _, d := range live {
		if d.Target == run.Target && d.RunNumber == run.Number {
			return fmt.Sprintf("%s runs %s now: the deploy step had already succeeded.", run.Target, version)
		}
	}
	return fmt.Sprintf("The deploy step had already put %s on %s; a later run has replaced it.", version, run.Target)
}

// runLog serves one step's whole output as plain text, exactly as
// stored.
func (a *App) runLog(w http.ResponseWriter, r *http.Request) error {
	parent := r.Context()
	setup, stopSetup := context.WithTimeout(parent, 15*time.Second)
	defer stopSetup()
	repo, run, err := a.runByNumber(r.WithContext(setup))
	if err != nil {
		return err
	}
	i, err := strconv.Atoi(r.URL.Query().Get("step"))
	if err != nil || i < 0 || i >= len(run.Steps) {
		return notFound("Run #%d has no such step.", run.Number)
	}
	stopSetup()
	ctx, stop := context.WithTimeout(parent, 15*time.Minute)
	defer stop()
	step := run.Steps[i]
	if step.LogsExpiredAt != nil {
		return apperr.New(apperr.KindNotFound, "This output expired under the log retention policy.")
	}
	out := &deadlineWriter{dst: w, controller: http.NewResponseController(w)}
	after := -1
	started := false
	for {
		read, stopRead := context.WithTimeout(ctx, 10*time.Second)
		chunks, err := a.ci.LogChunks(read, step.ID, after, 256)
		stopRead()
		if err != nil {
			if !started {
				return err
			}
			a.log.Warn("log download failed", "step", step.ID, "error", err)
			return nil
		}
		setHeaders := func() {
			setRawHeaders(w.Header(), "text/plain; charset=utf-8", fmt.Sprintf("%s-%d-%s.log", repo.Name, run.Number, safeFileName(step.Name)))
		}
		for _, c := range chunks {
			if !started {
				setHeaders()
			}
			started = true
			if _, err := out.Write([]byte(c.Content)); err != nil {
				return nil
			}
			after = c.Sequence
		}
		if len(chunks) < 256 {
			if !started {
				setHeaders()
			}
			return nil
		}
	}
}

var unsafeFileChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeFileName(s string) string {
	return strings.Trim(unsafeFileChars.ReplaceAllString(s, "-"), "-")
}

func runPath(repoName string, number int64) string {
	return fmt.Sprintf("/%s/runs/%d", repoName, number)
}

func (a *App) runCancel(w http.ResponseWriter, r *http.Request) error {
	repo, run, err := a.runByNumber(r)
	if err != nil {
		return err
	}
	if _, err := a.mayRun(r, repo, run.RefKind, run.RefName, "cancel its runs"); err != nil {
		return err
	}
	by := personFrom(r).Username
	if name := tokenName(r); name != "" {
		by += ", token " + name
	}
	err = a.ci.Cancel(r.Context(), repo.ID, run.Number, by)
	switch {
	case errors.Is(err, ci.ErrRunFinished) && wantsJSON(r):
		return apperr.New(apperr.KindConflict, fmt.Sprintf("Run #%d had already finished.", run.Number))
	case errors.Is(err, ci.ErrRunFinished):
		a.redirect(w, r, runPath(repo.Name, run.Number), flashInfo, "The run had already finished.")
		return nil
	case err != nil:
		return err
	}
	if wantsJSON(r) {
		return a.writeRun(w, r, repo, run.Number, http.StatusOK)
	}
	message := "Cancelled."
	if run.Status == ci.StatusRunning {
		message = "Stopping the run. Its worker ends it within seconds."
	}
	a.redirect(w, r, runPath(repo.Name, run.Number), flashSuccess, message)
	return nil
}

// runAgain starts a new run of the same commit and ref.
func (a *App) runAgain(w http.ResponseWriter, r *http.Request) error {
	repo, run, err := a.runByNumber(r)
	if err != nil {
		return err
	}
	err = a.startRun(w, r, repo, run.Commit, run.RefKind, run.RefName)
	var refusal *runRefusal
	if errors.As(err, &refusal) {
		message := refusal.plainMessage(repo.Name, personFrom(r).IsAdmin)
		if wantsJSON(r) {
			return apperr.New(apperr.KindInvalid, message)
		}
		// A refused re-run returns to the run it was asked from; unlike
		// the Run dialog it has no form to show the reason in.
		a.redirect(w, r, runPath(repo.Name, run.Number), flashError, message)
		return nil
	}
	return err
}

// runnableRef is a branch or tag the signed-in person may run.
type runnableRef struct {
	Kind git.Kind
	Name string
	// FullName is what the "Run" form posts: refs/heads/... or
	// refs/tags/....
	FullName  string
	IsDefault bool
	// Note is what the ref's rule lacks that can block its pipeline:
	// "no rule", "no Docker", "no deploy" or both of the last two.
	Note string
}

// Label is the ref as the Run picker lists it, with its default mark and
// any rule limitation.
func (r runnableRef) Label() string {
	notes := make([]string, 0, 2)
	if r.IsDefault {
		notes = append(notes, "default")
	}
	if r.Note != "" {
		notes = append(notes, r.Note)
	}
	if len(notes) == 0 {
		return r.Name
	}
	return r.Name + " (" + strings.Join(notes, ", ") + ")"
}

// runnableRefsFor lists the branches and tags the signed-in person may
// start a run of, those they may push to, in the order a picker shows
// them: the default branch, the other branches by name, then tags, most
// recently moved first.
func runnableRefsFor(r *http.Request, repo *reposvc.Repo, indexed []reposvc.IndexedRef, rules []reposvc.Rule) []runnableRef {
	person := personFrom(r)
	var branches, tags []runnableRef
	for _, ref := range indexed {
		decision := reposvc.Evaluate(rules, ref.Kind, ref.Name, person.ID, person.IsAdmin, repo.DefaultPushPolicy, repo.DefaultPushPeople)
		if !decision.CanPush {
			continue
		}
		rr := runnableRef{
			Kind: ref.Kind, Name: ref.Name, FullName: git.FullName(ref.Kind, ref.Name),
			IsDefault: ref.Kind == git.KindBranch && ref.Name == repo.DefaultBranch,
			Note:      refRuleNote(decision),
		}
		if ref.Kind == git.KindTag {
			tags = append(tags, rr)
		} else {
			branches = append(branches, rr)
		}
	}
	sort.SliceStable(branches, func(i, j int) bool {
		if branches[i].IsDefault != branches[j].IsDefault {
			return branches[i].IsDefault
		}
		return branches[i].Name < branches[j].Name
	})
	return append(branches, tags...)
}

// refRuleNote names what a ref's rule lacks that can stop its pipeline:
// no rule at all, or a rule without Docker or deployment. Secrets never
// stop a run, so they are left out.
func refRuleNote(d reposvc.Decision) string {
	if d.MatchedRule == nil {
		return "no rule"
	}
	var missing []string
	if !d.AllowDocker {
		missing = append(missing, "no Docker")
	}
	if !d.AllowDeploy {
		missing = append(missing, "no deploy")
	}
	return strings.Join(missing, ", ")
}

// runRef starts a run of a branch or tag's current commit, exactly as a
// push to it would: with its rule's target, secrets and Docker.
func (a *App) runRef(w http.ResponseWriter, r *http.Request) error {
	repo, err := a.repoByName(r)
	if err != nil {
		return err
	}
	if err := parseForm(w, r); err != nil {
		return err
	}
	kind, name, ok := git.SplitFullName(r.PostForm.Get("ref"))
	if !ok {
		return apperr.New(apperr.KindInvalid, "Choose a branch or tag to run.")
	}
	refs, err := a.repos.ListRefs(r.Context(), repo.ID)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if ref.Kind == kind && ref.Name == name {
			err := a.startRun(w, r, repo, ref.Commit, kind, name)
			var refusal *runRefusal
			if errors.As(err, &refusal) {
				if wantsJSON(r) {
					return apperr.New(apperr.KindInvalid, refusal.plainMessage(repo.Name, personFrom(r).IsAdmin))
				}
				return a.rerenderRunsRefused(w, r, repo, git.FullName(kind, name), refusal)
			}
			return err
		}
	}
	return notFound("%s has no %s named \u201c%s\u201d.", repo.Name, kind, name)
}

// mayRun checks that the signed-in person may start or cancel runs of a
// ref, which takes the same permission as pushing to it, and returns what
// the ref's rules allow them. action completes the refusal, as in "so you
// may not <action>".
func (a *App) mayRun(r *http.Request, repo *reposvc.Repo, kind git.Kind, name, action string) (reposvc.Decision, error) {
	person := personFrom(r)
	rules, err := a.repos.ListRules(r.Context(), repo.ID)
	if err != nil {
		return reposvc.Decision{}, err
	}
	decision := reposvc.Evaluate(rules, kind, name, person.ID, person.IsAdmin, repo.DefaultPushPolicy, repo.DefaultPushPeople)
	if !decision.CanPush {
		return decision, apperr.New(apperr.KindForbidden, fmt.Sprintf("You may not push to %s %s, so you may not %s.", kind, name, action))
	}
	return decision, nil
}

// runRefusal is a manual run refused before it starts because the ref's
// rule does not allow what the pipeline needs. Rule is nil when no rule
// matches the ref at all.
type runRefusal struct {
	Reason string
	Kind   git.Kind
	Name   string
	Rule   *reposvc.Rule
}

func (e *runRefusal) Error() string { return e.Reason }

// runRefusalView is a refusal as the Run dialog and notices show it: the
// reason, and what an admin can do about it. ActionURL is empty for
// people who cannot edit rules.
type runRefusalView struct {
	Reason    string
	Action    string
	ActionURL string
}

// sentence is the refusal as one plain sentence, for a toast or an error
// response.
func (v runRefusalView) sentence() string {
	return v.Reason + " " + v.Action + ", or choose another ref."
}

// plainMessage is the refusal as text for a notice or JSON error.
func (e *runRefusal) plainMessage(repoName string, isAdmin bool) string {
	return "Run not started: " + e.view(repoName, isAdmin).sentence()
}

// view words the refusal for a person: admins get the link to add or edit
// the rule, everyone else is told to ask an admin.
func (e *runRefusal) view(repoName string, isAdmin bool) runRefusalView {
	v := runRefusalView{Reason: e.Reason}
	if e.Rule == nil {
		ref := fmt.Sprintf("%s \u201c%s\u201d", e.Kind, e.Name)
		if isAdmin {
			v.Action = "Add a rule for " + ref
			v.ActionURL = ruleLink(repoName, "rule-new", e.Kind, e.Name)
		} else {
			v.Action = "Ask an admin to add a rule for " + ref
		}
		return v
	}
	ref := fmt.Sprintf("%s \u201c%s\u201d", e.Rule.Kind, e.Rule.Pattern)
	if isAdmin {
		v.Action = "Edit the rule for " + ref
		v.ActionURL = ruleLink(repoName, "rule-edit", e.Rule.Kind, e.Rule.Pattern)
	} else {
		v.Action = "Ask an admin to change the rule for " + ref
	}
	return v
}

// ruleLink is the settings address that opens the rule for a branch or
// tag, new or being edited, with kind and pattern filled in.
func ruleLink(repoName, dialog string, kind git.Kind, pattern string) string {
	q := url.Values{"tab": {"rules"}, "dialog": {dialog}, "kind": {string(kind)}, "pattern": {pattern}}
	return "/" + repoName + "/settings?" + q.Encode()
}

// startRun starts a run by hand. Running a ref's pipeline needs the same
// permission as pushing to that ref.
func (a *App) startRun(w http.ResponseWriter, r *http.Request, repo *reposvc.Repo, commit string, kind git.Kind, name string) error {
	person := personFrom(r)
	decision, err := a.mayRun(r, repo, kind, name, "run it")
	if err != nil {
		return err
	}
	gitRepo, err := a.repos.Open(repo)
	if err != nil {
		return err
	}
	data, problem, err := ci.LoadPipeline(r.Context(), gitRepo, commit)
	if err != nil {
		return err
	}
	if status, reason := ci.Preview(ci.CreateParams{
		RepoID: repo.ID, Commit: commit, RefKind: kind, RefName: name,
		Trigger: ci.TriggerManual, PersonID: person.ID, Decision: decision,
		Pipeline: data, PipelineProblem: problem,
	}); status == ci.StatusFailed {
		// A missing or invalid pipeline is still recorded as a failed run:
		// the person needs the record and the push path reports the same
		// reason. Only a rule/decision failure is refused before creation.
		if _, parseErr := ci.Parse(data); parseErr == nil {
			return &runRefusal{Reason: reason, Kind: kind, Name: name, Rule: decision.MatchedRule}
		}
	}
	run, err := a.ci.Start(r.Context(), ci.StartParams{
		RepoID: repo.ID, Git: gitRepo, Commit: commit, RefKind: kind, RefName: name,
		PersonID: person.ID, TokenName: tokenName(r), Decision: decision,
	})
	if err != nil {
		return err
	}
	if wantsJSON(r) {
		w.Header().Set("Location", a.cfg.PublicURL+runPath(repo.Name, run.Number))
		return a.writeRun(w, r, repo, run.Number, http.StatusCreated)
	}
	kindOfFlash, message := flashSuccess, fmt.Sprintf("Started run #%d.", run.Number)
	if run.Status != ci.StatusQueued {
		kindOfFlash, message = flashInfo, fmt.Sprintf("Run #%d %s at once: %s", run.Number, run.Status, run.Reason)
	}
	a.redirect(w, r, runPath(repo.Name, run.Number), kindOfFlash, message)
	return nil
}

// RunSummary is a run as JSON, without its steps: what GET /{repo}/runs
// lists. Fields are only ever added.
type RunSummary struct {
	// ID is what a "change" event from /events?repo= carries.
	ID         string     `json:"id"`
	Repository string     `json:"repository"`
	Number     int64      `json:"number"`
	Status     ci.Status  `json:"status"`
	Reason     string     `json:"reason"`
	Trigger    ci.Trigger `json:"trigger"`
	RefKind    git.Kind   `json:"ref_kind"`
	RefName    string     `json:"ref_name"`
	Commit     string     `json:"commit"`
	Target     string     `json:"target"`
	// Deployed is whether the run's deploy step shipped to its target.
	Deployed  bool   `json:"deployed"`
	StartedBy string `json:"started_by"`
	// Token names the access token the run was started with, if any.
	Token      string     `json:"token"`
	QueuedAt   time.Time  `json:"queued_at"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	URL        string     `json:"url"`
}

// Run is one run as JSON, with its steps: what GET /{repo}/runs/{n}
// answers, and what starting, running again or cancelling a run returns.
type Run struct {
	RunSummary
	Version         string `json:"version"`
	CancelRequested bool   `json:"cancel_requested"`
	// Waiting is why a queued run is not starting yet, as the Run page says
	// it; empty when it is only waiting its turn.
	Waiting string `json:"waiting"`
	// Waited is what held a run that has since started, as a clause; empty
	// for one that started promptly.
	Waited string `json:"waited"`
	Steps  []Step `json:"steps"`
}

// Step is one step of a run.
type Step struct {
	ID         string        `json:"id"`
	Index      int           `json:"index"`
	Name       string        `json:"name"`
	Type       ci.StepKind   `json:"type"`
	Status     ci.StepStatus `json:"status"`
	ExitCode   *int          `json:"exit_code"`
	StartedAt  *time.Time    `json:"started_at"`
	FinishedAt *time.Time    `json:"finished_at"`
	// LogsExpired is set once retention has removed the step's output.
	LogsExpired bool `json:"logs_expired"`
	// LogURL is the step's whole output as plain text.
	LogURL string `json:"log_url"`
}

// RunList is one page of a repository's runs, newest first.
type RunList struct {
	Runs []RunSummary `json:"runs"`
	// Next is the address of the next, older page; empty on the last.
	Next string `json:"next"`
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func (a *App) runSummaryJSON(s ci.Summary) RunSummary {
	return RunSummary{
		ID: s.ID, Repository: s.RepoName, Number: s.Number, Status: s.Status, Reason: s.Reason,
		Trigger: s.Trigger, RefKind: s.RefKind, RefName: s.RefName, Commit: s.Commit, Target: s.Target,
		Deployed: s.Deployed, StartedBy: s.Actor, Token: s.Token,
		QueuedAt: s.QueuedAt.UTC(), StartedAt: utc(s.StartedAt), FinishedAt: utc(s.FinishedAt),
		URL: a.cfg.PublicURL + runPath(s.RepoName, s.Number),
	}
}

func (a *App) runListJSON(page runsPage) RunList {
	out := RunList{Runs: make([]RunSummary, 0, len(page.Runs))}
	for _, s := range page.Runs {
		out.Runs = append(out.Runs, a.runSummaryJSON(s))
	}
	if older := page.OlderURL(); older != "" {
		out.Next = a.cfg.PublicURL + older
	}
	return out
}

func (a *App) runJSON(repo *reposvc.Repo, run *ci.RunDetail, block *ci.Blocker) Run {
	out := Run{RunSummary: a.runSummaryJSON(run.Summary), Version: run.Version, CancelRequested: run.CancelRequested, Steps: []Step{}}
	if block != nil {
		out.Waiting = block.Message()
	}
	if run.Waited() > 0 {
		out.Waited = run.WaitReason
	}
	for _, st := range run.Steps {
		out.Steps = append(out.Steps, Step{
			ID: st.ID, Index: st.Index, Name: st.Name, Type: st.Type, Status: st.Status, ExitCode: st.ExitCode,
			StartedAt: utc(st.StartedAt), FinishedAt: utc(st.FinishedAt), LogsExpired: st.LogsExpiredAt != nil,
			LogURL: fmt.Sprintf("%s%s/log?step=%d", a.cfg.PublicURL, runPath(repo.Name, run.Number), st.Index),
		})
	}
	return out
}

// writeRun answers a JSON request with run number as it is now.
func (a *App) writeRun(w http.ResponseWriter, r *http.Request, repo *reposvc.Repo, number int64, status int) error {
	run, err := a.ci.Run(r.Context(), repo.ID, number)
	if err != nil {
		return err
	}
	block, err := a.heldBy(r.Context(), run)
	if err != nil {
		return err
	}
	writeJSON(w, status, a.runJSON(repo, run, block))
	return nil
}

// heldBy is why a queued run is not starting, or nil when it is not
// queued or only waiting its turn.
func (a *App) heldBy(ctx context.Context, run *ci.RunDetail) (*ci.Blocker, error) {
	if run.Status != ci.StatusQueued {
		return nil, nil
	}
	return a.ci.QueuedBlock(ctx, run.ID)
}
