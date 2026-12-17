package main

import (
	"bytes"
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
