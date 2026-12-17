package auth

import (
	"slices"
	"time"
)

// Amount of randomness behind each kind of secret token: 32 bytes (256
// bits) is far beyond what resisting guessing needs, and an access token
// leaking is at least as damaging as a session cookie leaking.
const (
	sessionTokenBytes = 32
	accessTokenBytes  = 32
	// passwordBytes backs the one-time passwords issued for a new person
	// or a password reset: 18 random bytes, 24 characters.
	passwordBytes = 18
)

// Scope limits what an access token can do, in Git and on runs alike. A
// read token clones, fetches and follows runs: their status, lists, logs
// and live events. A write token also pushes, and starts, re-runs and
// cancels runs of refs its owner may push. Two scopes cover both, because
// starting a run already takes the right to push its ref.
type Scope string

const (
	ScopeRead  Scope = "read"
	ScopeWrite Scope = "write"
)

// Satisfies reports whether a token with this scope satisfies a request
// that needs at least required. A write-scoped token satisfies a
// read-scoped request; the reverse is not true.
func (s Scope) Satisfies(required Scope) bool {
	return s == ScopeWrite || s == required
}

// AccessToken is a credential for Git over HTTP and for the run pages a
// token may reach. Its plain value is shown once, when it is created; only
// its hash is stored.
type AccessToken struct {
	AllRepositories bool
	// Repositories and RepositoryIDs are the selected repositories' names
	// and IDs, both ordered by name; empty when AllRepositories is set.
	Repositories  []string
	RepositoryIDs []string
	ID            string
	PersonID      string
	Name          string
	Scope         Scope
	CreatedAt     time.Time
	ExpiresAt     *time.Time
	LastUsedAt    *time.Time
}

// Reaches reports whether the token may be used on the repository with
// this ID.
func (t *AccessToken) Reaches(repoID string) bool {
	return t.AllRepositories || slices.Contains(t.RepositoryIDs, repoID)
}
