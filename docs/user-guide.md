# User guide

## Signing in

Sign in with the username and temporary password an admin created for you (or that
you reset). There is no self-registration — every account is created by
an admin with `gitman admin person add`.

## Home

Repositories appear in order of recent activity (pushes, runs and deployments),
with the most active first. Each row shows the latest default-branch commit and
the latest pipeline run **on any branch or tag**, including its source ref.
**Deployed** lists each live target and compares it against the ref that
produced the deployment.

**Needs attention** shows failed latest runs, blocked queues, recently refused
pushes and deployments behind their source refs. Select **Ignore** to dismiss
an item in this browser; **Show ignored** lets you restore it. Dismissals
survive reloads but do not change the state for other browsers or accounts.
A new failed run or deployment appears as a new item.

The Activity feed records recent work, and any signed-in user can create a
repository. There are no organizations or namespaces.

## A repository

Its navigation has six sections (Settings is visible to admins):

- **Overview** — what is deployed to each target (if the pipeline
  defines any) and how many commits each lacks, its branches and tags, the
  clone address, the latest runs of the default branch, and the
  repository's activity. Each branch says how
  far it is ahead of and behind the default branch. A deployment shows its
  version only when that says more than its commit: a tag's name does, and
  a branch's version is its commit, so it shows the commit once. The newest
  tags are listed, with a link to all of them.
- **Files** — browse the tree at a branch, tag or commit, with file previews,
  raw links, history and a file finder.
- **Activity** — pushes, runs, deployments and repository changes.
- **Commits** — a branch's, tag's or commit's commits, newest first, each
  with its latest run, the branches and tags now at it, and a marker on
  merges. To see what differs between two refs, choose the second in
  **Compared with**: see [Comparing refs](#comparing-refs). Choosing a
  ref changes the list in place, and Back still works.

- **Runs** — every run of this repository's pipeline, newest first,
  paged: its branch or tag and commit, who started it, how long it took,
  and the target it deployed to.
- **Settings** — admins only: description, default branch, ref rules,
  secrets, who may read the repository and push to a ref no rule matches,
  repository maintenance (size and Git garbage collection), and deletion.
  Pushes to the repository wait while maintenance runs.

### Browsing files

Open **Files** to browse a branch, tag or commit. A branch or tag's name on
Overview also opens its files; **Browse files** is available on Commits and
a commit's page. Jump to a file by path with the
go-to-file finder, and **Commits** on a file or directory lists the commits
that changed it. **Download**, next to the ref picker, gives the whole tree
as a `.tar.gz`.

### Downloading an archive

An archive of any branch, tag or commit is at
`/<repo>/archive/<ref>.tar.gz` or `.zip`; **Download** next to the ref
picker on Files is the `.tar.gz`, and the `.zip` is at its address. You
must be signed in, as for any page: access tokens are for Git.

The file is named `<repo>-<ref>`, with any `/` in the ref written as `-`,
and everything in it is under a folder of that name. A commit is named by
its first seven characters. Gitman streams the archive from Git as it is
made, so a large repository needs no memory for it. Anyone who can read
the repository can download it, and to anyone else it does not exist.
Downloads share the limit on how many clones, fetches, pushes and downloads
run at once; past it Gitman answers "too busy" and a retry succeeds.

### Comparing refs

On **Commits**, choose what to look at, then what to compare it with.
Each is a branch, a tag or a commit: type part of a name to search, or
type a commit's hash. The page then shows, top to bottom:

- how far the first is ahead of and behind the second;
- two tabs: **Commits**, the commits the first has that the second lacks,
  and **Changes**, one list of the files they change. Each file opens to
  its diff; **Expand all** and **Collapse all** open and close every one.

So two tags show what a release added, the default branch against a
branch shows what merging it would bring, and a branch against what is
live on a target shows what has not deployed. A branch's compare button on
the Overview, and the **N commits not deployed** on a deployed target there
or on Home, open it ready-made. **Swap sides** shows the other direction. Leave **Compared
with** empty for the plain list of commits.

### Activity

The Overview lists what has happened to the repository, newest first, and
**All activity** pages through all of it: branches and tags being created,
pushed, force-pushed, moved and deleted, with who did it, where from and to,
and the run it started; runs that finished; what was deployed; and changes to
its settings. A push Gitman refused shows too, with who pushed and why each
ref was refused: Git tells the pusher only that the hook declined it, and
the reasons are easy to lose among its output.

### Deleting a branch or tag

**Delete** on a row of the Overview's Branches and Tags removes that ref.
It is there only where a push deleting it would be accepted: never on the
default branch, and only where the ref's rule lets you push to it and
allows deleting. Gitman checks again when you confirm, by the same rules a
push is held to. A branch's confirmation says whether it is merged into the
default branch.

A delete from the web is recorded as a push is: it shows in Activity
under your name, brings the branch and tag lists up to date, and
cancels the ref's queued runs. Gitman has no undo for it; a tag can be
pushed again, and a branch's commits stay reachable only from what else
points at them.

### Default branch

Every repository has one default branch, named when it is created
(`main` if left blank). It is what `git clone` checks out, what **Files**
opens, and what each branch is compared with on the Overview. A push may
not delete it.

Gitman never changes it by itself. An admin can move it to any branch the
repository has, on the Settings page's **General** tab or with
`gitman admin repo default-branch <repo> <branch>`.

Since it cannot be deleted, the default branch is missing only until it
is first pushed. Until then, the Overview and Files say so and link to
the branches that do exist, instead of links that lead nowhere.

### Read access

Each repository is either readable by **everyone** signed in, or
**restricted** to its explicit readers and admins — set on its Settings
page's **Access** tab. To anyone who cannot read a restricted repository,
it does not exist: it is left out of Home, search, activity, and
anywhere else a list of repositories or their runs appears, and Git
itself refuses to clone, fetch or push to it.

## Runs

A run runs the pipeline in `.gitman.yml` at the root of a branch or
tag's commit, on a worker. It starts in one of three ways:

- **A push** to a branch or tag whose ref rule has **run** on. A push
  that starts no run says why, in the output of `git push`.
- **By hand, from a branch or tag** — the **Run** button on the Runs
  page (pick the branch or tag; the default branch comes first), or the
  run button on its row of the Overview. It runs the ref's latest commit
  exactly as a push to it would, with its rule's target, secrets and
  Docker. The picker marks refs whose rule is missing or does not allow
  Docker or deployment; a refused run says why and links admins to the
  rule to add or edit.
- **Again** — **Run again** on a run's page re-runs its commit for the
  same branch or tag, under that ref's rule.

A run waits in the queue until a ready worker claims it. A worker runs one
run at a time; when no worker is online or none has every image the run
needs, the run's page and Home say so and name the reason. A run waiting only
for an image no ready worker has ends as failed after 24 hours queued. Once a
run has started, its page still says how long it waited and for what.

A run's page shows each step, its output, and whether it passed. From
there you can:

- **Run again** — re-run the same commit, for the same ref.
- **Cancel** — stop a run in progress.

Anyone allowed to push to the ref can start or cancel its runs.

The Runs page narrows the list by status, by branch or tag, and by the target a
run deploys to. The address keeps the choice, so a filtered list can be
bookmarked or sent to someone.

## Deployments

A repository's **Deployments** page shows, for each target, what it runs now and
everything it has run, newest first: the version, its commit, the run that
deployed it and how that run ended, who deployed it and when. A target's name on
Home and on the Overview leads there.

A version is **Live** from the moment its deploy step succeeds. If a later step
of the same run then fails, such as a check that the new version answers, the
target still runs that version, so it stays live and is marked **Failed after
deploy**; Home lists it under Needs attention.

**Deploy again** puts an earlier version back. It runs that version's whole
pipeline again, for the same branch or tag and under its current rule, and the
target changes when the run reaches its deploy step. It puts back the version,
not its data: a database a later version migrated stays migrated, so check that
the earlier version can use it
([how a deploy script can](ci/patterns.md#going-back-to-an-earlier-version)). When what is live did not
end well, the page offers the last version not known to have failed at the top. The
button is there only for those whose rule lets them deploy that branch or tag,
and only while the repository still has the commit.

## From a terminal

The `gitman` binary answers the questions a deploy raises without a browser:
what is live, did my push ship, why did it fail, run it now, and put the
previous version back. Run it inside a checkout:

```sh
git push deploy main && gitman wait
```

It finds the Gitman server among the checkout's remotes: the one remote whose
address answers as Gitman. When there are several, name it with
`--remote NAME`. It signs in with the credential Git already stores for that
remote, your username and an access token, and never asks for one; push to the
remote once, or set up a credential helper, if Git has none. It needs no
configuration of its own.

| Command | What it does |
|---|---|
| `gitman status` | What is live on each target, how its run ended, and how far its branch is ahead. |
| `gitman deployments [target]` | What a target has run, newest first. |
| `gitman runs` | The repository's recent runs; `--status`, `--ref` and `--target` narrow them. |
| `gitman wait [n]` | Waits for run *n*, or for the runs of the commit HEAD points at. |
| `gitman log [n] [--step NAME]` | A run's output, every step's or one. |
| `gitman run [ref]` | Starts a run of *ref* (default: the current branch), then waits. |
| `gitman run --again n` | Runs run *n*'s commit again, as **Run again** does: a rollback. |
| `gitman run --cancel n` | Cancels run *n*. |

`wait` follows each run as the run's page does, printing each step as it
finishes. At the end it prints each run's outcome and address, and for a
failure the last 40 lines of the failed step. With no number it follows the
newest run of HEAD's commit on each branch or tag, so a run you started again
replaces the one before it. Ctrl-C stops watching, never the run.

`wait` and `run` exit 0 when every run passed, 1 when one failed, 2 when one was
cancelled and none failed, and 3 when there was no answer. A server that is
briefly away, as during its restart, is asked again for a few seconds; a request
to start or cancel a run is sent only once. `--json` prints the
server's JSON instead; see the [CLI reference](reference/cli.md#run-commands).
For completion in bash, add `source <(gitman completion bash)` to `~/.bashrc`.

A read token can do everything but `run`. Starting, re-running and cancelling
takes a write token, and the same right to push to the ref as the buttons on
the run's page. A token limited to some repositories reaches no others. A run
started or cancelled with a token names it beside you, as "alice, token
deploy-bot", so a script's runs stand apart from yours.

## Account

Under your username, top-right of every page:

- **Access tokens** — create and revoke the tokens Git uses in place of a
  password. A read token can clone and fetch, and follow runs [from a
  terminal](#from-a-terminal); a write token can also push, and start,
  re-run and cancel runs. Tokens last 30 days by default, or up to 365 days; the page shows
  when each was last used.
- **Sessions** — every browser signed in to your account, with its address,
  device, last-seen time and expiry. The current one is marked. Revoking
  another one signs it out at once; revoking the current one signs you out.
- Change your password.
- **Theme** — follow the system, or always light or dark. It is kept in
  this browser only.
- **Version** — the running Gitman version, small at the foot of the menu.
  Opening it shows **What's new**: the notes for this version, and older
  releases below. A build with no notes of its own (a development build) shows
  the newest release instead and says so.

## Admins

Admins additionally see **People**, to add, disable, enable, and change
the role of accounts, **Sessions**, to list and revoke any browser
session, **Workers**, for worker readiness, each Docker host's images and
build cache, missing required images, blocked runs and pruning. **Operations** shows unfinished work, including image removals. People
are disabled, never deleted, so their name stays attached to what they did.

See [Security model](operator/security.md) for how ref rules and roles
fit together, and the [CLI reference](reference/cli.md) for doing any of
this from the command line instead.

Generated passwords expire after 24 hours. Change yours on the Password tab
before using repositories or creating access tokens. Choose a password of at
least 12 characters and at most 72 UTF-8 bytes. Access tokens cover all current and future repositories by default, or an
optional selection. Your permissions still apply. They expire after 30 days, or
up to one year. Password changes revoke your existing sessions and tokens.
Raw links stream exact bytes, including files above the preview limit. Text is
shown as plain text and raster images use their native type; other formats
download. Repository content cannot execute as a page on Gitman's origin.
