package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/web"
)

// The run verbs: status, deployments, runs, wait, log and run. Each finds the Gitman
// remote of the checkout it runs in (see remote.go).

func runStatus(args []string) error { return verb(args, (*terminal).status) }
func runDeployments(args []string) error {
	return verb(args, (*terminal).deployments)
}
func runRuns(args []string) error { return verb(args, (*terminal).runs) }
func runWait(args []string) error { return verb(args, (*terminal).wait) }
func runLog(args []string) error  { return verb(args, (*terminal).log) }
func runRun(args []string) error  { return verb(args, (*terminal).run) }

func verb(args []string, f func(*terminal, context.Context, []string) error) error {
	ctx, stop := signalContext()
	defer stop()
	return f(newTerminal(), ctx, args)
}

// verbFlags are the flags every run verb takes. Flags may come before,
// between or after the positional arguments, as in "gitman log 12 --step
// test"; everything after "--" is positional.
type verbFlags struct {
	*flag.FlagSet
	remote string
	json   bool
	args   []string
	// out is where help asked for goes; usage after a mistake goes to the
	// flag set's output, standard error.
	out io.Writer
}

func (t *terminal) flags(name, usage, about string, withJSON bool) *verbFlags {
	f := &verbFlags{FlagSet: flag.NewFlagSet(name, flag.ContinueOnError), out: t.out}
	f.SetOutput(t.errOut)
	f.StringVar(&f.remote, "remote", "", "the `name` of the Gitman remote, when the checkout has more than one")
	if withJSON {
		f.BoolVar(&f.json, "json", false, "print the server's JSON instead of lines meant for people")
	}
	f.Usage = func() {
		fmt.Fprintf(f.Output(), "usage: gitman %s %s\n\n%s\n\nflags:\n", name, usage, about)
		f.PrintDefaults()
	}
	return f
}

// parse reads the flags and at most max positional arguments. Help asked
// for is the answer, on standard output; a wrong invocation is a usage
// error on standard error, exit 3.
func (f *verbFlags) parse(args []string, max int) error {
	for {
		var said bytes.Buffer
		errOut := f.Output()
		f.SetOutput(&said)
		err := f.Parse(args)
		f.SetOutput(errOut)
		switch {
		case errors.Is(err, flag.ErrHelp):
			_, _ = said.WriteTo(f.out)
			return &exitError{code: exitPassed}
		case err != nil:
			_, _ = said.WriteTo(errOut)
			return &exitError{code: exitNoAnswer}
		}
		rest := f.Args()
		if len(rest) == 0 {
			break
		}
		if consumed := len(args) - len(rest); consumed > 0 && args[consumed-1] == "--" {
			f.args = append(f.args, rest...)
			break
		}
		f.args = append(f.args, rest[0])
		args = rest[1:]
	}
	if f.NArg() > max {
		f.Usage()
		return &exitError{code: exitNoAnswer}
	}
	return nil
}

// NArg is how many positional arguments there were.
func (f *verbFlags) NArg() int { return len(f.args) }

// Arg is positional argument i, or "" past the last.
func (f *verbFlags) Arg(i int) string {
	if i < len(f.args) {
		return f.args[i]
	}
	return ""
}

// runNumber reads a run number argument.
func (f *verbFlags) runNumber(i int) (int64, error) {
	n, err := strconv.ParseInt(f.Arg(i), 10, 64)
	if err != nil || n < 1 {
		f.Usage()
		return 0, &exitError{code: exitNoAnswer, err: fmt.Errorf("%q is not a run number", f.Arg(i))}
	}
	return n, nil
}

// emit prints v as JSON on stdout.
func (t *terminal) emit(v any) error {
	enc := json.NewEncoder(t.out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (t *terminal) status(ctx context.Context, args []string) error {
	f := t.flags("status", "[--remote NAME] [--json]", "Show what is live on each target of this repository, how its run ended, and how far its ref is ahead.", true)
	if err := f.parse(args, 0); err != nil {
		return err
	}
	s, err := t.connect(ctx, f.remote)
	if err != nil {
		return err
	}
	var repo web.Repository
	if err := s.get(ctx, s.repoPath(""), &repo); err != nil {
		return err
	}
	if f.json {
		return t.emit(repo)
	}
	if len(repo.Targets) == 0 {
		fmt.Fprintf(t.out, "Nothing has been deployed from %s.\n", repo.Name)
		return nil
	}
	w := tabwriter.NewWriter(t.out, 0, 2, 2, ' ', 0)
	for _, d := range repo.Targets {
		fmt.Fprintf(w, "%s\t%s\t%s\tfrom %s %s\t%s\t%s\t%s\t%s\n", d.Target, ownVersion(d.Version, d.Commit), short(d.Commit),
			d.SourceKind, d.SourceName, deployingRun(d.RunNumber, d.Outcome), orDash(d.DeployedBy), ago(d.DeployedAt), compared(d))
	}
	return w.Flush()
}

// ownVersion is a deployed version, unless it is only the commit's own
// hash, which says nothing the commit column does not.
func ownVersion(version, commit string) string {
	if version == "" || strings.HasPrefix(commit, version) {
		return "-"
	}
	return version
}

// deployingRun names the run that deployed a version and how it went
// after that. An outcome that was never recorded is left unsaid.
func deployingRun(number int64, outcome ci.DeployOutcome) string {
	run := "run pruned"
	if number > 0 {
		run = fmt.Sprintf("run #%d", number)
	}
	switch outcome {
	case ci.OutcomePassed:
		return run + " passed"
	case ci.OutcomeFailed:
		return run + " FAILED after deploying"
	case ci.OutcomeCancelled:
		return run + " was STOPPED after deploying"
	case ci.OutcomeRunning:
		return run + " still running"
	}
	return run
}

func (t *terminal) deployments(ctx context.Context, args []string) error {
	f := t.flags("deployments", "[--remote NAME] [--json] [target]",
		"List what a target has run, newest first; the live version is marked with *.\n"+
			"Without a target, the repository's first one. To go back to a version, give its run to gitman run --again.", true)
	if err := f.parse(args, 1); err != nil {
		return err
	}
	s, err := t.connect(ctx, f.remote)
	if err != nil {
		return err
	}
	path := "/deployments"
	if target := f.Arg(0); target != "" {
		path += "?target=" + url.QueryEscape(target)
	}
	var list web.DeploymentList
	if err := s.get(ctx, s.repoPath(path), &list); err != nil {
		return err
	}
	if f.json {
		return t.emit(list)
	}
	if len(list.Deployments) == 0 {
		fmt.Fprintf(t.out, "Nothing has been deployed from %s.\n", s.repo)
		return nil
	}
	w := tabwriter.NewWriter(t.out, 0, 2, 2, ' ', 0)
	for _, d := range list.Deployments {
		mark := " "
		if d.Live {
			mark = "*"
		}
		fmt.Fprintf(w, "%s %s\t%s\t%s\tfrom %s %s\t%s\t%s\t%s\n", mark, d.Target, ownVersion(d.Version, d.Commit), short(d.Commit),
			d.SourceKind, d.SourceName, deployingRun(d.RunNumber, d.Outcome), orDash(d.DeployedBy), ago(d.DeployedAt))
	}
	return w.Flush()
}

// compared says in words how a target's deployment stands against the
// ref it follows.
func compared(d web.Target) string {
	ref := d.FollowsName
	c := d.Comparison
	switch c.State {
	case "equal":
		return "up to date with " + ref
	case "behind":
		return fmt.Sprintf("%s is %s ahead", ref, commits(c.NotDeployed))
	case "ahead":
		return fmt.Sprintf("deployed %s %s lacks", commits(c.NotOnRef), ref)
	case "diverged":
		return fmt.Sprintf("diverged from %s: %s not deployed, %d only deployed", ref, commits(c.NotDeployed), c.NotOnRef)
	case "no_source":
		return "source ref not recorded"
	case "missing_ref":
		return fmt.Sprintf("%s %s no longer exists", d.SourceKind, d.SourceName)
	}
	return "comparison unavailable"
}

func commits(n int) string {
	if n == 1 {
		return "1 commit"
	}
	return fmt.Sprintf("%d commits", n)
}

func (t *terminal) runs(ctx context.Context, args []string) error {
	f := t.flags("runs", "[--remote NAME] [--json] [--status STATUS] [--ref REF] [--target TARGET]",
		"List this repository's recent runs, newest first.", true)
	query := url.Values{}
	filter := func(name, usage string) {
		f.Func(name, usage, func(value string) error { query.Set(name, value); return nil })
	}
	filter("status", "only runs with this `status`: queued, running, passed, failed or cancelled")
	filter("ref", "only runs of this branch or tag (`ref`)")
	filter("target", "only runs for this deployment `target`")
	if err := f.parse(args, 0); err != nil {
		return err
	}
	s, err := t.connect(ctx, f.remote)
	if err != nil {
		return err
	}
	var list web.RunList
	path := "/runs"
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	if err := s.get(ctx, s.repoPath(path), &list); err != nil {
		return err
	}
	if f.json {
		return t.emit(list)
	}
	if len(list.Runs) == 0 {
		if len(query) > 0 {
			fmt.Fprintln(t.out, "No runs match.")
		} else {
			fmt.Fprintln(t.out, "No runs yet.")
		}
		return nil
	}
	w := tabwriter.NewWriter(t.out, 0, 2, 2, ' ', 0)
	for _, r := range list.Runs {
		fmt.Fprintf(w, "#%d\t%s\t%s %s\t%s\t%s\t%s\t%s\t%s\n", r.Number, r.Status, r.RefKind, r.RefName, short(r.Commit),
			r.Trigger, startedBy(r), orDash(duration(r.StartedAt, r.FinishedAt)), orDash(r.Target))
	}
	return w.Flush()
}

func (t *terminal) wait(ctx context.Context, args []string) error {
	f := t.flags("wait", "[--remote NAME] [--json] [n]",
		"Wait for run n, or for the runs of the commit HEAD points at: the newest one on each ref.\n"+
			"Exits 0 when every run passed, 1 when one failed, 2 when one was cancelled and none failed,\n"+
			"3 when there was no answer, and 130 when interrupted; the runs go on.", true)
	if err := f.parse(args, 1); err != nil {
		return err
	}
	var number int64
	if f.NArg() == 1 {
		n, err := f.runNumber(0)
		if err != nil {
			return err
		}
		number = n
	}
	s, err := t.connect(ctx, f.remote)
	if err != nil {
		return err
	}
	var runs []web.Run
	if number > 0 {
		var run web.Run
		if err := s.get(ctx, s.repoPath(fmt.Sprintf("/runs/%d", number)), &run); err != nil {
			return err
		}
		runs = []web.Run{run}
	} else if runs, err = t.headRuns(ctx, s); err != nil {
		return err
	}
	return t.watch(ctx, s, runs, f.json)
}

// headRuns are the runs of the commit HEAD points at: the newest one on
// each ref, since a later run of the same commit and ref supersedes it.
func (t *terminal) headRuns(ctx context.Context, s *server) ([]web.Run, error) {
	head, err := t.git(ctx, "", nil, "rev-parse", "HEAD")
	if err != nil {
		return nil, noAnswer("cannot read HEAD: %v", err)
	}
	var list web.RunList
	if err := s.get(ctx, s.repoPath("/runs?commit="+url.QueryEscape(head)), &list); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var runs []web.Run
	for _, r := range list.Runs {
		ref := string(r.RefKind) + "/" + r.RefName
		if seen[ref] {
			continue
		}
		seen[ref] = true
		runs = append(runs, web.Run{RunSummary: r})
	}
	if len(runs) == 0 {
		return nil, noAnswer("%s has no run of %s; push it to a ref whose rule runs pipelines, or start one with gitman run", s.repo, short(head))
	}
	return runs, nil
}

// watched is one run being waited for.
type watched struct {
	run web.Run
	// printed is how many of the run's steps have been printed. Steps are
	// printed in pipeline order, so a step skipped up front is printed
	// after the steps before it.
	printed int
	waiting string
	done    bool
}

// watch follows runs until each has finished, printing each step as it
// finishes, then each run's outcome. It reads every run again whenever
// the event stream says one changed, and whenever the stream (re)opens,
// since what changed while it was closed is never replayed.
func (t *terminal) watch(ctx context.Context, s *server, runs []web.Run, asJSON bool) error {
	progress := t.out
	if asJSON {
		progress = t.errOut
	}
	var repo web.Repository
	if err := s.get(ctx, s.repoPath(""), &repo); err != nil {
		return err
	}
	byID := map[string]*watched{}
	order := make([]*watched, 0, len(runs))
	for _, r := range runs {
		w := &watched{run: r}
		byID[r.ID] = w
		order = append(order, w)
		fmt.Fprintf(progress, "Run #%d of %s %s at %s: %s\n", r.Number, r.RefKind, r.RefName, short(r.Commit), r.URL)
	}

	refresh := func(w *watched) error {
		if w.done {
			return nil
		}
		if err := s.get(ctx, s.repoPath(fmt.Sprintf("/runs/%d", w.run.Number)), &w.run); err != nil {
			return err
		}
		if w.run.Waiting != "" && w.run.Waiting != w.waiting {
			fmt.Fprintf(progress, "#%d waits: %s\n", w.run.Number, w.run.Waiting)
		}
		w.waiting = w.run.Waiting
		for w.printed < len(w.run.Steps) && stepEnded(string(w.run.Steps[w.printed].Status)) {
			st := w.run.Steps[w.printed]
			fmt.Fprintf(progress, "#%d %-9s %s%s\n", w.run.Number, st.Status, st.Name, stepTook(st))
			w.printed++
		}
		w.done = w.run.Status != "queued" && w.run.Status != "running"
		return nil
	}
	allDone := func() bool {
		for _, w := range order {
			if !w.done {
				return false
			}
		}
		return true
	}
	refreshAll := func() error {
		for _, w := range order {
			if err := refresh(w); err != nil {
				return err
			}
		}
		if allDone() {
			return errStreamDone
		}
		return nil
	}

	err := s.follow(ctx, "/events?repo="+url.QueryEscape(repo.ID), t.errOut, refreshAll, func(ev event) error {
		if ev.name != "change" {
			return nil
		}
		if w, ok := byID[ev.data]; ok {
			if err := refresh(w); err != nil {
				return err
			}
		} else if ev.data == "" {
			if err := refreshAll(); err != nil {
				return err
			}
		}
		if allDone() {
			return errStreamDone
		}
		return nil
	})
	if errors.Is(err, errStreamDone) {
		err = nil
	}
	if err != nil {
		if ctx.Err() != nil {
			for _, w := range order {
				if !w.done {
					fmt.Fprintf(t.errOut, "gitman: stopped watching; run #%d goes on: %s\n", w.run.Number, w.run.URL)
				}
			}
			return &exitError{code: exitInterrupted}
		}
		return err
	}

	code := exitPassed
	final := make([]web.Run, 0, len(order))
	for _, w := range order {
		r := w.run
		final = append(final, r)
		fmt.Fprintf(progress, "Run #%d %s%s\n", r.Number, r.Status, took(r.StartedAt, r.FinishedAt))
		if r.Reason != "" && r.Status != "passed" {
			fmt.Fprintf(progress, "  %s\n", r.Reason)
		}
		switch r.Status {
		case "failed":
			code = exitFailed
			if err := t.failedTail(ctx, s, r, progress); err != nil {
				return err
			}
		case "cancelled":
			if code == exitPassed {
				code = exitCancelled
			}
		}
	}
	if asJSON {
		if err := t.emit(final); err != nil {
			return err
		}
	}
	if code != exitPassed {
		return &exitError{code: code}
	}
	return nil
}

// tailLines is how much of a failed step's output wait shows.
const tailLines = 40

// failedTail prints the end of each failed step's output.
func (t *terminal) failedTail(ctx context.Context, s *server, r web.Run, w io.Writer) error {
	for _, st := range r.Steps {
		if st.Status != "failed" {
			continue
		}
		if st.LogsExpired {
			fmt.Fprintf(w, "  The output of %s has expired.\n", st.Name)
			continue
		}
		tail := &lastLines{keep: tailLines}
		if err := s.text(ctx, s.repoPath(fmt.Sprintf("/runs/%d/log?step=%d", r.Number, st.Index)), tail); err != nil {
			return err
		}
		fmt.Fprintf(w, "--- last %d lines of %s ---\n", tailLines, st.Name)
		for _, line := range tail.lines() {
			fmt.Fprintln(w, line)
		}
		fmt.Fprintln(w, "---")
	}
	return nil
}

// lastLines keeps the last keep lines written to it, however long the
// output is.
type lastLines struct {
	keep    int
	ring    []string
	partial strings.Builder
}

func (l *lastLines) Write(p []byte) (int, error) {
	text := string(p)
	for {
		i := strings.IndexByte(text, '\n')
		if i < 0 {
			l.partial.WriteString(text)
			return len(p), nil
		}
		l.partial.WriteString(text[:i])
		l.push(l.partial.String())
		l.partial.Reset()
		text = text[i+1:]
	}
}

func (l *lastLines) push(line string) {
	l.ring = append(l.ring, line)
	if len(l.ring) > l.keep {
		l.ring = l.ring[len(l.ring)-l.keep:]
	}
}

func (l *lastLines) lines() []string {
	if l.partial.Len() > 0 {
		l.push(l.partial.String())
		l.partial.Reset()
	}
	return l.ring
}

func (t *terminal) log(ctx context.Context, args []string) error {
	f := t.flags("log", "[--remote NAME] [--step NAME] [n]",
		"Print run n's output, or that of the newest run of the commit HEAD points at; every step's, or one step's.", false)
	stepName := f.String("step", "", "print only the step with this `name`")
	if err := f.parse(args, 1); err != nil {
		return err
	}
	var number int64
	if f.NArg() == 1 {
		n, err := f.runNumber(0)
		if err != nil {
			return err
		}
		number = n
	}
	s, err := t.connect(ctx, f.remote)
	if err != nil {
		return err
	}
	if number == 0 {
		runs, err := t.headRuns(ctx, s)
		if err != nil {
			return err
		}
		for _, r := range runs {
			number = max(number, r.Number)
		}
	}
	var run web.Run
	if err := s.get(ctx, s.repoPath(fmt.Sprintf("/runs/%d", number)), &run); err != nil {
		return err
	}
	steps := run.Steps
	if *stepName != "" {
		steps = nil
		names := make([]string, len(run.Steps))
		for i, st := range run.Steps {
			names[i] = st.Name
			if st.Name == *stepName {
				steps = append(steps, st)
			}
		}
		if len(steps) == 0 {
			return noAnswer("run #%d has no step named %q; its steps are: %s", run.Number, *stepName, strings.Join(names, ", "))
		}
	}
	for _, st := range steps {
		if *stepName == "" {
			fmt.Fprintf(t.out, "== %s (%s) ==\n", st.Name, st.Status)
		}
		switch {
		case st.LogsExpired:
			fmt.Fprintln(t.errOut, "gitman: the output of "+st.Name+" has expired")
		case st.StartedAt == nil:
		default:
			if err := s.text(ctx, s.repoPath(fmt.Sprintf("/runs/%d/log?step=%d", run.Number, st.Index)), t.out); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *terminal) run(ctx context.Context, args []string) error {
	f := t.flags("run", "[--remote NAME] [--json] [ref] | --again n | --cancel n",
		"Start a run of ref (default: the current branch) and wait for it, as wait does.\n"+
			"--again n runs run n's commit again, as the Run page's \"Run again\" does: a rollback when n deployed an older commit.\n"+
			"--cancel n cancels run n.", true)
	again := f.Int64("again", 0, "run the commit of run `n` again")
	cancel := f.Int64("cancel", 0, "cancel run `n`")
	if err := f.parse(args, 1); err != nil {
		return err
	}
	if (*again > 0 && *cancel > 0) || ((*again > 0 || *cancel > 0) && f.NArg() > 0) || *again < 0 || *cancel < 0 {
		f.Usage()
		return &exitError{code: exitNoAnswer}
	}
	s, err := t.connect(ctx, f.remote)
	if err != nil {
		return err
	}
	var run web.Run
	switch {
	case *cancel > 0:
		if err := s.post(ctx, s.repoPath(fmt.Sprintf("/runs/%d/cancel", *cancel)), url.Values{}, &run); err != nil {
			return err
		}
		if f.json {
			return t.emit(run)
		}
		if run.Status == "cancelled" {
			fmt.Fprintf(t.out, "Cancelled run #%d: %s\n", run.Number, run.URL)
		} else {
			fmt.Fprintf(t.out, "Stopping run #%d; its worker ends it within seconds: %s\n", run.Number, run.URL)
		}
		return nil
	case *again > 0:
		if err := s.post(ctx, s.repoPath(fmt.Sprintf("/runs/%d/again", *again)), url.Values{}, &run); err != nil {
			return err
		}
	default:
		ref, err := t.fullRef(ctx, s, f.Arg(0))
		if err != nil {
			return err
		}
		if err := s.post(ctx, s.repoPath("/runs"), url.Values{"ref": {ref}}, &run); err != nil {
			return err
		}
	}
	return t.watch(ctx, s, []web.Run{run}, f.json)
}

// fullRef names a branch or tag as the Run form posts it, resolving a
// short name against the server's refs, not the checkout's.
func (t *terminal) fullRef(ctx context.Context, s *server, name string) (string, error) {
	if name == "" {
		branch, err := t.git(ctx, "", nil, "symbolic-ref", "--quiet", "--short", "HEAD")
		if err != nil {
			return "", noAnswer("HEAD is not on a branch; name the branch or tag to run")
		}
		return "refs/heads/" + branch, nil
	}
	if strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/") {
		return name, nil
	}
	var repo web.Repository
	if err := s.get(ctx, s.repoPath(""), &repo); err != nil {
		return "", err
	}
	var matches []string
	for _, r := range repo.Refs {
		if r.Name != name {
			continue
		}
		if r.Kind == "tag" {
			matches = append(matches, "refs/tags/"+name)
		} else {
			matches = append(matches, "refs/heads/"+name)
		}
	}
	switch len(matches) {
	case 0:
		return "", noAnswer("%s has no branch or tag named %q", repo.Name, name)
	case 1:
		return matches[0], nil
	}
	return "", noAnswer("%s has both a branch and a tag named %q; name refs/heads/%s or refs/tags/%s", repo.Name, name, name, name)
}

func stepEnded(status string) bool {
	switch status {
	case "passed", "failed", "skipped", "cancelled":
		return true
	}
	return false
}

func stepTook(st web.Step) string {
	if st.StartedAt == nil || st.FinishedAt == nil {
		return ""
	}
	return "  " + st.FinishedAt.Sub(*st.StartedAt).Round(time.Second).String()
}

// duration is how long a run ran, or nothing when it has not finished.
func duration(started, finished *time.Time) string {
	if started == nil || finished == nil {
		return ""
	}
	return finished.Sub(*started).Round(time.Second).String()
}

// took is duration as the end of a sentence.
func took(started, finished *time.Time) string {
	if d := duration(started, finished); d != "" {
		return " in " + d
	}
	return ""
}

func short(commit string) string {
	if len(commit) > 7 {
		return commit[:7]
	}
	return commit
}

// startedBy is who started a run, and with which access token, as the
// pages say it.
func startedBy(r web.RunSummary) string {
	if r.Token != "" {
		return orDash(r.StartedBy) + ", token " + r.Token
	}
	return orDash(r.StartedBy)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// ago says how long ago t was, roughly.
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}
