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
	os.Exit(dispatch(os.Args[1:], os.Stdout, os.Stderr))
}

// dispatch runs the command args name and returns the exit code. Asked
// for help, the usage is the answer and goes to stdout; given no command
// or an unknown one, it is the error and goes to stderr.
func dispatch(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 1
	}

	name := args[0]
	if name == "-h" || name == "--help" {
		printUsage(stdout)
		return 0
	}
	cmd, ok := commands[name]
	if !ok {
		fmt.Fprintf(stderr, "gitman: unknown command %q\n\n", name)
		printUsage(stderr)
		return 1
	}

	if err := cmd.run(args[1:]); err != nil {
		return report(err, stderr)
	}
	return 0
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

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: gitman <command> [arguments]")
	fmt.Fprintln(w, "\ncommands:")

	names := make([]string, 0, len(commands))
	for name := range commands {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		fmt.Fprintf(w, "  %-10s %s\n", name, commands[name].summary)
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
