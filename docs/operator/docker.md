# Docker deployment

Gitman requires Go 1.27.5 for its standard-library security patches. The image defaults to
`golang:1.27.5-alpine`; a worker that builds with `--pull=false` needs that base
image preloaded.

The standalone Compose configuration includes PostgreSQL, web, a worker,
and initialization of the data directory. It needs no external Docker
networks or pre-existing reverse proxy. Copy `.env.example` to `.env`, set
a database password and an absolute host data directory, then run:

```sh
docker compose up --build -d
docker compose exec web gitman admin person add --admin alice
```

Web listens on `127.0.0.1:8080` by default. PostgreSQL is published only on
loopback, at configurable `GITMAN_DATABASE_PORT` (default 5433). The web
health check uses readiness; workers wait for web and database readiness.

For public HTTPS, set `GITMAN_DOMAIN` to a domain pointing to this server:

```sh
docker compose -f compose.yaml -f compose.production.yaml up --build -d
```

The production example adds Caddy on ports 80 and 443. Its certificate and
configuration storage persist in named volumes. Keep the app's published
port bound to loopback. When you configure trusted proxies for client-IP
forwarding, use the actual proxy addresses or network; do not trust all
addresses.

Workers fetch from `http://web:8080`. Service names stay within the Compose
project; there are no fixed container names or external network names.
Scale workers with `docker compose up -d --scale worker=3`.

Every worker controls the host Docker socket and is root-equivalent on that
host. Pipeline images and required images must already be present there;
Gitman never pulls them. Step limits apply to the step container and, through
the run's own Docker socket, to each container a build step creates; those are
removed when the run ends. Deploy steps get the daemon's socket. The data path
is mounted at the identical absolute path inside and outside the worker because
step containers bind-mount workspaces, and the run's socket, by host path. A
run's socket lives in its workspace, so the workspaces path plus 49 bytes must
fit in a socket path's 107; `gitman doctor` and the worker check this at start.

The worker gets an explicit environment rather than the whole `.env`, so the
database password variable is not handed to a root process that also holds the
Docker socket. The database publishes only on loopback (`127.0.0.1:5433` by
default) for host-side `pg_dump`/`psql`; web and worker use the Compose network.
Compose applies log rotation, memory limits (`GITMAN_WEB_MEMORY_LIMIT`,
`GITMAN_WORKER_MEMORY_LIMIT`, `GITMAN_DATABASE_MEMORY_LIMIT`,
`GITMAN_PROXY_MEMORY_LIMIT`) and health checks to the web and proxy. The worker
has no HTTP endpoint: its liveness is its process, and Compose restarts it if
that exits. A worker that stops heartbeating has its runs failed after five
minutes even if the container itself is gone.

## Workers, Docker hosts and images

- A **worker** is a `gitman worker` process. It runs one run at a time and is
  *ready* while it is alive, can reach Docker, has disk above the reserve and
  has reported its images within the last minute.
- A **Docker host** is the daemon a worker uses. Workers on one host share its
  images, its build cache and one inventory.
- A pipeline **requires** its `image` plus everything under `requires:`. A run
  starts on a ready worker that has all of them. Gitman never pulls: you
  provide images by pulling or building them on the host.
- A run that cannot start says why on its page, Home, **Workers** and
  `gitman doctor`: no worker, workers away, a worker not ready, maintenance, or
  missing images. Only the missing-images case ends by itself, after 24 hours.
- Step containers run without the `MKNOD` capability, and the workspaces
  directory is private to the worker's user, so a step cannot leave a device
  node for the worker to open.
- Several Gitman instances can share one Docker host. Each labels its step
  containers with its own instance ID and cleans up only its own.
- **Gitman manages only what it can account for**: the images pipelines declare
  under `images:` (keeping the newest few) and its own build cache. Required
  images, deployed versions and anything a container uses are never removed;
  everything else on the host is yours.

## Disk use and images

Every pipeline run executes in images that must already exist on the worker
host; Gitman still never pulls an image. A pipeline may also declare the images
it builds under `images:` in `.gitman.yml`. Those declarations are how Gitman
knows which `repo:tag` images are its own and how many of each to keep.

Each worker publishes its host's inventory to PostgreSQL: every tagged image,
every dangling image, the containers that use each image, and the build cache's
size and reclaimable size. The admin **Workers** page and
`gitman admin images list` show that inventory per Docker host (workers sharing
one host share one inventory). An inventory older than five minutes is marked
stale, and no prune or removal acts on it.

Each image is classified as:

- **Required** — it is the `image` or a member of `requires` of a pipeline that
  can still run: every queued or running run; the latest run at the head of
  every branch a ref rule matches; the same for the most recently pushed tags
  a ref rule matches in each repository (every tag of that push); the run
  behind each target's live deployment; and the version before it, which is
  what a rollback runs again. Older tags do not count, so
  the base images of past releases stop being required. An exact required
  reference (including implicit `:latest` and digest references) is never
  pruned and cannot be removed from the page or by `images remove`.
- **Built** — its repository appears in a pipeline's `images:`. The image also
  reports its keep count, whether it is the deployed version, and whether it is
  within the newest `keep` tags. Tags are ordered by Docker's image creation
  time; ties are deterministic.
- **Other** — everything else, including dangling images. Automatic pruning
  never touches these. Only an explicit removal removes one.

In-use images (a running or stopped container references the image ID) are
protected even when they are built, and can only be removed after the container
is gone. The currently deployed version comes from the latest successful
deployment per target of the pipeline's repository, mapped to
`<repository>:<version>`. If a recorded version cannot be matched to a live tag,
Gitman protects the newest tag rather than risk removing the live image.

Image automation is **off by default**. No image is removed automatically
unless an operator enables `GITMAN_IMAGE_AUTOMATION`:

- `off` (the default) — only manual pruning and removal.
- `after-deploy` — after a passed run with a deploy step on that worker, prune
  built images beyond their keep count.
- `low-disk` — when free space on the worker's data filesystem falls below
  `GITMAN_DISK_RESERVE_GIB` plus 2 GiB, prune built images beyond their keep
  count. It acts at most once an hour. The worker can only measure the
  filesystem holding its workspace root; on the supported Compose layout that is
  the same data disk as Docker's image and cache storage. If you put Docker's
  data root on another filesystem, monitor that filesystem separately.

Manual work:

```sh
gitman admin images list [--worker ID] [--class required|built|other] [--json]
gitman admin images missing
gitman admin images prune [--worker ID] [--confirm]
gitman admin images prune --cache [--worker ID] [--confirm] [--keep-storage GiB] [--older-than HOURS]
gitman admin images remove [--confirm] <worker-id> <image>
```

`prune` and `remove` are dry runs without `--confirm`. Confirmed work is queued
as a durable operation for the owning worker and appears on **Operations**.
The **Workers** page lists recent ones and links to it; the worker re-reads the inventory and the
required set before acting, and skips anything that became required, in use or
deployed. A removal uses `docker image rm` without `--force`, so it removes a
tag rather than an image another tag still uses, and it refuses an image a
container uses.
`images missing` exits non-zero when a ready worker lacks a required image, or
when the image facts are incomplete and the answer cannot be trusted.

Two workers on one Docker host share the inventory and the operation queue.
Only one can hold the host's image-execution lock, so removals cannot overlap a
run or each other. Enabling maintenance stops workers from claiming new image
operations; an operation already running finishes or is recorded as
interrupted. Builds and removals never run concurrently on one host.

## Build cache

The Docker build cache is rebuildable data, and an unbounded cache is the most
common way a Gitman worker host fills its disk. Gitman therefore manages it by
default, separately from image automation.

- **Policy:** keep at most **3 GiB** and no cache entry older than **7 days**.
  These defaults suit a small host: they leave room for the disk reserve,
  workspaces, PostgreSQL and a build that temporarily exceeds the cache cap.
- **Enforcement:** on by default. A worker enforces the policy after every run
  that used Docker (once its containers are gone) and every 15 minutes. It uses
  `docker builder prune --force --all --max-used-space <cap> --filter until=<age>`
  when the client has buildx, or the legacy `--keep-storage <cap>` ceiling
  otherwise, and, if recent unused cache still leaves the cache above the cap, a
  second pass with the cap alone. `--all` is required: without it Docker removes
  only dangling cache and leaves the layer cache of build steps, so the cap
  could never be met. Records a running build holds are never removed.
  Enforcement never touches images, containers or volumes. Enforcement is
  serialized with runs by the host lock, so it never races a build.
- **A ceiling after enforcement:** the cache can exceed the cap while a build is
  using it. The cap is what enforcement leaves behind, not a limit during a
  build; size `GITMAN_DISK_RESERVE_GIB` with that headroom in mind.
- **Shared cache has a floor:** `docker system df` separates total build-cache
  size from reclaimable size. Cache shared with images cannot be freed by a
  prune. If `size - reclaimable` is already above the cap, the Workers page
  shows an advisory floor instead of a failed enforcement; raise
  `GITMAN_IMAGE_CACHE_KEEP_GIB` or remove unused images.
- **Tune or disable:** `GITMAN_IMAGE_CACHE_KEEP_GIB`,
  `GITMAN_IMAGE_CACHE_MAX_AGE_HOURS` and `GITMAN_IMAGE_CACHE_ENABLED`. Turning
  enforcement off is an explicit choice, not the default, and leaves the cache
  to the daemon and the operator.
- **See what it did:** the **Workers** page and `images list` show cache size,
  reclaimable size, the policy, when enforcement last ran, what it reclaimed and
  any error. A cache still above its cap is shown as a warning, and a failure is
  recorded in Activity. A failed prune (daemon unreachable, a build holding
  cache) does not fail the run; the next trigger retries.
- **Assumption:** on a Gitman worker host, every image build comes from Gitman
  pipelines, so Gitman may treat the host's whole BuildKit cache as its own. A
  daemon shared with other build tools will have its cache pruned too; disable
  enforcement or give those tools a separate daemon.

Manual enforcement uses the same code path:

```sh
gitman admin images prune --cache
gitman admin images prune --cache --confirm
gitman admin images prune --cache --confirm --keep-storage 5 --older-than 24
```

The page's **Prune cache** action applies the worker's current policy.

### Disk is filling up

1. Open **Workers** (or `gitman admin images list`) and find the host.
2. Check the build cache first. If it is above its cap or has a recorded error,
   run `gitman admin images prune --cache --confirm`.
3. Review prunable built images and run `gitman admin images prune --confirm`.
   Start with one host if you have several.
4. If the pressure repeats, enable `GITMAN_IMAGE_AUTOMATION=after-deploy` or
   `low-disk` for the worker, and lower `GITMAN_IMAGE_CACHE_KEEP_GIB` if the
   host is small.
5. Anything left is an "other" image from outside Gitman's declarations. Remove
   one explicitly with `gitman admin images remove --confirm <worker-id> <image>`
   only after checking what uses it. Never remove a required image.

A run stuck in the queue because an image is missing is a different problem:
`gitman admin images missing` names the image and the pipelines that require it,
and the **Workers** page shows the same under **Missing on this host**. Make
the image present on that worker's Docker host — pull or build it there — and
the worker advertises it on its next readiness check. Gitman will not pull it.

The Gitman image does not include PostgreSQL client tools. `admin maintenance
backup` and `gitman restore` therefore run on a host with a `pg_dump`/
`pg_restore` matching the database major version; see
[Backups and upgrades](backups-and-upgrades.md).

## Reverse proxy timeouts

Clones, pushes and archive downloads stream for as long as the transfer takes,
and a Git HTTP request may run for an hour. If a reverse proxy in front of
Gitman has a short read or write timeout, a large transfer is cut off even
though Gitman is healthy. Raise the proxy's timeouts for the Git routes, or
disable request buffering and let Gitman stream. Caddy's defaults are generous;
an nginx `proxy_read_timeout` or `proxy_send_timeout` of a few minutes is not.

Use an empty database and data directory for a new installation. See
[Configuration](configuration.md) and [Backups and recovery](backups-and-upgrades.md).

## Stopping a worker

A worker told to stop (SIGTERM, as `docker compose stop`, `up -d` and a host
shutdown send) takes no new runs and finishes the one it has, for up to 30
minutes; then it stops the run. The Workers page says it is stopping. A second
signal stops the run at once. Compose waits 31 minutes for the worker
container before killing it (`stop_grace_period`), and returns as soon as it
is done. A worker under another supervisor needs the same: with systemd,
`TimeoutStopSec=31min`.

So upgrading while a run is going waits for that run. To upgrade without
waiting, cancel the run first, or send the worker a second signal
(`docker compose kill -s TERM worker`).

Never deploy Gitman's own worker from a pipeline that worker runs: the worker
would wait for the run, and the run for the worker.

## Deployment success and source comparisons

Gitman records a deployment as soon as an explicit deploy step completes
successfully (exit status 0): from then on the target runs that version, whatever
later steps do. How the rest of the run went is recorded with it. When a later
step fails, such as a health check, the deployment is marked **Failed after
deploy** wherever it is shown, and Home lists it under Needs attention; when the
run is cancelled, **Stopped after deploy**. Gitman does not roll back by itself:
the target's **Deployments** page offers the last version not known to have failed.

A check that must pass before a version counts as deployed belongs at the end of
the deploy script itself, exiting nonzero on failure. Gitman does not
automatically repeat a deployment after a worker is lost.

Home and Repository Overview compare each live target with the actual branch
or tag that created the deployment, not always the repository's default branch.
Gitman retains this source information when an old run is pruned. If the source
ref is removed, the comparison is unavailable until a later deployment
establishes a live source ref again.
