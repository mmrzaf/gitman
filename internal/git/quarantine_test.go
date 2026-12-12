package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestProcReceiveRunsAfterGitMigratesTheQuarantine pins the Git behaviour a
// push's completion rests on: receive-pack moves the pushed objects out of
// its quarantine before it runs the proc-receive hook, so the refs and
// receipt Gitman writes there never name an object that a crash could
// leave behind in a quarantine directory.
func TestProcReceiveRunsAfterGitMigratesTheQuarantine(t *testing.T) {
	requireGit(t)
	root := t.TempDir()
	server := filepath.Join(root, "server.git")
	gitCmd(t, root, "init", "--quiet", "--bare", server)
	gitCmd(t, server, "config", "receive.procReceiveRefs", "refs/heads")
	report := filepath.Join(root, "report")
	// The hook records what it sees and refuses the push: the objects'
	// place is what matters, not the ref.
	hook := "#!/bin/sh\n" +
		"{ echo \"quarantine=${GIT_QUARANTINE_PATH:-none}\"; git cat-file -e \"$(cat " + filepath.Join(root, "commit") + ")\" && echo present; } > " + report + " 2>&1\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(server, "hooks", "proc-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	gitCmd(t, root, "init", "--quiet", "--initial-branch=main", work)
	gitCmd(t, work, "commit", "--quiet", "--allow-empty", "-m", "first")
	commit := gitCmd(t, work, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(root, "commit"), []byte(commit), 0o644); err != nil {
		t.Fatal(err)
	}
	push := exec.Command("git", "push", "--quiet", server, "HEAD:refs/heads/main")
	push.Dir = work
	push.Env = baseEnv()
	if out, err := push.CombinedOutput(); err == nil {
		t.Fatalf("the refusing hook let the push through:\n%s", out)
	}

	seen, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("the proc-receive hook did not run: %v", err)
	}
	// Outside the hook's environment, only the main object store is read.
	clean := exec.Command("git", "cat-file", "-e", commit)
	clean.Dir = server
	clean.Env = baseEnv()
	if got := strings.TrimSpace(string(seen)); got != "quarantine=none\npresent" || clean.Run() != nil {
		t.Fatalf("proc-receive ran before the pushed objects left the quarantine: %q", got)
	}
}

// TestRemoveStaleQuarantinesKeepsAPushInFlight: only a quarantine older than
// any push may live is removed; a fresh one, and the object store's own
// directories, are kept.
func TestRemoveStaleQuarantinesKeepsAPushInFlight(t *testing.T) {
	f := newFixture(t)
	objects := filepath.Join(f.repo.path, "objects")
	for _, name := range []string{"incoming-abandoned/pack", "incoming-inflight/pack"} {
		if err := os.MkdirAll(filepath.Join(objects, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	old := now.Add(-staleQuarantineAge - time.Minute)
	if err := os.Chtimes(filepath.Join(objects, "incoming-abandoned"), old, old); err != nil {
		t.Fatal(err)
	}
	removed, err := f.repo.RemoveStaleQuarantines(now)
	if err != nil || removed != 1 {
		t.Fatalf("RemoveStaleQuarantines = %d, %v", removed, err)
	}
	for name, want := range map[string]bool{"incoming-abandoned": false, "incoming-inflight": true, "pack": true, "info": true} {
		if _, err := os.Stat(filepath.Join(objects, name)); (err == nil) != want {
			t.Errorf("%s present = %v, want %v", name, err == nil, want)
		}
	}
}
