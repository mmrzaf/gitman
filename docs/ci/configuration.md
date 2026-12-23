# Pipeline configuration (`.gitman.yml`)

```yaml
image: docker:29-cli           # every step runs in this image
docker: true                   # steps use the host's Docker; a ref rule must allow it
timeout: 20m                   # the whole run; default 30m, at most 24h
requires:                      # images that must already be on the host
  - golang:1.27.5-alpine
  - alpine:3.24
images:                        # images this pipeline builds, and how many tags to keep
  example-app: {keep: 3}
env:                           # for every step
  GOPROXY: https://goproxy.example.com,direct

targets:                       # target contexts matched by ref
  staging:
    branch: develop
    env:
      DEPLOY_DIR: /srv/apps/example-app-stage
  production:
    tag: "v*"
    env:
      DEPLOY_DIR: /srv/apps/example-app

steps:
  - name: build
    run: docker build --pull=false --build-arg GOPROXY="$GOPROXY" -t "example-app:$GITMAN_VERSION" .
  - name: check
    run: docker run --rm "example-app:$GITMAN_VERSION" example-app version
  - name: deploy
    type: deploy
    when: target               # always (default), target, branch, tag, or a target's name
    run: ./deploy.sh "$DEPLOY_DIR" "example-app:$GITMAN_VERSION"
```

Each step runs in one container. Gitman does not provision service containers;
a pipeline with Docker permission can start its own test dependencies, and
Gitman removes them when the run ends (see [Docker access](#docker-access)). Deployment may be followed by health checks or other verification.

`images` is the pipeline's declaration of what it builds. Gitman uses it only
for inventory and retention on the worker host; it never builds an image,
finds one, or pulls one on its own. A repository named there must not also
appear in the same pipeline's `image` or `requires`.

## Fields

- **`image`** (required) — the Docker image every step runs in.
- **`docker`** — when `true`, steps can use Docker on the worker's host. This
  is root on that host; a ref rule must separately allow it (`--docker` on
  `gitman admin rule set`) before a run on that ref can use it. See
  [Docker access](#docker-access) for what a step gets, and
  [Security model](../operator/security.md).
- **`timeout`** — the whole run's limit, not per step. Defaults to 30
  minutes; at most 24 hours.
- **`requires`** — images that must already be on the worker's host,
  such as the base images a `docker build --pull=false` uses. A run
  is claimed only by a worker advertising all of them, and `image`. A missing
  image leaves it queued; execution also rechecks images before its first step. Gitman never pulls them, and starts nothing from
  them.
- **`images`** — built images, as a map of Docker repository name to
  `keep`. The name is a repository only, with no tag or digest. `keep` is
  required and is between 1 and 50: for each repository, the worker keeps the
  newest `keep` tags by image creation time, plus any image a container uses,
  the version currently deployed, and any exact reference another pipeline
  requires. Everything else is prunable. Images a pipeline does not declare are
  never pruned automatically. See [Docker deployment](../operator/docker.md#disk-use-and-images)
  for how the worker classifies and prunes images.
- **`env`** — variables set for every step. Keys starting with `GITMAN_`
  are rejected — that prefix is reserved for the variables below. A key here
  overrides an [instance variable](#instance-variables) of the same name.
- **`targets`** — a map of target names to ref matching and environment context. Each target matches
  either a `branch` or a `tag` pattern (`main`, `release/*`, `v*`). When a
  run's ref matches more than one target's pattern, the most specific
  pattern wins. A target's own `env` is merged over the pipeline's `env`
  only for a run that resolved to it.
- **`steps`** — run in order. The first failing step ends the run; later
  steps are skipped. Each step is:
  - **`name`** — shown on the run's page.
  - **`type`** — `run` (the default) or `deploy`. At most one deploy step is
    allowed; it must use `when: target` or a configured target name. Only a successful deploy
    step records a deployment, even when a later check fails.
  - **`when`** — `always` (the default), `target` (any target matched),
    `branch`, `tag`, or a target's own name (only that target matched).
  - **`run`** — the shell script for the step.

## Variables every step gets

- `GITMAN_REPO`, `GITMAN_RUN`, `GITMAN_COMMIT`, `GITMAN_SHORT`
- `GITMAN_REF`, `GITMAN_REF_KIND`, `GITMAN_TARGET`
- `GITMAN_VERSION` — for a tag, its name with anything but letters, digits,
  `.`, `-` and `_` replaced by `-`; for a branch, the commit's first 12
  characters. It is safe as a Docker image tag.
- `GITMAN_SUMMARY` — a file path; lines of `key=value` appended to it
  appear on the run's page
- `GITMAN_WORKSPACE_HOST` — with `docker: true` only: the checkout's path on
  the worker's host, for a container a step starts to mount
  (`docker run -v "$GITMAN_WORKSPACE_HOST:/src" ...`). `/workspace` exists
  only inside the step's own container.

When the same name is set in more than one place, the later one wins:

1. instance variables;
2. the pipeline's `env`;
3. the matched target's `env`;
4. the repository's secrets, when the ref's rule allows them.

`GITMAN_` names are Gitman's alone; none of these can set one.

## Instance variables

An admin can set environment variables that every pipeline on the instance
gets: a package mirror, a registry address, a proxy. They live on the
**Variables** page (from the account menu) and in
`gitman admin variable list | set <name> <value> | unset <name>`. Names
follow the rule for `env` keys; a value is at most 8 KiB on one line.

A run takes the instance variables as they are when it is created, so changing
one never changes a queued or running run; **Run again** creates a new run and
takes the current values. The run's page lists the variables it got and marks
those its pipeline replaced.

They are not secret. Anyone who can read a run can see the values it ran with,
and a step can print them. Put credentials in [repository secrets](secrets.md).

## Docker access

A pipeline with `docker: true` gets a Docker socket at `/var/run/docker.sock`
in every step. For a build step it is the run's own socket, not the daemon's,
and it changes three things:

- **Each container a step creates is capped.** Its memory, CPU and process
  limits are lowered to the step's (`GITMAN_STEP_MEMORY_MIB`, `GITMAN_STEP_CPUS`
  and `GITMAN_STEP_PIDS`) when it asks for more or for none, and kept when it
  asks for less. The caps are per container: three containers may each use the
  step's whole memory. A later `docker update` cannot raise them.
- **What a step creates is the run's.** Containers, networks and volumes a step
  creates through the socket, including those of `docker compose`, are labelled
  with the run and removed when it ends: passed, failed, cancelled or timed out,
  and after a worker crash by the worker that recovers it. A volume a container
  mounts by name without creating it first is not removed, so it can serve as a
  cache across runs.
- **A container that mounts the daemon's socket gets the run's.** Tools that
  start containers of their own, such as Testcontainers, stay inside the same
  limits and cleanup.

`docker build` and BuildKit run inside the Docker daemon, not in a container
the step creates, so a build is outside these caps. The worker's
[available-memory floor](../operator/configuration.md) is the backstop: below
it the worker stops the run.

A **deploy step** gets the daemon's own socket. What it starts is the
application, which must outlive the run with the limits its own Compose file
gives it, so nothing a deploy step creates is capped or removed. The memory
floor does not stop a deploy step either: halting a deployment halfway is worse
than letting it finish. The floor still keeps the worker from claiming another
run.

None of this is an isolation boundary. A step with Docker access is root on the
host and can reach the daemon in other ways; the caps and cleanup stop
accidents, such as an unbounded `make -j` or a test database left running, not
a pipeline written to escape them.

## Checking a file

```sh
gitman check [file]
```

It is syntax-only: a warning reminds you that `docker: true` or a target needs a
ref rule with `--docker` or `--deploy`. It does not contact a server or run
anything.

## A minimal pipeline

```yaml
image: alpine:3.20
steps:
  - name: test
    run: echo hello
```

A pipeline with no target starts no deploy; add a `targets:` map and a
`type: deploy` step only when you need managed deployments.

## Limits and fixed behavior

These are deliberately not tunable per repository:

- The pipeline file is at most 256 KiB; `run` scripts are at most 64 KiB each.
- At most 64 steps, 16 targets, 32 `requires` images, 32 built-image
  repositories and 128 environment variables per pipeline (8 KiB per value).
  Each built image's `keep` is 1–50.
- A run's `timeout` defaults to 30 minutes and may not exceed 24 hours. Write a
  unit: `20m`, not `20`.
- A worker runs one run at a time. Workers never pull images, so a run stays
  queued until a ready worker has all of them.
- An instance has at most 128 instance variables, with the same name and value
  rules as `env`.
- There is no per-step timeout, no continue-on-error, and no step-level `env`.
  A step's shell script can implement a shorter timeout itself if it needs one.
- Secrets go to every step of a run whose ref rule allows secrets. A step that
  can print one can leak it; see [Secrets](secrets.md).

## Deployment ownership

An explicit deploy step that will run needs the ref rule’s **Managed deployment**
permission (`--deploy`). This enables target serialization and deployment history;
it does not prevent other steps from changing external systems through network
access, available credentials or a Docker socket. Trust everyone allowed to
change and run these scripts.
Build steps may use target environment variables without that permission.
Deploy scripts for the same repository and target run one at a time across all
workers; build steps still run concurrently. Ownership persists until termination
is confirmed. Lost heartbeats never expire ownership, and recovery does not
rerun deployment scripts. Check the Workers page and worker logs for pending cleanup.

Older automatic runs cannot deploy over a newer successful run of the same
target: one still queued when the newer version ships ends before it builds
anything, and one already building ends at its deploy step. A run started by
hand may, so an intentional rollback always can. Recovery
records a retained successful deploy receipt once, even if the worker died
before saving it.

A step after the deploy step, such as a health check, may fail the run. The
deployment stays recorded, because the target does run that version, and is
marked **Failed after deploy** until something else is deployed.

A run that is deploying is not stopped when the host runs low on disk space;
every other run is, and says how much was free and how much was needed.
