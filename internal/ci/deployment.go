// deployment.go describes what has shipped where. A deployment is
// recorded when a run with a target passes; it is never changed or
// removed afterwards, not even when retention prunes the run that made
// it.

package ci

import (
	"github.com/mmrzaf/gitman/internal/git"
	"time"
)

// Deployment is one shipped version.
type Deployment struct {
	RepoID  string
	Target  string
	Version string
	Commit  string
	// SourceKind and SourceName identify the ref that ran the deployment.
	// They remain available after the originating run is pruned.
	SourceKind git.Kind
	SourceName string
	// FollowsKind and FollowsName are the ref the target follows now, what
	// its deployment is compared with: that of the latest admitted run that
	// resolved to the target, or the source when there is none. They are
	// set for a live deployment only.
	FollowsKind git.Kind
	FollowsName string
	// RunNumber is zero when the run that shipped it has since been
	// removed by retention.
	RunNumber int64
	Person    string
	At        time.Time
}
