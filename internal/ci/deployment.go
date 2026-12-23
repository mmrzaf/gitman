// deployment.go describes what has shipped where. A deployment is
// recorded when a run's deploy step succeeds. Only its outcome changes
// after that, once, when the run ends; it stays when retention prunes the
// run that made it.

package ci

import (
	"github.com/mmrzaf/gitman/internal/git"
	"time"
)

// DeployOutcome is how the run that made a deployment ended. The deploy
// step itself succeeded, or there would be no deployment: a failed outcome
// means a later step failed while the version was already live.
type DeployOutcome string

const (
	// OutcomeUnknown is a deployment whose run was pruned before outcomes
	// were recorded.
	OutcomeUnknown   DeployOutcome = ""
	OutcomeRunning   DeployOutcome = "running"
	OutcomePassed    DeployOutcome = "passed"
	OutcomeFailed    DeployOutcome = "failed"
	OutcomeCancelled DeployOutcome = "cancelled"
)

// Deployment is one shipped version.
type Deployment struct {
	ID      string
	RepoID  string
	Target  string
	Version string
	Commit  string
	// SourceKind and SourceName identify the ref that ran the deployment.
	// They remain available after the originating run is pruned.
	SourceKind git.Kind
	SourceName string
	// FollowsKind and FollowsName are the ref the target follows now, what
	// its deployment is compared with: the newest tag the target matches,
	// or the branch of the latest admitted run that resolved to the target,
	// or the source when there is neither. They are set for a live
	// deployment only.
	FollowsKind git.Kind
	FollowsName string
	// RunNumber is zero when the run that shipped it has since been
	// removed by retention.
	RunNumber int64
	Person    string
	At        time.Time
	// Outcome is how the rest of the run went.
	Outcome DeployOutcome

	// pipeline is the pipeline of the latest admitted run that resolved to
	// the target, which says what tags the target matches.
	pipeline []byte
}

// Warning says in a few words what is wrong with a deployment that is in
// place, and is empty when nothing is known to be.
func (d Deployment) Warning() string {
	switch d.Outcome {
	case OutcomeFailed:
		return "Failed after deploy"
	case OutcomeCancelled:
		return "Stopped after deploy"
	}
	return ""
}

// followNewestTag points a live deployment of a target that ships tags at
// the newest tag the target matches. The latest run's own tag would always
// equal what it deployed, and after a rollback would call the older version
// up to date.
func (d *Deployment) followNewestTag(tags []string) {
	if d.FollowsKind != git.KindTag || len(d.pipeline) == 0 {
		return
	}
	cfg, err := Parse(d.pipeline)
	if err != nil {
		return
	}
	target, ok := cfg.Targets[d.Target]
	if !ok || target.Kind != git.KindTag {
		return
	}
	newest := ""
	for _, tag := range tags {
		if git.MatchPattern(target.Pattern, tag) && (newest == "" || git.VersionLess(newest, tag)) {
			newest = tag
		}
	}
	if newest != "" {
		d.FollowsName = newest
	}
}
