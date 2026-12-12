package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const InternalRefs = "refs/gitman/"

type RefChange struct{ Ref, Old, New string }

// CheckRefChanges checks exact object identities, including annotated tag objects.
// Callers hold the repository mutation lock until application finishes.
// validateRefChanges rejects malformed or contradictory transactions before a
// durable intent or receipt is written. The public push validator supplies
// human-readable reasons; this is a second invariant at the Git boundary.
func validateRefChanges(changes []RefChange) error {
	seen := make(map[string]bool, len(changes))
	for _, change := range changes {
		_, name, ok := SplitFullName(change.Ref)
		if !ok || ValidateName(name) != nil || !IsHash(change.Old) || !IsHash(change.New) || len(change.Old) != len(change.New) || change.Old == change.New {
			return fmt.Errorf("invalid ref change %q", change.Ref)
		}
		if seen[change.Ref] {
			return fmt.Errorf("duplicate ref change %q", change.Ref)
		}
		seen[change.Ref] = true
	}
	return nil
}

func (r *Repo) CheckRefChanges(ctx context.Context, changes []RefChange) error {
	if err := validateRefChanges(changes); err != nil {
		return err
	}
	for _, change := range changes {
		kind, name, _ := SplitFullName(change.Ref)
		current, err := r.RefOID(ctx, kind, name)
		if errors.Is(err, ErrNotFound) && IsZeroHash(change.Old) {
			continue
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err != nil || current != change.Old {
			return fmt.Errorf("%s: %w", change.Ref, ErrRefMoved)
		}
	}
	return nil
}

// ApplyOperation changes public refs, pins every retained commit and installs a
// receipt in one Git ref transaction. The receipt distinguishes an applied intent
// from an intent that never changed Git after the process or DB connection dies.
func (r *Repo) ApplyOperation(ctx context.Context, operationID string, changes []RefChange, commits []string, payload []byte) error {
	if !repoIDPattern.MatchString(operationID) {
		return fmt.Errorf("invalid operation ID")
	}
	if err := validateRefChanges(changes); err != nil {
		return err
	}
	for _, commit := range commits {
		if !IsHash(commit) || IsZeroHash(commit) {
			return fmt.Errorf("invalid retained commit")
		}
	}
	opts := r.opts()
	opts.stdin = bytes.NewReader(payload)
	out, err := run(ctx, opts, "hash-object", "-w", "--stdin")
	if err != nil {
		return err
	}
	receipt := strings.TrimSpace(string(out))
	if !IsHash(receipt) {
		return fmt.Errorf("invalid receipt hash")
	}
	var input strings.Builder
	input.WriteString("start\n")
	for _, c := range changes {
		kind, name, ok := SplitFullName(c.Ref)
		if !ok || ValidateName(name) != nil || FullName(kind, name) != c.Ref || !IsHash(c.Old) || !IsHash(c.New) {
			return fmt.Errorf("invalid ref change")
		}
		if IsZeroHash(c.New) {
			fmt.Fprintf(&input, "delete %s %s\n", c.Ref, c.Old)
		} else {
			fmt.Fprintf(&input, "update %s %s %s\n", c.Ref, c.New, c.Old)
		}
	}
	seen := map[string]bool{}
	for _, commit := range commits {
		if !IsHash(commit) || IsZeroHash(commit) {
			return fmt.Errorf("invalid retained commit")
		}
		if !seen[commit] {
			fmt.Fprintf(&input, "update %spins/%s %s\n", InternalRefs, commit, commit)
			seen[commit] = true
		}
	}
	fmt.Fprintf(&input, "create %soperations/%s %s\n", InternalRefs, operationID, receipt)
	input.WriteString("prepare\ncommit\n")
	opts = r.opts()
	opts.stdin = strings.NewReader(input.String())
	_, err = run(ctx, opts, "update-ref", "--stdin")
	return err
}

func (r *Repo) OperationApplied(ctx context.Context, operationID string, payload []byte) (bool, error) {
	if !repoIDPattern.MatchString(operationID) {
		return false, fmt.Errorf("invalid operation ID")
	}
	out, err := run(ctx, r.opts(), "rev-parse", "--verify", "--quiet", InternalRefs+"operations/"+operationID)
	if exitCode(err) == 1 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	opts := r.opts()
	opts.stdin = bytes.NewReader(payload)
	want, err := run(ctx, opts, "hash-object", "--stdin")
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(out)) != strings.TrimSpace(string(want)) {
		return false, fmt.Errorf("operation receipt does not match durable intent")
	}
	return true, nil
}

// PinCommit makes manually selected historical commits survive ref deletion/GC.
func (r *Repo) PinCommit(ctx context.Context, commit string) error {
	if !IsHash(commit) || IsZeroHash(commit) {
		return fmt.Errorf("invalid retained commit")
	}
	if _, err := r.ResolveCommit(ctx, commit); err != nil {
		return err
	}
	_, err := run(ctx, r.opts(), "update-ref", InternalRefs+"pins/"+commit, commit)
	return err
}

func (r *Repo) CheckIntegrity(ctx context.Context) error {
	_, err := run(ctx, r.opts(), "fsck", "--full", "--no-dangling")
	return err
}

// ReconcilePins runs under the repository mutation lock. It only moves
// refs; AutoGC runs afterwards without the lock, so a garbage collection
// cannot make a push wait for the mutation lock.
func (r *Repo) ReconcilePins(ctx context.Context, objects, operations []string) error {
	wanted := map[string]bool{}
	var input strings.Builder
	for _, hash := range objects {
		if !IsHash(hash) || IsZeroHash(hash) {
			continue
		}
		ref := InternalRefs + "pins/" + hash
		if !wanted[ref] {
			fmt.Fprintf(&input, "update %s %s\n", ref, hash)
			wanted[ref] = true
		}
	}
	for _, op := range operations {
		if !repoIDPattern.MatchString(op) {
			return fmt.Errorf("invalid retained operation")
		}
		wanted[InternalRefs+"operations/"+op] = true
	}
	out, err := run(ctx, r.opts(), "for-each-ref", "--format=%(refname)", InternalRefs)
	if err != nil {
		return err
	}
	for _, ref := range strings.Fields(string(out)) {
		if !wanted[ref] {
			fmt.Fprintf(&input, "delete %s\n", ref)
		}
	}
	if input.Len() > 0 {
		opts := r.opts()
		opts.stdin = strings.NewReader("start\n" + input.String() + "prepare\ncommit\n")
		if _, err := run(ctx, opts, "update-ref", "--stdin"); err != nil {
			return err
		}
	}
	return nil
}

// AutoGC lets Git repack when it decides the repository has grown enough.
// It is separate from ReconcilePins: the caller decides
// whether to take the repository mutation lock. Retention takes it, so a
// repack never runs while a push writes its refs and receipt; a push that
// arrives during a repack waits for it, while one already holding the lock
// makes the repack skip this pass. A push's objects leave Git's quarantine
// before Gitman's hook runs, and gc keeps unreachable objects for its
// prune expiry, so objects not yet referenced are not lost either way.
func (r *Repo) AutoGC(ctx context.Context) error {
	opts := r.opts()
	// A repack gets the same long budget as an explicit gc. The default
	// two-minute command timeout kills it on exactly the large repositories
	// automatic GC exists to protect.
	opts.timeout = gcTimeout
	_, err := run(ctx, opts, "gc", "--auto")
	return err
}

// staleQuarantineAge is how old an abandoned receive-pack quarantine
// directory must be before it is removed. A push's request has an hour;
// a day leaves no doubt that the receive-pack that made it is gone.
const staleQuarantineAge = 24 * time.Hour

// RemoveStaleQuarantines removes the incoming-* directories receive-pack
// leaves in the object store when it is killed before it can move or
// discard a push's objects. Git itself never removes them. The caller
// holds the repository mutation lock.
func (r *Repo) RemoveStaleQuarantines(now time.Time) (int, error) {
	objects := filepath.Join(r.path, "objects")
	entries, err := os.ReadDir(objects)
	if err != nil {
		return 0, fmt.Errorf("read object store: %w", err)
	}
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "incoming-") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return removed, err
		}
		if now.Sub(info.ModTime()) < staleQuarantineAge {
			continue
		}
		if err := os.RemoveAll(filepath.Join(objects, entry.Name())); err != nil {
			return removed, fmt.Errorf("remove stale quarantine: %w", err)
		}
		removed++
	}
	return removed, nil
}
