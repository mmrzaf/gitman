# Changelog

What changed in each release, for the people who run Gitman. Newest first.
Each release's section is also its GitHub release notes.

## [1.4.1] - 2026-12-31

### Fixed

- Image inventory waits long enough for a large or busy Docker host. The worker gives the inventory 60 seconds instead of 20, so it keeps publishing fresh image facts, and automatic image pruning and build-cache enforcement keep working when a host has many images or is building.

## [1.4.0] - 2026-12-23

Gitman 1.4.0 makes a deployment tell the truth. A version whose run failed
after its deploy step stays shown as what the target runs, and says that it
failed. Each target has a page with everything it has run and a way back to any
of it, and what that needs is kept. Stopping a worker no longer kills the
deployment it is in the middle of.

**Upgrading:** this release adds a database migration. Take a maintenance backup
first; going back to 1.3.1 means restoring it, because 1.3.1 refuses the migrated
database. The worker being replaced is still 1.3.1 and stops its run at once, so
upgrade while nothing is deploying. If you do not use the bundled
`compose.yaml`, give the worker 31 minutes to stop (`stop_grace_period: 31m`, or
`TimeoutStopSec=31min`).

### Added

- A **Deployments** page in each repository: what each target runs, everything
  it has run, how each of those runs ended, and **Deploy again**, which runs an
  earlier version's whole pipeline again. It works after the run itself has been
  pruned. See [Deployments](docs/user-guide.md#deployments).
- A deployment records how its run ended. One whose later step failed is marked
  "Failed after deploy" on Home, the Overview, the run's page and in
  `gitman status`, and is listed under Needs attention with the way back. The
  migration fills this in for deployments whose run is still kept.
- The Runs page narrows by status, by branch or tag and by target.
- `gitman deployments [target]`, and `--status`, `--ref` and `--target` for
  `gitman runs`.
- `gitman completion bash`.
- A run says how long it waited in the queue and for what, once it has started.
- JSON: targets carry `outcome` and `history_url`, runs carry `waited`, and
  `GET /{repo}/deployments` and `POST /{repo}/deployments/{id}/again` answer to
  access tokens.

### Changed

- A worker told to stop takes no new runs and finishes the one it has, for up to
  30 minutes; a second signal stops it at once. The bundled `compose.yaml` gives
  the worker 31 minutes to stop. See
  [Stopping a worker](docs/operator/docker.md#stopping-a-worker).
- The images of the version before the live one are kept, and its deployment
  record outlives the retention limit, so there is something to roll back to.
- A queued automatic run whose target already runs something newer ends before it
  builds, instead of at its deploy step.
- A run that is deploying is not stopped when the host runs low on disk space.
- The deployed lists are headed Version, Deployed and State, and a target's name
  leads to its history.
- On a phone, runs, deployments, commits, branches and tags are short rows
  instead of one labelled line per value.
- Sessions name the browser and system ("Firefox on Linux"); the full user agent
  is on hover.
- Every command, and every group and action of `gitman admin`, answers `--help`
  with its own usage and succeeds. A mistyped group or action is named.

### Fixed

- Confirming an action did nothing when the page had refreshed itself while the
  question was open.
- A refresh already under way when the shown list changed no longer puts the old
  list back.
- A run stopped for disk space or memory says which limit it met, with the
  numbers. Three causes shared one message.
- The terminal commands wait out a server that is briefly away, and say that they
  cannot reach it instead of that it is not a Gitman server. A request that
  starts or cancels a run is still sent only once.
- A queued run held by an unfinished operation on its repository, or by image
  maintenance on its host, says so.
- A long repository or branch name no longer pushes the other out of a line in
  the activity feeds.
- "Jump to…" prefers whole words, and the repository you are in.
- Following a list to its older entries starts at the top of them.
- A page of older runs links back to the newest.
- On tablets and small laptops the Overview and Runs tables fit their panels; the
  actions of a branch were out of sight to the right.

## [1.3.1] - 2026-12-17

Gitman 1.3.1 makes the Workers page tell the truth about a host: which images
runs can still need, how much build cache it holds and whether it is trimmed,
and the host's real name. Operations, lost runs and the terminal commands read
more plainly.

### Changed

- Required images are those of queued and running runs, of the head of every
  branch a ref rule matches, of the most recently pushed tags a ref rule
  matches in each repository, and of the run behind each target's live
  deployment. Older tags no longer count, so the base images of past releases
  stop showing as missing on the Workers page, and the prune plan may remove
  built images only they needed.
- The Branches and Tags tables call their run column "Run at head": it shows
  the run of the ref's current commit, not the ref's latest run.

### Fixed

- `gitman --help` prints the list of commands and succeeds, instead of
  calling `--help` an unknown command.
- `gitman wait` prints a run's address once, when it starts following it,
  and its outcome once, at the end. A run that had already finished printed
  both twice.
- The Workers page's build cache tile counts every host and says whether its
  cache is trimmed. It showed 0 B and "trimmed automatically" for a host whose
  trimming was off.
- A Docker host is named as Docker names it. A worker running in a container
  showed the container's ID as the host's name.
- The Workers and Operations pages name operations ("Prune images", "Trim
  build cache") and hosts, instead of showing internal kinds and IDs.
- A run whose worker was stopped before it finished says so. It was reported
  as if the worker had stopped responding.

## [1.3.0] - 2026-12-17

Gitman 1.3.0 answers the questions a deploy raises from a terminal, without a
browser or access to the server: what is live, did my push ship, why did it
fail, run it now, and put the previous version back. `gitman wait` and its
siblings use the access token Git already stores, and the run pages answer JSON
to that token. Runs started with a token show its name.

### Added

- Runs from a terminal: `gitman status`, `runs`, `wait`, `log` and `run`, run
  inside a checkout, show what is live, follow a push to its outcome, print a
  run's output, and start, re-run and cancel runs. They find the Gitman remote
  and the credential Git already stores for it, and need no setup. `wait` and
  `run` exit 0, 1, 2 or 3 for passed, failed, cancelled or no answer, and print
  the tail of a failed step. See [From a terminal](docs/user-guide.md#from-a-terminal).
- Access tokens reach the repository overview, the run pages and the live
  stream, as HTTP Basic credentials: a read token to follow runs, a write token
  to start, re-run and cancel them on refs its owner may push. Asked for
  `application/json`, those pages answer JSON. Every other page ignores a token.
  See [access tokens on the web](docs/operator/security.md#access-tokens-on-the-web).
- The Runs page takes `?commit=` to list one commit's runs.
- A run started with an access token records the token's name, and the run's
  page and the feeds show it beside the person's.
- `git push` says how to follow the runs it started from the terminal.
- Every response carries a `Gitman-Version` header.

### Fixed

- A running run's time and its running step's count up by themselves on the
  run's page, together, instead of standing still until the next step starts.
- `gitman doctor` and backups no longer report a schema drift on a database
  whose collation orders names with underscores differently from `C`.
- A run's page no longer fails when a worker claims the run while the page
  loads.

## [1.2.0] - 2026-12-13

Gitman 1.2.0 gives each run its own Docker socket, so containers a build starts
are capped and cleaned up with the run, and adds instance variables every
pipeline gets. The activity feeds put a push, its run and its deployment on one
line, deployments are compared with the ref their target follows now, and
`gitman doctor` checks the live schema against what the migrations produce. It
is built with Go 1.27.5 for its standard-library security fixes.

### Added

- Instance variables: environment variables an admin sets once for every
  pipeline, on the new **Variables** page or with `gitman admin variable`. A
  pipeline's own `env`, its target's `env` and its secrets override them. A run
  keeps the values it was created with, and its page lists them.
- A build step with Docker access talks to the daemon through the run's own
  socket. Each container it creates is capped to the step's memory, CPU and
  process limits, and the containers, networks and volumes it creates are
  removed when the run ends, including after a worker crash. A container that
  mounts the daemon's socket gets the run's, so tools that start their own
  containers stay inside the same bounds. Deploy steps keep the daemon's socket.
- `GITMAN_WORKSPACE_HOST` gives a Docker-enabled step the checkout's path on the
  host, for the containers it starts to mount.
- `GITMAN_HOST_MEMORY_MIN_MIB` (default `512`) makes the worker claim no new run,
  and stop the run it is executing, while the host's available memory is below
  the floor. A deploy step is left to finish. `0` disables the guard.
- `gitman doctor` checks that the daemon is reached through a local socket and
  that a run's socket path fits under the workspaces path.
- `gitman doctor` compares the live database schema with the one this version's
  migrations produce, so a column, index or constraint changed by hand is
  found even when every migration is recorded as applied. A backup's manifest
  records the schema's fingerprint, and backup and restore warn about a drift.
- The Workers page lists the deployment targets still owned by a run of a
  worker that stopped responding, and an admin can release that worker there,
  as `gitman admin worker release` does.

### Changed

- Removing a container also removes its anonymous volumes, such as those an
  image's `VOLUME` declares.
- A push and the run and deployment it started share one line in the activity
  feeds, instead of three lines that push older activity out of view. A push
  line on Home leads with the branch or tag, so a narrow panel cuts the
  person's name rather than the ref.
- A deployment is compared with the branch or tag its target follows now, not
  the one it was last deployed from, so a target moved from `develop` to
  `main` shows how far `main` is ahead.
- The Runs table shows each commit's subject beside its hash.

### Fixed

- On a phone, a push line's runs no longer overlap its text.
- The repository page's branch names are no longer cut to a few letters by the
  Updated column.
- The Variables page shows a long value whole instead of cutting it off.
- Retention removes the object quarantine a push leaves behind when its
  receive-pack is killed, once it is a day old. Git never removes it.

### Security

- Built with Go 1.27.5, which fixes GO-2026-7037, GO-2026-7038, GO-2026-7049,
  GO-2026-7051 and GO-2026-7052 in `net/http`, `net/http/httputil` and
  `encoding/json`. The image builder defaults to `golang:1.27.5-alpine`.

### Upgrading

- Gitman's own pipeline now requires `golang:1.27.5-alpine` on the worker
  host. Load it there before pushing a release tag.
- Containers a build step starts are now capped to `GITMAN_STEP_MEMORY_MIB`,
  `GITMAN_STEP_CPUS` and `GITMAN_STEP_PIDS` (2 GiB, 2 CPUs and 256 processes by
  default). A pipeline that runs a heavy build in a nested container, such as a
  parallel `make`, may need higher step limits or less parallelism.
- A worker refuses to start when `DOCKER_HOST` names anything but a local socket,
  or when its workspaces path is too long for a run's socket; `gitman doctor`
  reports both.
- Migration `0003` adds instance variables and an index for deployment
  comparisons. It runs on start, as before.
- A database schema changed outside Gitman now fails `gitman doctor`. Undo the
  change, or restore a backup taken before it.

## [1.1.1] - 2026-11-24

Gitman 1.1.1 fixes build-cache enforcement when the Docker client has no
buildx plugin and removes horizontal scrolling from Home's repository and
deployment panels.

### Fixed

- Build-cache enforcement probes the Docker client and uses
  `--max-used-space` when it is available, otherwise the legacy
  `--keep-storage` ceiling. The image does not bundle buildx, so the previous
  flag failed on every worker.
- Home's repository table and the deployment panels on Home and a repository's
  Overview use fixed, wrapping columns instead of a horizontal scroller, at
  every width from 320 to 1920 pixels.

## [1.1.0] - 2026-11-24

Gitman 1.1.0 fixes build-cache enforcement on Docker 29, restores deployment
comparisons after an upgrade, and makes rule editing and destructive commands
safer. It adds a scriptable backup-readiness check and clearer cache reporting,
and requires Go 1.27.4 for the `net/http` security fix.

### Added

- `gitman admin maintenance status --require-ready` fails until the instance is
  ready for a backup; plain `status` reports `maintenance` and `backup_ready`
  and exits 0.
- The Workers page shows reclaimable cache, a shared-cache floor advisory, and
  the last attempted trim separately from the last successful one.

### Fixed

- Build-cache enforcement now uses Docker's `--max-used-space` cap instead of
  the deprecated `--keep-storage`/reserved-space flag, and reports a shared
  cache floor as an advisory instead of a permanent failure.
- Cache enforcement and after-deploy image automation now run after a run
  releases the host execution lock, so they actually execute.
- Image retention matches `v`-prefixed deployment versions to unprefixed tags
  and no longer protects a repository's newest tag because a different target
  recorded a commit-hash version.
- Removing one tag of a multi-tag image reports it as untagged and frees no
  bytes until the last tag is removed.
- Failed image operations are retried with backoff and a bounded attempt count
  instead of being re-claimed in a tight loop.
- Deployment source refs are backfilled from their originating runs, restoring
  comparisons for existing deployments.
- An inadmissible manual run no longer cancels queued work for its ref, and the
  Run form refuses a run that admission would fail immediately.
- Backup and restore no longer pass the encryption key or ambient credentials
  to `pg_dump`/`pg_restore`, check the client version before touching data, and
  stage repository extraction so a failed restore can be retried.
- Pending migrations run only after an existing installation's repository
  storage is verified, so a wrong data directory cannot make an upgrade
  irreversible.
- Automatic `git gc` skips while a push holds the repository lock and uses the
  full GC budget.
- A symlinked data directory no longer rejects every push.
- Home's blocked-run count is limited to repositories the person can read.
- Activity names command-line and automatic actors instead of "someone" and
  distinguishes a failed image prune from a successful one.
- Account pages and repository content are served with private, non-storable
  cache headers; empty or failed raw downloads no longer return a misleading
  200.
- Browser dialogs keep their deep link across reloads; bootstrap accounts no
  longer see token actions that silently redirect; self-demote and self-revoke
  end on a page the person can see.
- Several form validation errors, accessible names, keyboard focus and mobile
  feed wrapping were fixed.

### Changed

- `gitman admin rule set` edits the existing rule by default and changes only
  the flags given; `--replace` resets the whole rule, so adding `--run` cannot
  silently reopen pushes to everyone.
- `gitman admin repo delete` requires `--confirm`.
- A database migration backfills existing deployment source refs, adds the
  index comparisons use, and records the last cache-trim attempt separately
  from the last success.
- Go 1.27.4 is the minimum toolchain; the image builder defaults to
  `golang:1.27.4-alpine`.

## [1.0.4] - 2026-11-18

Gitman 1.0.4 makes release artifact verification independent of file modes.
There are no application behavior or database schema changes.

### Fixed

- The release artifact validator now runs the shipped binary from a temporary
  copy, so it verifies a downloaded artifact set whose execute bit was dropped
  in transit instead of failing with "Permission denied".

## [1.0.3] - 2026-11-18

Gitman 1.0.3 makes the browser check for scroll restoration on live pages
reliable. There are no application behavior or database schema changes.

### Fixed

- The scroll-restoration check in the browser acceptance suite now gives the
  Activity panel a scrollable viewport under the site's content-security
  policy, and confirms the panel was actually replaced before asserting its
  scroll position. It no longer fails when the panel has nothing to scroll.

## [1.0.2] - 2026-11-18

Gitman 1.0.2 fixes the release and installation workflow. There are no
application behavior or database schema changes.

### Fixed

- Corrected the Docker Compose temporary-filesystem mount so Docker can start
  the production services without interpreting mount flags as paths.
- Validated changelog and in-app release notes against the requested version
  before running expensive release builds or attempting publication.
- Made source-archive verification resilient to shell pipeline termination on
  larger archives.

## [1.0.0] - 2026-11-17

Gitman's first stable release establishes a clean database schema and a
consistent self-hosted Git and Docker CI/CD experience. It preserves the
existing Git, pipeline, worker and permissions architecture.

### Changed

- Consolidated the initial PostgreSQL schema for new installations; future
  releases add numbered migrations rather than changing shipped SQL.
- Improved Git ref admission, repository-operation recovery, deployment source
  tracking, and worker shutdown behavior.
- Made credential creation and reset refresh-safe, with one-time display;
  tightened validation and status-message authenticity.
- Improved repository navigation, activity readability and error-line
  navigation within pipeline logs.
- Removed obsolete upgrade paths, compatibility redirects and automatic
  expiration of queued runs waiting for required Docker images.

## [1.0.0-beta.28] - 2026-10-28

Beta 28 completes the beta 27 follow-up: live runs keep up with fast step
changes, and the Images and Workers pages are usable from the keyboard and a
screen reader.

**Installation:** this release has no schema change. Existing beta 27 and
beta 26 databases upgrade in place, and rolling back to beta 27 is safe.

### Fixed

- **Run pages follow fast step changes**: a run page refreshes once when its
  live stream opens, closing the gap between rendering and subscribing. A run
  that moves through build and test steps quickly no longer leaves the output
  on an earlier step.
- **Images and Workers are accessible**: the Workers link in the Images host
  summary is underlined, and the scrollable Workers table and its Images cell
  are keyboard-focusable and named for assistive technology.

## [1.0.0-beta.27] - 2026-10-28

A small follow-up to beta 26 for fast live runs and the admin pages.

**Installation:** this release has no schema change. Existing beta 26 and
beta 25 databases upgrade in place, and rolling back to beta 26 is safe.

### Fixed

- **Run pages follow fast step changes**: a run page refreshes once when its
  live stream opens, closing the gap between rendering and subscribing. A run
  that moves through build and test steps quickly no longer leaves the output
  on an earlier step.
- **Images and Workers are accessible**: the Workers link in the Images host
  summary is underlined, and the scrollable Workers table is keyboard-focusable
  and named for assistive technology.

## [1.0.0-beta.26] - 2026-10-28

The last beta before the release candidate: safer image pruning, stronger
recovery from interrupted work, and bounded accounts, repositories and
downloads.

**Installation:** this release has no schema change. Existing beta 25
databases upgrade in place, and rolling back to beta 25 is safe.

### Added

- **Images page by host**: a summary of every Docker host with its inventory
  freshness, ready and stopped workers, build-cache state and missing required
  images, followed by **Required**, **Built** and **Other** tabs. Built images
  have a reviewed prune plan, and image operations are listed on
  **Operations**. Long refs and reasons stay readable with the keyboard and on
  a phone.
- **Full cache state on the command line**: `gitman admin images list` prints
  the cache policy, last prune, reclaimed bytes and any enforcement error, the
  same details the Images page shows.

### Changed

- **Image work uses only what was reviewed**: the Images page submits the refs
  and IDs it showed, and the service intersects them with a fresh plan, so an
  image that became prunable after the page rendered is never removed unseen.
  The worker re-reads the inventory and the required set before acting and
  re-checks a tag's ID immediately before removing it.
- **Image facts follow the current head**: a run's pipeline bytes are used only
  while it is the latest run for the current ref, and the snapshot is bounded.
  Incomplete facts disable built-image pruning and image removal instead of
  acting on a stale pipeline.
- **Runs wait for the host**: a worker takes the shared image-execution lock
  before claiming a run, so a long prune leaves work queued instead of
  consuming a run's deadline. A stopped worker's old workspace root no longer
  blocks a new worker on the same host.
- **Bounded accounts and repositories**: a person keeps at most 20 sessions and
  50 access tokens, with the oldest removed on creation; stored user agents
  are truncated to 512 bytes. Anyone signed in can create up to 100
  repositories and 10 per hour, repository lists are capped, and creating a
  repository checks the disk reserve first.
- **Bounded downloads and live work**: raw file views refuse a blob over 1 GiB
  and point to a Git clone; a scoped live stream discards notices for other
  runs before re-authorizing; push failures no longer echo internal errors to
  the pusher.
- **One linter version**: `make verify` and the release workflow use
  golangci-lint v2.15.0 from one default, which reads Go 1.27 export data.

### Fixed

- **Interrupted deletions recover**: a pending repository delete whose
  directory was already removed no longer prevents startup; recovery finishes
  it instead of refusing to bind storage.
- **Pushes and backups no longer overlap**: admission is held for the whole
  receive-pack request, and new repositories disable receive.autogc, so a
  backup cannot archive a repository while quarantine packs are still moving.
- **Live pushes cannot be abandoned**: recovery no longer records a
  mutation-lock timeout as a failure, and abandoning an operation takes the
  same lock and re-checks its Git receipt first.
- **Deployment owners survive retention**: a worker that still owns a
  deployment target is kept, so the documented release path and backups keep
  working after its run finishes.
- **Runs rejected at creation have no phantom steps**: a run stopped by the
  pending-run budget is finished without inserting steps no worker could claim.
- **Stale image hosts expire**: inventories from decommissioned hosts and
  their unfinished image operations are cleared after 30 days with a clear
  error, and log retention works in smaller batches.
- **Clone redirects are repository-local**: an escaped repository name cannot
  turn the `.git` clone URL into a protocol-relative redirect off-site.
- **`images` is a reserved repository name**: the literal `/images` admin route
  can no longer be shadowed by a repository; the username `images` remains
  available.
- **Live pages keep their place**: Home and Repository panels remember their
  scroll position across a live update, and revoking the session you are using
  warns that you will be signed out.
- **Admin pages are in the browser pass**: Images tabs, Workers, Sessions,
  Operations and What's new are screenshotted and scanned for accessibility,
  the account smoke check expects the Sessions tab, and archive cancellation
  is deterministic.
- Documentation now says which admin commands belong in the web container,
  which need the worker's Docker socket, and which need a native host, and
  records the session, token, repository and raw-download limits.

## [1.0.0-beta.25] - 2026-10-28

The running version and its notes are in the account menu, and image inventory
and the build-cache limit work on Docker 29.

**Installation:** this release has no schema change. Existing beta 24 databases
upgrade in place, and rolling back to beta 24 is safe.

### Added

- **What's new**: the account menu shows the running version, and opening it
  lists the notes for this version with older releases below. The notes are
  curated in `internal/web/releasenotes.json`, separate from this changelog.
  `changelog` is now a reserved repository name.

### Changed

- Gitman's own pipeline declares its image and keeps the two newest tags, so
  older builds are pruned instead of accumulating.

### Fixed

- A worker now reads `docker system df` the way Docker 29 prints it, with every
  column as a string. In beta 24 the read failed, so no image inventory was
  published and the build-cache cap was never enforced.

## [1.0.0-beta.24] - 2026-10-27

Image inventory, retention and build-cache management.

**Installation:** this release adds migration `0005_images.sql`, which creates
the per-host image inventory and extends the operations journal for
host-targeted image work. Existing databases upgrade in place when `web` or
`worker` starts. Pipelines that build images should declare them under
`images:`; an undeclared image is still inventoried but is never pruned
automatically. A server running an earlier beta rejects `images:`, so upgrade
Gitman before adding it to pipelines.

The Gitman image is now built on Alpine. A host that builds it needs
`golang:1.27-alpine` and `alpine:3.24` locally in place of
`golang:1.27-bookworm` and `debian:bookworm-slim`, and the `DEBIAN_MIRROR` and
`DEBIAN_SECURITY_MIRROR` build arguments are replaced by `APK_MIRROR`.

### Added

- **Image inventory and retention**: pipelines declare built images under
  `images:` with an explicit `keep` of 1–50. Workers publish each Docker host's
  inventory; the admin **Images** page and `gitman admin images list` show
  required, built and other images with their reason, size, age, in-use and
  deployed state and whether they are prunable. Required images, in-use images
  and the deployed version are protected. `gitman admin images prune` and
  `images remove` are dry runs unless given `--confirm`, then queue durable
  work for the owning worker.
- **Missing-image checks**: `gitman admin images missing` lists required images
  no ready worker advertises, with the pipelines that require them, and exits
  non-zero when anything is missing. The Images page shows the same warning.
- **Image automation**: `GITMAN_IMAGE_AUTOMATION` selects `off` (the default),
  `after-deploy` or `low-disk`. Automatic pruning removes only built images
  beyond their keep count.
- **Bounded build cache**: workers enforce a 3 GiB / 7 day cache policy by
  default after Docker runs and periodically, using `docker builder prune
  --all` with a storage cap and an age filter. It is tunable with `GITMAN_IMAGE_CACHE_KEEP_GIB`,
  `GITMAN_IMAGE_CACHE_MAX_AGE_HOURS` and `GITMAN_IMAGE_CACHE_ENABLED`, and
  manual `admin images prune --cache` uses the same path. Inventory and the
  Images page show cache size, policy, last run and reclaimed bytes.
- `gitman admin images list --json` for scripts.

### Changed

- **Smaller image on Alpine**: the runtime is `alpine:3.24` with `git`,
  `curl`, `ca-certificates` and `tzdata`, and the builder is
  `golang:1.27-alpine`. The binary is built with `CGO_ENABLED=0` and the Docker
  client is the Docker project's static binary, so nothing depends on glibc.
  The user and group are still UID/GID 1000.
- `repository_operations` now also carries host-targeted image operations;
  **Operations** shows both repository recovery and image work, and image
  removal/cache results are per image.
- Worker readiness still advertises available images; the Images page is the
  full inventory, not just that claim-routing list.
- Documentation for Docker disk use, pipeline `images:`, the CLI, settings,
  security bounds and troubleshooting now covers image retention and the build
  cache. The "no caches" wording now distinguishes Gitman caches from the
  worker's local BuildKit cache.

## [1.0.0-beta.23] - 2026-10-27

The last beta before 1.0: security and stability fixes, repository maintenance,
session management, and a read-only diagnostic command.

**Installation:** this release adds ordinary schema migrations (session
details, activity visibility and two indexes). Existing beta 22 databases
upgrade in place when `web` or `worker` starts.

### Added

- **Repository maintenance**: a Maintenance tab on a repository's Settings
  page shows its disk usage and runs `git gc`. `gitman admin repo size` and
  `gitman admin repo gc` do the same from the command line, and `repo list`
  shows each repository's size. Pushes wait for maintenance instead of
  interleaving with it.
- **Sessions**: the account page lists every signed-in browser with its
  address, device, last-seen time and expiry, marks the current one, and can
  revoke each. Admins get a **Sessions** page beside **People**; admin
  revocations are recorded in Activity. `gitman admin session list` and
  `session revoke` expose the same, and `gitman admin token list` shows a
  person's tokens and their last use.
- **`gitman doctor`**: a read-only check of config, data directory and free
  space, database and schema version, Docker and registered workers. It is safe
  beside a live web or worker; warnings exit 0, failures exit 1.
- `gitman admin worker release --confirm <worker-id>` releases the bookkeeping
  of a worker whose host is gone for good, after the operator confirms its
  containers are stopped.
- `gitman admin operation abandon --reason TEXT <id>` releases a repository
  whose operation recovery has failed, when the operation has no Git receipt
  proving it changed Git. It is audited and leaves Git and database rows for
  inspection.
- Compose memory limits for web, worker, database and proxy, log rotation on
  every service, a Caddy health check, and an explicit worker environment that
  no longer receives the whole `.env` file.

### Changed

- Sign-in admission moved behind body reading and authentication, with login and
  logout exempt, so stalled unauthenticated requests can no longer take every
  maintenance slot. Mutation admission now waits at most three seconds before
  answering 503.
- Login attempts are reserved before bcrypt runs, IPv6 clients are counted by
  /64, and one username is limited across addresses as well as per address.
  Wrong current-password checks on the account page are limited too.
- A worker fetching a run's commit can use capacity reserved from ordinary Git
  requests, so a burst of clones cannot fail a run with a 503. Git slots are
  taken after authentication.
- A binary refuses to start against a database schema newer than the migrations
  it embeds, and reports pending or ahead migrations to `doctor`.
- Git pin reconciliation has its own per-repository budget, accepts a much
  larger audit window, and runs `gc --auto` outside the repository mutation
  lock. Retention phases now run independently with separate budgets.
- Stale repository trash is swept hourly, not only at startup. A failed orphan
  quarantine is logged instead of stopping web.
- Admin-only person and repository-deletion events no longer appear in every
  member's Home feed. Deleting a restricted repository no longer announces its
  name to members.
- The `field` template disables autocapitalisation and spellcheck for text
  inputs, the copy button works on plain-HTTP installs, and a dialog no longer
  closes when a drag starts inside it and ends on the backdrop. Token creation
  offers 180- and 365-day expiries, matching the documented maximum.
- Pipeline timeout errors explain that a unit is required (`20m`, not `20`), and
  `gitman check` warns when Docker or deploy targets need a ref rule.
- Panel scrolling: the wheel now scrolls a dashboard panel when it is over a
  table cell, not only over the gaps between cells. On phones, the run log no
  longer traps page scroll at its end.
- Documentation now covers upgrades, Docker image pruning and backup tooling,
  pipeline limits, fixed settings, trusted-proxy lockout, HSTS, session and
  token revocation, and the remaining secret-masking limits. The release promise
  is an in-place upgrade from any 1.0 release candidate to 1.0.

### Fixed

- A disk check that outlives its five-second walk no longer kills a run with a
  misleading "worker was shut down" reason; the tick is skipped, and a real
  budget breach still stops it.
- Expired access tokens are pruned with expired sessions.
- Worker readiness now uses one one-minute threshold everywhere, while a run is
  failed only after five minutes without a heartbeat.
- `admin worker list`, which never existed, is gone from the docs; cleanup and
  release are the worker commands.
- The SQL comment claiming all Git reads precede a push transaction was
  corrected; ref indexing still reads Git inside it.
- Pending-operation checks and retention scans use new indexes for pending
  logs and completed operations.
- Generated-password responses are documented as one-shot: refreshing the page
  re-submits the action.

Known gaps are listed in [ROADMAP.md](ROADMAP.md#later): no TTL for queued runs
with images no worker has, retention does not truncate stored pipeline bytes,
and CI does not start the full Compose stack.

## [1.0.0-beta.22] - 2026-10-02

Refs and history: managing branches, tags and revisions from the web.

**Installation:** this release uses a new database baseline. It does not
automatically upgrade an existing beta 21 database.

### Added

- **Commits** is a section of its own: a branch's, tag's or commit's
  commits, filterable to a path from the file browser, with each commit's
  run, the branches and tags at it and a merge marker. Choosing a ref
  changes the list in place.
- Compare any two branches, tags or commits on the same page: choose what
  to look at and what to compare it with, and see how far apart they are,
  the commits between, and the files they change, in two tabs: the commits,
  and one list of changed files that each open to their diff, with Expand
  all and Collapse all. Two tags show what a release added. Each deployed
  target on the Overview counts the commits it has not shipped and links to
  them, and each branch says how far it is ahead of and behind the default
  branch.
- The Overview lists what is deployed and how many commits each target has
  not shipped, and strips the default branch's latest runs. Home lists every
  repository with the latest commit and run of its default branch, and what
  is deployed where, beside a small **Needs attention** card that appears only
  when a default branch's run failed, runs wait for a worker, a target is
  behind, or a push was refused this week.
- **Activity** for each repository: every ref change (created, pushed,
  force-pushed, deleted, tag moved), who made it and the run it started,
  with runs, what was shipped and settings changes. The Overview shows the
  newest and links to all of it. Pushes from before this release show a
  force-push as a plain push.
- A push Gitman refuses is recorded, and shows in Activity with who pushed
  and the reason for each ref. The lines Git prints to the pusher are
  unchanged.
- Delete a branch or tag from its row on the Overview. The button shows
  only where a push deleting it would be accepted, it is checked again on
  the server, and a branch's confirmation says whether it is merged into
  the default branch. It is recorded like a pushed delete, so it shows in
  Activity.
- Download a branch, tag or commit as a `.tar.gz`, from **Download** next
  to the ref picker on Files; the `.zip` is at `/<repo>/archive/<ref>.zip`.
  It is streamed from `git archive`, follows the repository's read access,
  and shares the limit on concurrent Git requests.

### Changed

- Let mobile metadata cards wrap their full content and controls, keep panel
  headings and toolbars within narrow screens, and make dialog forms scroll
  within the available height. Desktop dashboard sizes and compact rows remain.
- Keep the self-hosted tag pipeline focused on building the image, smoke-checking
  its embedded version, and reporting its image and version. Full verification runs
  in GitHub Actions.
- Remove bundled PostgreSQL tools and the PostgreSQL image build dependency.
  Backup and restore use tools installed on the host.
- Backup integration checks restored reader grants and revocation, token scope,
  secret values, completed logs and deployments, and pinned historical source.
- Check theme radio states and accessibility with the account menu open.
- Remove the session-specific implementation checklist from the documentation.

- A theme switch in the account menu: the system's theme, light or dark,
  kept in the browser.
- Files is no longer in the repository's nav, and has no Code and History
  tabs: the file browser is a step down from the Overview, from a ref's name,
  **Browse files**, or a commit. **Commits** on a file or
  directory lists the commits that changed it, and old `?tab=history`
  addresses redirect there. Comparing two refs moved onto Commits, and
  `/compare/<base>...<head>` addresses redirect there. The Overview lists
  branches and tags one under the other, not as tabs.
- The Runs table shows each run's commit, who started it, how long it
  took, and the target it shipped to.
- Tables show only the columns that have something in them: a repository
  with no runs has no run columns on its Overview, and the commit list has
  no Run column until a commit has one.
- Tags are listed newest version first, in the Overview and in the
  pickers. A push that creates, moves or deletes many refs at once is one
  line of Activity that names the newest and counts the rest.
- Home and the Overview fit the window: their panels share its height and
  scroll inside themselves, whether empty or full. Every page's tables
  and panels have a titled header with their action beside it, and Commits
  and Runs no longer repeat the active tab as a heading.
- Home no longer has a Running now panel: a run in progress shows on its
  repository's row.
- The Run dialog chooses its branch or tag with the same searchable list as
  Commits. The activity feed and the page itself no longer both scroll.
- A deployment shows its version only when it isn't its commit. A branch
  deploy no longer shows the same commit twice on the Overview and Home.

### Fixed

- Give repository recovery a full execution budget after acquiring its mutation
  lock, so a recoverable push cannot be wedged by the short lock-wait timeout.
- Retry recording a run's end without rewriting its valid summary after transient
  database failures.
- Give the serialized race-test suite enough time for production-cost password
  hashing and integration-heavy web tests.
- Use PostgreSQL 18 consistently in the default Compose setup, CI and release
  integration checks.
- Reject stale ref updates and unreadable commit metadata before recording push
  intent. Recovery closes unapplied ref conflicts so later mutations can proceed.
- Index nested annotated tags by their fully resolved commit, and normalize NUL
  and invalid UTF-8 in metadata stored in PostgreSQL.
- Preserve full Docker container IDs during receipt recovery and cleanup.
- Allow build output to disappear during disk monitoring without cancelling the
  run or reporting a false budget violation.
- Keep integration evidence separate from release downloads and checksums.

- A repository's clone address (`/<repo>.git`), opened in a browser, goes
  to the repository instead of a 404.

## [1.0.0-beta.21] - 2026-09-28

A rewrite. Gitman is rebuilt around PostgreSQL, Git over HTTPS and
Docker-based pipelines, keeping what beta 1–20 taught and dropping what
it didn't use.

**Upgrading:** there is no migration from beta 20. Its SQLite database and
repository layout are not read by this version: install fresh, recreate
people, repositories and rules, and push repositories again.

### Added

- PostgreSQL as the only data store. Web and workers coordinate through
  it alone, so any number of workers can run.
- Repository read access: visible to everyone signed in, or restricted to
  named readers and admins. A restricted repository is invisible to
  anyone else, in Gitman and over Git.
- Ref rules per branch or tag pattern: who may push, force-push and
  delete, and whether a push runs the pipeline, ships to a target, gets
  secrets and gets Docker. A default push policy covers refs no rule
  matches.
- Pipelines in `.gitman.yml`: steps in Docker containers, targets per
  branch or tag pattern, `when:` per step, `requires:` for images that must
  be on the host, a run summary, and deployment records shown on Home and
  each repository.
- Run a branch or tag by hand from the Runs page or its row on the
  Overview; Run again on any run, which on an older one rolls back.
- A push that starts no run says why, and a queued run says when no
  worker is online.
- A History tab on every file and directory; at the root, the branch's
  commits.
- An admin can change a repository's default branch; until it is pushed,
  Files and the Overview say so instead of showing a 404.
- Live pages: Home, the Overview and run pages update themselves, and a
  run's output streams.
- A command palette (Ctrl K) and a no-script Jump to page.
- Access tokens with read or read-and-write scope and an expiry, as the
  password for Git over HTTPS.
- `GITMAN_LOG_LEVEL` and `GITMAN_LOG_FORMAT`, and `GITMAN_TRUSTED_PROXIES`
  for client addresses behind Traefik and a CDN.
- Retention of finished runs (`GITMAN_RETENTION_DAYS`); each ref's latest
  run and every deployment are always kept.

### Changed

- Deployment is Docker Compose behind the host's Traefik, with PostgreSQL
  on the host's `data` network. The image is Debian-based, builds from
  mirrors given as build arguments, and needs no internet on the server;
  Gitman's own pipeline builds it on every `v*` tag.
- Every run is of a branch or tag. Running a bare commit, which no rule
  applied to, is gone.
- The web interface was redesigned for daily use: denser, keyboard-
  friendly, accessible, and light and dark.
- The web server's database pool and Git over HTTP concurrency are
  bounded, and answer `503` with `Retry-After` instead of hanging when
  busy.
- Stopping web with a page open no longer waits out the grace period,
  and a second Ctrl+C stops it at once.

### Removed

- SSH access, collaborators (replaced by readers and ref rules),
  self-registration, pipeline artifacts and caches, the audit page, the
  admin backup command (back up with `pg_dump`), and SQLite.
- Archive downloads, for now: see the [roadmap](ROADMAP.md).

### Security

- pgx v5.11.0 and golang.org/x/text v0.42.0, past GO-2026-5004 and
  GO-2026-5970.

## [1.0.0-beta.20] - 2026-09-11

### Changed

- Go 1.27 everywhere, and golangci-lint v2.13.2 for it.

## [1.0.0-beta.19] - 2026-09-11

### Changed

- CI builds use regional Debian and Go mirrors.
- GitHub Actions use Go 1.27.

## [1.0.0-beta.18] - 2026-09-10

### Added

- Access tokens with scopes, a finite expiry and last-used time.
- An audit trail of sign-ins, people, SSH keys, repositories and
  collaborators, and a security activity page that never shows secrets.
- Git over HTTP concurrency limits with `Retry-After`, and bounded
  repository browsing and diffs.
- Worker health, queue depth, storage admission and entry-count limits,
  and resource-limit and CI storage settings.
- Retrying a CI run.

### Fixed

- Sign-in throttling is per username and address.
- Repository settings are owner-only.
- Workers requeue and release leases cleanly when Docker is unavailable.
- The source archive tolerates tracked files deleted from the checkout.
- `GITMAN_GIT_RECEIVE_MAX_BYTES` is capped at 10 GiB.

## [1.0.0-beta.17] - 2026-08-18

### Added

- Inspectable pipeline runs, commit diffs and source navigation, in one
  unified repository interface.

### Changed

- Clear boundaries between the web, repository, CI and worker parts.
- Requires the patched Go 1.26.6 toolchain.

### Fixed

- Deterministic ordering of records with the same timestamp.
- Exact-run and durable-trigger semantics in CI.
- Diff rendering is bounded, and health probes are stable.

## [1.0.0-beta.16] - 2026-08-18

The first build of the beta 17 work, replaced the same day.

## [1.0.0-beta.15] - 2026-07-14

### Added

- Durable run controls and delivery: queued runs survive restarts and
  keep their order.
- Repository settings with guarded deletion.
- Continuous verification on GitHub.

### Changed

- Invalid runtime settings are rejected at startup.
- SSH keys must be canonical and unique.

## [1.0.0-beta.14] - 2026-06-23

### Added

- Glob patterns in trusted ref rules.
- A redesigned interface without Water.css or HTMX.

### Changed

- The Docker image is tagged from the Git tag.

### Fixed

- Runner failure logs, and the web manifest's icon paths.

## [1.0.0-beta.13] - 2026-06-23

### Changed

- The Docker image is based on Debian, so it builds from Debian mirrors.

## [1.0.0-beta.12] - 2026-06-23

### Added

- Downloading a CI run's full log.
- A favicon.

## [1.0.0-beta.11] - 2026-06-12

### Added

- Ref rules: only trusted refs run pipelines, and pushes cancel older
  queued runs.
- `gitman version`.

### Security

- Hardened Git over HTTP and sessions, bounded receive-pack input and
  safe hooks.
- A guard against unsafe files in the source archive.

## [1.0.0-beta.10] - 2026-06-11

### Fixed

- Rolled back a broken GitHub Actions change.

## [1.0.0-beta.9] - 2026-06-11

### Added

- Opt-in Docker socket access for pipelines, with its security boundary
  documented.
- Release builds are validated, and a Docker image archive is published.

### Fixed

- Startup retries transient SQLite locks.

## [1.0.0-beta.8] - 2026-06-10

### Fixed

- The self-hosted CI runner image, its Go proxy fallback, and running
  from the runner's tmpfs.
- The log keeps its scroll position while refreshing.

## [1.0.0-beta.7] - 2026-05-30

### Changed

- Pipelines are containerized YAML, replacing host scripts.
- A public URL setting and CI runner controls.

### Fixed

- Sessions, cookies, CSRF and sign-out; atomic migrations; consistent,
  symlink-safe backups; stricter ref resolution; atomic SSH key updates;
  long Git over HTTP transfers; attempt-scoped CI leases.

## [1.0.0-beta.6] - 2026-05-19

### Added

- Browsing tags, with ref validation.

### Fixed

- Archive downloads of refs with slashes; checking for `git` at startup;
  an 8-character minimum password; SSH key validation; expired sessions;
  artifact size limits; claiming each CI run exactly once.

## [1.0.0-beta.5] - 2026-05-15

### Fixed

- Git over HTTP in the Docker image.

## [1.0.0-beta.4] - 2026-05-15

### Fixed

- The release artifact name.

## [1.0.0-beta.3] - 2026-05-15

### Changed

- No Windows builds.

## [1.0.0-beta.2] - 2026-05-15

### Added

- CSRF protection, per-repository webhook secrets for CI, versioned
  database migrations, optional self-registration, and CI artifacts on
  the run page.
- Release builds for several platforms and a GHCR image.

## [1.0.0-beta.1] - 2026-05-07

The first release: repositories over Git over HTTP and SSH, a web
interface for files, commits and archive downloads, access tokens,
collaborators, host-script CI with secrets, artifacts and a worker, an
admin CLI with backups, and SQLite.
