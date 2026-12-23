package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/mmrzaf/gitman/internal/apperr"
	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
)

// deploymentsPageSize is how many deployments of a target one page lists.
const deploymentsPageSize = 30

// deploymentRow is one deployment in a target's history.
type deploymentRow struct {
	ci.Deployment
	Subject string
	// Live is whether this is what the target runs now.
	Live bool
	// Previous marks the deployment a rollback would normally return to:
	// the latest one of another commit that nothing failed after.
	Previous bool
	// CanDeploy is whether the signed-in person may deploy it again.
	CanDeploy bool
}

// deploymentsPage is /{repo}/deployments: everything one target has run,
// newest first, and the way back to any of it.
type deploymentsPage struct {
	repoFrame
	// Live is what each target runs now, for choosing between targets.
	Live []targetView
	// Target is the target whose history is shown, and Current what it runs;
	// nil when nothing has been deployed.
	Current *targetView
	Rows    []deploymentRow
	Skip    int
	More    bool
	// Previous is the deployment to go back to when what is live did not
	// end well; nil when there is none this person may deploy.
	Previous *deploymentRow
}

// LiveEvents keeps the history current.
func (p deploymentsPage) LiveEvents() string { return "/events?repo=" + p.Repo.ID }

// PageURL is the page of the shown target's history after the first skip.
func (p deploymentsPage) PageURL(skip int) string {
	return deploymentsURL(p.Repo.Name, p.Current.Target, max(skip, 0))
}

func (p deploymentsPage) NewerURL() string { return p.PageURL(p.Skip - deploymentsPageSize) }
func (p deploymentsPage) OlderURL() string { return p.PageURL(p.Skip + deploymentsPageSize) }

// targetURL is where a target's history is.
func targetURL(repoName, target string) string { return deploymentsURL(repoName, target, 0) }

func deploymentsURL(repoName, target string, skip int) string {
	q := url.Values{"target": {target}}
	if skip > 0 {
		q.Set("skip", strconv.Itoa(skip))
	}
	return "/" + repoName + "/deployments?" + q.Encode()
}

func (a *App) deployments(w http.ResponseWriter, r *http.Request) error {
	repo, err := a.repoByName(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	page := deploymentsPage{repoFrame: repoFrame{Repo: repo, Section: "deployments"}}
	live, err := a.ci.LiveForRepo(ctx, repo.ID)
	if err != nil {
		return err
	}
	indexed, err := a.repos.ListRefs(ctx, repo.ID)
	if err != nil {
		return err
	}
	gitRepo, err := a.repos.Open(repo)
	if err != nil {
		return err
	}
	page.Live = targetViews(repo.Name, live, compareDeploymentTargets(ctx, gitRepo, indexed, live))
	wanted := r.URL.Query().Get("target")
	for i := range page.Live {
		if page.Live[i].Target == wanted || wanted == "" && i == 0 {
			page.Current = &page.Live[i]
		}
	}
	if page.Current == nil {
		if wanted != "" {
			return notFound("Nothing has been deployed to %q from %s.", wanted, repo.Name)
		}
		if wantsJSON(r) {
			writeJSON(w, http.StatusOK, DeploymentList{Deployments: []Deployment{}})
			return nil
		}
		a.render(w, r, http.StatusOK, "deployments", "Deployments · "+repo.Name, page)
		return nil
	}

	if skip, err := strconv.Atoi(r.URL.Query().Get("skip")); err == nil {
		page.Skip = max(skip, 0)
	}
	history, err := a.ci.DeploymentsOfTarget(ctx, repo.ID, page.Current.Target, page.Skip, deploymentsPageSize+1)
	if err != nil {
		return err
	}
	if page.More = len(history) > deploymentsPageSize; page.More {
		history = history[:deploymentsPageSize]
	}
	previous, err := a.ci.PreviousForRepo(ctx, repo.ID)
	if err != nil {
		return err
	}
	rules, err := a.repos.ListRules(ctx, repo.ID)
	if err != nil {
		return err
	}
	person := personFrom(r)
	describe := func(d ci.Deployment) (deploymentRow, error) {
		decision := reposvc.Evaluate(rules, d.SourceKind, d.SourceName, person.ID, person.IsAdmin, repo.DefaultPushPolicy, repo.DefaultPushPeople)
		row := deploymentRow{Deployment: d, Live: d.ID == page.Current.ID, Previous: d.ID == previous[d.Target].ID}
		row.CanDeploy = d.SourceName != "" && decision.CanPush && decision.AllowDeploy
		commit, err := gitRepo.Commit(ctx, d.Commit)
		switch {
		case errors.Is(err, git.ErrNotFound):
			row.CanDeploy = false
		case err != nil:
			return row, err
		default:
			row.Subject = commit.Subject
		}
		return row, nil
	}
	for _, d := range history {
		row, err := describe(d)
		if err != nil {
			return err
		}
		page.Rows = append(page.Rows, row)
	}
	if back, ok := previous[page.Current.Target]; ok && page.Current.Warning() != "" {
		row, err := describe(back)
		if err != nil {
			return err
		}
		if row.CanDeploy {
			page.Previous = &row
		}
	}
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, a.deploymentListJSON(page))
		return nil
	}
	a.render(w, r, http.StatusOK, "deployments", page.Current.Target+" · "+repo.Name, page)
	return nil
}

// deployAgain runs the whole pipeline of an earlier deployment's commit and
// ref, as "Run again" does for its run. It works from the deployment, which
// outlives its run.
func (a *App) deployAgain(w http.ResponseWriter, r *http.Request) error {
	repo, err := a.repoByName(r)
	if err != nil {
		return err
	}
	d, err := a.ci.Deployment(r.Context(), repo.ID, r.PathValue("id"))
	if errors.Is(err, postgres.ErrNotFound) {
		return notFound("%s has no such deployment.", repo.Name)
	}
	if err != nil {
		return err
	}
	if d.SourceName == "" {
		return apperr.New(apperr.KindInvalid, "The branch or tag this deployment came from was not recorded, so it cannot be deployed again from here.")
	}
	err = a.startRun(w, r, repo, d.Commit, d.SourceKind, d.SourceName)
	var refusal *runRefusal
	if errors.As(err, &refusal) {
		message := refusal.plainMessage(repo.Name, personFrom(r).IsAdmin)
		if wantsJSON(r) {
			return apperr.New(apperr.KindInvalid, message)
		}
		a.redirect(w, r, targetURL(repo.Name, d.Target), flashError, message)
		return nil
	}
	return err
}

// targetModelView is what the "deployed-…" partials show of one target.
type targetModelView struct {
	Repo string
	targetView
}

func targetModel(repoName string, view targetView) targetModelView {
	return targetModelView{Repo: repoName, targetView: view}
}

// deployAgainView is the button that deploys an earlier version again.
type deployAgainView struct {
	Repo string
	deploymentRow
	// Primary is whether it is the page's main action.
	Primary bool
}

func deployAgainModel(repoName string, row deploymentRow, primary bool) deployAgainView {
	return deployAgainView{Repo: repoName, deploymentRow: row, Primary: primary}
}

// Name is the version as people refer to it: its tag, or its short commit.
func (d deploymentRow) Name() string { return versionName(d.Deployment) }

func versionName(d ci.Deployment) string {
	if ownVersion(d.Version, d.Commit) {
		return d.Version
	}
	return shortHash(d.Commit)
}

// Deployment is one shipped version as JSON. Fields are only ever added.
type Deployment struct {
	ID         string   `json:"id"`
	Target     string   `json:"target"`
	Version    string   `json:"version"`
	Commit     string   `json:"commit"`
	SourceKind git.Kind `json:"source_kind"`
	SourceName string   `json:"source_name"`
	// Outcome is how the run went after its deploy step: running, passed,
	// failed or cancelled. It is empty when that was never recorded.
	Outcome ci.DeployOutcome `json:"outcome"`
	Live    bool             `json:"live"`
	// RunNumber is 0 when retention has removed the run that deployed it.
	RunNumber  int64     `json:"run_number"`
	DeployedBy string    `json:"deployed_by"`
	DeployedAt time.Time `json:"deployed_at"`
}

// DeploymentList is one page of a target's deployments, newest first.
type DeploymentList struct {
	Deployments []Deployment `json:"deployments"`
	// Next is the address of the next, older page; empty on the last.
	Next string `json:"next"`
}

func (a *App) deploymentListJSON(page deploymentsPage) DeploymentList {
	out := DeploymentList{Deployments: make([]Deployment, 0, len(page.Rows))}
	for _, d := range page.Rows {
		out.Deployments = append(out.Deployments, Deployment{
			ID: d.ID, Target: d.Target, Version: d.Version, Commit: d.Commit,
			SourceKind: d.SourceKind, SourceName: d.SourceName, Outcome: d.Outcome, Live: d.Live,
			RunNumber: d.RunNumber, DeployedBy: d.Person, DeployedAt: d.At.UTC(),
		})
	}
	if page.More {
		out.Next = a.cfg.PublicURL + page.OlderURL()
	}
	return out
}

// targetViews sets each live deployment beside its comparison.
func targetViews(repoName string, live []ci.Deployment, comparisons map[string]commitComparison) []targetView {
	views := make([]targetView, 0, len(live))
	for _, d := range live {
		view := targetView{Deployment: d, Comparison: comparisons[d.Target]}
		if d.FollowsName != "" && !slices.Contains([]string{"unknown", "equal", "missing_ref"}, view.Comparison.State) {
			view.SinceURL = compareURL(repoName, d.Commit, d.FollowsName)
		}
		views = append(views, view)
	}
	return views
}
