# CLI reference

The `gitman` binary picks its role from its first argument.

## Top-level commands

| Command | Purpose |
|---|---|
| `gitman web` | Run the web process (Git over HTTP and the web interface). |
| `gitman worker` | Run the worker process (claims and runs pipelines). |
| `gitman admin ...` | Manage people, tokens, repositories and rules. |
| `gitman hook ...` | Run a Git hook. Started by Git itself, not by hand. |
| `gitman check [file]` | Validate a `.gitman.yml` pipeline file (defaults to `.gitman.yml`). |
| `gitman doctor` | Check config, data, database, Docker and workers without changing anything. |
| `gitman restore <backup-directory>` | Verify and restore a maintenance snapshot into empty destinations. |
| `gitman version` | Print the Gitman version (`gitman <version>`). |
| `gitman completion bash` | Print the bash completion script; load it with `source <(gitman completion bash)`. |
| `gitman status` / `deployments` / `runs` / `wait` / `log` / `run` | Follow and start a checkout's runs on its Gitman remote. See [Run commands](#run-commands). |

Every command answers `--help` on standard output and exits 0, and so do each
group and action of `admin`: `gitman admin person --help`,
`gitman admin person add --help`.

## `gitman admin`

Run database-only admin commands inside the `web` container:
`docker compose exec web gitman admin person ...`.

Commands that read or change the worker's host, such as `admin worker cleanup`,
run in the `worker` container:
`docker compose exec worker gitman admin worker cleanup`.
`admin images ...` reads the database and queues work for a worker, so it can
run in either.

`doctor` needs the Docker socket, so run it in the worker. Maintenance backups
and restores need `pg_dump`/`pg_restore` and a matching native host; run them
there, not in the web image.

```
gitman admin person add [--admin] <username>
gitman admin person list | disable | enable | reset-password <username>
gitman admin person revoke-all <username>
gitman admin person role <username> admin|member
gitman admin token create [--write] [--days N] [--repos name[,name]] <username> <name>
gitman admin token list <username>
gitman admin session list [username]
gitman admin session revoke <id>
gitman admin repo create [--description TEXT] [--default-branch NAME] <name>
gitman admin repo list | delete [--confirm] <name> | sync <name>
gitman admin repo size <name>
gitman admin repo gc <name>
gitman admin repo visibility <name> everyone|restricted
gitman admin repo default-branch <name> <branch>
gitman admin repo default-push [--push everyone|admins|people] [--people a,b] <name>
gitman admin reader add | remove <repo> <username>
gitman admin reader list <repo>
gitman admin rule list <repo>
gitman admin rule set [--replace] [--push everyone|admins|people] [--people a,b] [--force] [--delete]
                      [--run] [--docker] [--secrets] [--deploy] <repo> branch|tag <pattern>
gitman admin rule delete <repo> branch|tag <pattern>
gitman admin run cancel <repo> <number>
gitman admin variable list | set <name> <value> | unset <name>
gitman admin worker cleanup
gitman admin worker release --confirm [--run ID] <worker-id>
gitman admin images list [--worker ID] [--class required|built|other] [--json]
gitman admin images missing
gitman admin images prune [--worker ID] [--confirm]
gitman admin images prune --cache [--worker ID] [--confirm] [--keep-storage GiB] [--older-than HOURS]
gitman admin images remove [--confirm] <worker-id> <image>
gitman admin operation list | recover
gitman admin operation abandon --reason TEXT <id>
gitman admin maintenance enable | disable | status [--require-ready]
gitman admin maintenance backup <new-directory>
gitman admin migrate
```

Flags go before the positional arguments.

### Notes

- `admin person add --admin` creates an admin account; the command prints
  a temporary password, valid for 24 hours and requiring a change.
  `disable` revokes credentials; `enable` issues a fresh temporary password.
  People are never deleted.
- `admin token create --write` grants a token push access, not just
  clone/fetch. Omit `--repos` for all current and future repositories, or use
  `--repos name[,name]` to limit it to selected repositories. The owner's
  permissions still apply. `--days N` sets an
  expiry between 1 and 365 days; the default is 30. The person must have
  changed their temporary password first.
- `admin repo sync <name>` rebuilds a repository's ref index from Git —
  for an intentional filesystem edit; it is not a substitute for a consistent
  backup. Restore verifies the index without silently rewriting it. See [Backups and upgrades](../operator/backups-and-upgrades.md).
- `admin repo visibility` sets who may read a repository; `restricted`
  limits it to its readers (`admin reader add`/`remove`/`list`) and
  admins. `admin repo default-push` sets who may push to a branch or tag
  no rule matches. See [Repository read
  access](../operator/security.md#repository-read-access).
- `admin repo default-branch` moves a repository's default branch — what
  a clone checks out — to a branch it already has. See [Default
  branch](../user-guide.md#default-branch).
- `admin rule set` edits the existing rule by default: only the flags given change, so adding `--run` or `--docker` cannot silently reopen pushes or revoke other grants. Use `--replace` to reset the whole rule. The flags map directly to what a rule grants: `--force`/
  `--delete` (force-push/deletion), `--run` (pushes trigger the
  pipeline), `--docker`/`--secrets`/`--deploy` (what a triggered run may
  use). See [Security model](../operator/security.md).
- `admin repo delete` requires `--confirm`; it removes the bare repository and all of its runs, deployments and rules.
- `admin run cancel` stops a run in progress; the same is available from
  a run's page in the UI to anyone allowed to push to its ref.
- `admin token list` shows a person's tokens, their scope, expiry, last
  use and repository selection. The token value itself is only ever shown
  once, by `token create`.
- `admin session list` shows unexpired browser sessions; `revoke` ends one
  by its opaque ID. A person can do the same for their own sessions on the
  account page, and an admin can revoke anyone's there too.
- `admin repo size` walks the bare repository and prints its disk usage;
  `admin repo gc` runs `git gc` under the repository mutation lock and
  records the result in Activity. Pushes to that repository wait while it
  runs. Both are also on the repository's Settings → Maintenance tab.
- `admin worker cleanup` fails runs of lost workers, ends queued runs that
  have waited 24 hours for images no ready worker has, and reclaims step
  containers and workspaces left
  behind by a worker that was killed outright (SIGKILL, OOM) rather than
  shut down normally. See [Troubleshooting](../troubleshooting.md).
- `admin worker release --confirm` is for a worker whose host is gone for
  good. It refuses a worker that is still heartbeating, fails its running
  runs, releases their deployment targets, marks their containers removed
  and stops the worker record. Use it only after confirming the host and
  its containers are gone; `--run ID` limits it to one run. An admin can
  release a whole worker the same way from the **Workers** page, which lists
  the deployment targets a stopped worker still owns.
- `admin images list` shows each Docker host's inventory with its class,
  reason, size, age, in-use/deployed state and whether it is prunable. `--json`
  emits the same structure for scripts; `--worker` selects one worker's host.
- `admin images missing` lists required images no ready worker advertises, with
  the pipelines that require them. **It exits non-zero when anything is
  missing, or when the image facts are incomplete**, so it can guard a
  deployment check. A missing image means a run stays queued; Gitman never
  pulls it.
- `admin images prune` is a dry run by default. `--confirm` queues one durable
  operation for the owning worker and prints its result when the worker finishes
  it (or reports it as pending if no worker claims it in time). It refuses a
  stale inventory. Only built images beyond their keep count are considered;
  required, in-use and deployed images are reported as refused.
- `admin images prune --cache` applies the build-cache policy instead of
  touching images. `--keep-storage` and `--older-than` override the worker's
  policy for this one run; both are between the documented bounds. The action
  never removes images, containers or volumes.
- `admin images remove --confirm <worker-id> <image>` removes one named tag or
  dangling image without force. Required and in-use images are refused even
  with `--confirm`; a deployed image may be removed deliberately. Without
  `--confirm` it only prints what it would do.
- `admin operation recover` retries every pending repository operation.
  `admin operation abandon --reason TEXT <id>` releases a repository whose
  operation recovery has failed repeatedly, but only when the operation
  has a recorded recovery error and no Git receipt proving it already
  changed Git. It leaves Git and database rows untouched for inspection;
  it only clears the mutation block. See
  [Troubleshooting](../troubleshooting.md).
- `admin maintenance status` prints `maintenance` and `backup_ready` and exits
  0 even when maintenance is off. Add `--require-ready` when a script must fail
  until a backup can be taken.
- `admin migrate` runs pending database migrations by hand; normally
  unnecessary, since `web` and `worker` both run migrations automatically
  on start. Gitman requires an empty database or a compatible
  migration ledger; unrecognized schemas are rejected without modification.
  A binary also refuses unknown newer or modified applied migrations.
- `gitman doctor` is read-only and safe beside a live web or worker. It
  exits 0 with only warnings, and 1 if any check fails. Its schema check
  compares the live tables, columns, indexes and constraints with what this
  version's migrations produce, so a change made by hand fails it even when
  every migration is recorded as applied.

## Run commands

These run inside a Git checkout, on a person's own machine or in a deploy
script, and talk to the Gitman server the checkout pushes to. They need no
configuration:

- **The server** is the one remote whose HTTP(S) push address answers as Gitman
  (every Gitman response carries a `Gitman-Version` header, checked without
  credentials). With none or several, the command names the remotes and exits
  3; choose one with `--remote NAME`.
- **The credential** is the one Git stores for that remote, read with
  `git credential fill`: the person's username and an access token. Git is told
  not to prompt, so a remote Git has no credential for fails at once. The
  commands never take a token as an argument, store one, or print one.

| Command | Purpose |
|---|---|
| `gitman status [--remote NAME] [--json]` | Each target's deployed version, commit, source ref, run and how it ended after deploying, who and when, and how far the ref it follows has moved. |
| `gitman deployments [--remote NAME] [--json] [target]` | The newest page of what a target has run (default: the first target); `*` marks the live version. |
| `gitman runs [--remote NAME] [--json] [--status STATUS] [--ref REF] [--target TARGET]` | The newest page of the repository's runs, or of those with a status, of a branch or tag, or for a target. |
| `gitman wait [--remote NAME] [--json] [n]` | Follow run *n* to its end. Without *n*, follow the newest run of HEAD's commit on each branch or tag. |
| `gitman log [--remote NAME] [--step NAME] [n]` | Print run *n*'s output (default: the newest run of HEAD's commit), every step's under a header, or one step's. |
| `gitman run [--remote NAME] [--json] [ref]` | Start a run of a branch or tag (default: the current branch), as the **Run** button does, then wait for it. A name that is both a branch and a tag needs `refs/heads/` or `refs/tags/`. |
| `gitman run --again n` | Run run *n*'s commit again for its ref, as **Run again** does, then wait. Run again on an older run is a rollback. |
| `gitman run --cancel n` | Cancel run *n*. |

`wait`, and `run` while it waits, print why a queued run is held, once; each
step as it finishes, with its duration; and at the end each run's outcome and
address. For a failed run they also print the last 40 lines of the failed step.
With `--json`, progress goes to standard error and standard output gets the
final runs as a JSON array; `status`, `deployments`, `runs` and `run --cancel` print the
server's JSON. JSON fields are only ever added.

`status`, `deployments`, `runs`, `wait` and `log` take a read or write token. `run` takes a
write token and the right to push to the ref. A token limited to other
repositories finds nothing.

Exit codes:

| Code | Meaning |
|---|---|
| 0 | Every run followed passed; for other commands, the answer was printed. |
| 1 | A run failed. |
| 2 | A run was cancelled, and none failed. |
| 3 | No answer: no Gitman remote, no stored credential, a refused request, a server that cannot be reached, or a usage error. |
| 130 | Ctrl-C. Watching stops; the run goes on. |

A server that gives no answer, or whose proxy answers 502, 503 or 504, is asked
again three times over about four seconds, and `wait` then keeps trying for five
minutes. A request that starts or cancels a run is never repeated: when its
answer is lost, the command says that the server may have done it.

Results go to standard output and diagnostics to standard error. If the server
runs another Gitman version, the command says so once on standard error and
carries on.
