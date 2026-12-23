package main

import (
	"bytes"
	"context"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestVersionCommandIsRegistered(t *testing.T) {
	if _, ok := commands["version"]; !ok {
		t.Fatal("expected a \"version\" command to be registered")
	}
}

func TestRunVersionSucceeds(t *testing.T) {
	if err := runVersion(nil); err != nil {
		t.Fatalf("runVersion: %v", err)
	}
}

// TestHelpIsAnAnswerAndAMissingCommandAnError: asking for help prints the
// usage on stdout and succeeds; no command or an unknown one prints it on
// stderr and fails.
func TestHelpIsAnAnswerAndAMissingCommandAnError(t *testing.T) {
	for _, testcase := range []struct {
		args     []string
		code     int
		toStdout bool
	}{
		{[]string{"--help"}, 0, true},
		{[]string{"-h"}, 0, true},
		{nil, 1, false},
		{[]string{"deploy"}, 1, false},
	} {
		var stdout, stderr bytes.Buffer
		code := dispatch(testcase.args, &stdout, &stderr)
		usage, other := stdout.String(), stderr.String()
		if !testcase.toStdout {
			usage, other = other, usage
		}
		if code != testcase.code || !strings.Contains(usage, "usage: gitman <command>") || other != "" {
			t.Errorf("gitman %q: exit %d, stdout %q, stderr %q", testcase.args, code, stdout.String(), stderr.String())
		}
	}
}

// TestHelpWorksEverywhere: every command, and every group and action of
// admin, answers --help on stdout and succeeds without any configuration.
func TestHelpWorksEverywhere(t *testing.T) {
	t.Setenv("GITMAN_DATABASE_URL", "")
	ask := func(want string, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := dispatch(append(args, "--help"), &stdout, &stderr); code != 0 || !strings.HasPrefix(stdout.String(), want) || stderr.Len() > 0 {
			t.Errorf("gitman %q --help: exit %d\nstdout: %s\nstderr: %s", args, code, stdout.String(), stderr.String())
		}
	}
	for name, cmd := range commands {
		if !cmd.help {
			ask("usage: gitman "+name, name)
		}
	}
	ask("usage: gitman admin <group>", "admin")
	ask("usage: gitman admin migrate", "admin", "migrate")
	for group, actions := range adminGroups {
		ask("usage: gitman admin "+group+" <action>", "admin", group)
		for name, action := range actions {
			if action.about == "" {
				t.Errorf("admin %s %s does not say what it does", group, name)
			}
			ask("usage: gitman admin "+group+" "+name, "admin", group, name)
		}
	}
	ask("usage: gitman admin person add", "admin", "person", "add", "--admin")
}

// TestAValueThatLooksLikeHelpIsAValue: what follows the flags is what the
// person means to store or name.
func TestAValueThatLooksLikeHelpIsAValue(t *testing.T) {
	if err := adminHelp([]string{"variable", "set", "GREETING", "--help"}); err != nil {
		t.Errorf("a value was taken for a question: %v", err)
	}
}

func TestAdminMistakesNameWhatWasWrong(t *testing.T) {
	for want, args := range map[string][]string{
		`unknown admin group "people"`:   {"admin", "people"},
		`unknown action "remove"`:        {"admin", "person", "remove"},
		"usage: gitman admin person <ac": {"admin", "person"},
	} {
		var stdout, stderr bytes.Buffer
		if code := dispatch(args, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), want) || stdout.Len() > 0 {
			t.Errorf("gitman %q: exit %d, stdout %q, stderr %q", args, code, stdout.String(), stderr.String())
		}
	}
}

// TestCompletionOffersTheFlagsThereAre holds the completion's list of
// flags to what each command's own help says.
func TestCompletionOffersTheFlagsThereAre(t *testing.T) {
	flags := regexp.MustCompile(`(?m)^  -(\S+)`)
	for name, verb := range verbs {
		var out bytes.Buffer
		_ = verb(&terminal{out: &out, errOut: &out}, context.Background(), []string{"--help"})
		var got []string
		for _, m := range flags.FindAllStringSubmatch(out.String(), -1) {
			got = append(got, "--"+m[1])
		}
		if !slices.Equal(got, verbOptions[name]) {
			t.Errorf("gitman %s takes %q, completion offers %q", name, got, verbOptions[name])
		}
	}
}

// TestCompletionQuotesRefNames: a branch is named by whoever pushed it,
// and completing it must neither run nor paste what the name holds.
func TestCompletionQuotesRefNames(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not available")
	}
	cmd := exec.Command(bash, "-c", bashCompletion()+`
git() { printf '%s\n' 'x$(touch${IFS}pwned)' main; }
complete_() { COMP_WORDS=("$@"); COMP_CWORD=$(($#-1)); _gitman; printf '%s\n' "${COMPREPLY[@]}"; }
complete_ gitman run x
complete_ gitman runs --status can
complete_ gitman admin person re
ls`)
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	if want := "x\\$\\(touch\\$\\{IFS\\}pwned\\)\ncancelled\nreset-password\nrevoke-all\n"; err != nil || string(out) != want {
		t.Errorf("completions = %q, %v, want %q", out, err, want)
	}
}
