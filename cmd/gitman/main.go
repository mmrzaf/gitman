// Command gitman is Gitman's single binary: it runs the web process, the
// worker, the Git push hooks, and the admin CLI, selected by its first
// argument.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"syscall"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

type command struct {
	summary string
	run     func(args []string) error
}

var commands = map[string]command{
	"restore": {summary: "restore and verify a backup into an empty installation", run: runRestore},
	"version": {
		summary: "print the Gitman version",
		run:     runVersion,
	},
	"check": {
		summary: "validate a .gitman.yml pipeline file",
		run:     runCheck,
	},
	"worker": {
		summary: "run the worker process (claims and runs pipelines)",
		run:     runWorker,
	},
	"web": {
		summary: "run the web process (Git over HTTP and the web interface)",
		run:     runWeb,
	},
	"admin": {
		summary: "manage people, tokens, repositories and rules",
		run:     runAdmin,
	},
	"hook": {
		summary: "run a Git hook (started by Git, not by hand)",
		run:     runHook,
	},
	"doctor": {
		summary: "check a live installation without changing it",
		run:     runDoctor,
	},
	"status": {summary: "show what is live on each target of this checkout's repository", run: runStatus},
	"runs":   {summary: "list this checkout's repository's recent runs", run: runRuns},
	"wait":   {summary: "wait for a run, or for the runs of HEAD's commit", run: runWait},
	"log":    {summary: "print a run's output", run: runLog},
	"run":    {summary: "start, re-run or cancel a run, and wait for it", run: runRun},
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	name := os.Args[1]
	cmd, ok := commands[name]
	if !ok {
		fmt.Fprintf(os.Stderr, "gitman: unknown command %q\n\n", name)
		printUsage()
		os.Exit(1)
	}

	if err := cmd.run(os.Args[2:]); err != nil {
		os.Exit(report(err, os.Stderr))
	}
}

// report prints a command's error, unless the command has already said
// what went wrong, and returns the process's exit code: an exitError's
// own, or 1.
func report(err error, stderr io.Writer) int {
	code := 1
	var exit *exitError
	if errors.As(err, &exit) {
		code, err = exit.code, exit.err
	}
	if err != nil {
		fmt.Fprintf(stderr, "gitman: %v\n", err)
	}
	return code
}

func printUsage() {
	fmt.Fprintln(os.Stderr, "usage: gitman <command> [arguments]")
	fmt.Fprintln(os.Stderr, "\ncommands:")

	names := make([]string, 0, len(commands))
	for name := range commands {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		fmt.Fprintf(os.Stderr, "  %-10s %s\n", name, commands[name].summary)
	}
}

// signalContext is done at the first SIGINT or SIGTERM, when a graceful
// shutdown begins. From then on it no longer catches them, so a second
// Ctrl+C ends the process at once instead of being ignored while the
// shutdown runs.
func signalContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	return ctx, stop
}
