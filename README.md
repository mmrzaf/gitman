# Gitman

Gitman is a self-hosted Git server with built-in CI/CD for one person or a
small team. It serves Git over HTTPS, has a web interface for browsing code and
following runs, and runs pipelines in Docker on your own hosts. It is one Go
binary and a PostgreSQL database.

## Features

- Git over HTTPS with access tokens: read or write, for every repository or
  selected ones, expiring after 30 days by default.
- Read access per repository, and ref rules that decide who may push to a
  branch or tag, whether it may be force-pushed or deleted, and what its
  pipeline may use.
- Pipelines in `.gitman.yml`: each step in its own container, targets matched
  by branch or tag, encrypted secrets and recorded deployments.
- Live run pages, and for each target, what is deployed, how its run ended and
  how far its source ref has moved since.
- Every version a target has run, each with **Deploy again** to put it back.
- Runs from a terminal: `gitman wait`, `status`, `deployments`, `log` and `run` inside a
  checkout, with the token Git already uses.
- Maintenance snapshots for consistent backups, and `gitman doctor` to check
  an installation.

## Quick start

With Docker and Compose:

```sh
cp .env.example .env    # set a database password and an absolute data directory
docker compose up --build -d
docker compose exec web gitman admin person add --admin alice
```

The last command prints a temporary password. Sign in at
`http://localhost:8080`, change the password, create a repository, and create
an access token from the menu under your username. Git signs in with your
username and that token:

```sh
git clone http://localhost:8080/example-app.git
```

To check an installation without changing it:

```sh
docker compose exec worker gitman doctor
```

[Docker deployment](docs/operator/docker.md) covers HTTPS, reverse proxies,
workers and images. [Getting started](docs/getting-started.md) walks through
the first repository.

## How it works

- **web** serves Git over HTTPS and the web interface. Git's push hooks run
  the same binary.
- **worker** claims queued runs, fetches each run's commit from web, and runs
  every step in its own container on the host's Docker. More workers run more
  pipelines at once.
- **PostgreSQL** holds everything except the repositories, which are bare Git
  repositories on disk.

See [Architecture](docs/architecture.md).

## Pipelines

A repository's pipeline is `.gitman.yml` at the root of the commit being run:

```yaml
image: docker:29-cli
docker: true                  # steps use the host's Docker; a ref rule must allow it

targets:
  staging:
    branch: develop
  production:
    tag: "v*"

steps:
  - name: build
    run: docker build -t "example-app:$GITMAN_VERSION" .
  - name: deploy
    type: deploy
    when: target              # only when the ref matched a target
    run: ./deploy.sh "$GITMAN_TARGET" "example-app:$GITMAN_VERSION"
```

Steps run in order, and the first failure ends the run. The ref's rule decides
whether a push runs the pipeline and whether it may use Docker, secrets and
deploy steps. Gitman never pulls images: everything a pipeline uses must
already be on the worker's host. Check a file before pushing it with
`gitman check .gitman.yml`.

See the [configuration reference](docs/ci/configuration.md),
[secrets](docs/ci/secrets.md) and [patterns](docs/ci/patterns.md).

## From a terminal

Inside a checkout, `gitman` follows and starts the repository's runs. It finds
the Gitman remote and the credential Git stores for it, so it needs no setup:

```sh
git push deploy main && gitman wait   # exits 0 passed, 1 failed, 2 cancelled, 3 no answer
gitman status                         # what is deployed on each target
gitman deployments [target]           # everything it has run
gitman runs [--status S] [--ref R] [--target T]
gitman log [n] [--step NAME]
gitman run [ref] | --again n | --cancel n
```

See [From a terminal](docs/user-guide.md#from-a-terminal).

## Administration

The same binary administers an instance:

```sh
docker compose exec web gitman admin rule set --run --deploy example-app branch main
docker compose exec web gitman admin token create --write alice deploy-bot
```

Settings are environment variables. Only `GITMAN_DATABASE_URL` is required;
`GITMAN_SECRET_KEY` turns on repository secrets. See the
[CLI reference](docs/reference/cli.md), the
[configuration reference](docs/operator/configuration.md), the
[security model](docs/operator/security.md) and
[backups and upgrades](docs/operator/backups-and-upgrades.md).

## Documentation

Everything is under [docs](docs/README.md), starting with the
[overview](docs/overview.md) and the [user guide](docs/user-guide.md).

## Development

Requires Go 1.27.5 and Git.

```sh
go build ./...
go test ./...    # tests that need PostgreSQL skip themselves without it
GITMAN_TEST_DATABASE_URL='postgres://postgres@localhost/gitman_test?sslmode=disable' go test ./...
make verify      # the checks CI and releases run
```

See [Development](docs/development.md).

## Not added, on purpose

- **SSH.** Git over HTTPS with access tokens is the only transport.
- **Pull requests, issues, wikis, forks and stars.** Discussion lives
  elsewhere.
- **Organizations and namespaces.** Repositories are one flat list.
- **Anonymous or public access.** Every request, on the web or over Git, is
  made by a signed-in person.
- **Pulling images.** A pipeline runs what the operator put on the host.
- **Automatic retries, artifact or dependency caches, matrix builds and
  scheduled runs.** A run is one commit, run once, in order.
- **Webhooks, email and plugins.**
- **A separate API, SDK or MCP server.** The run and deployment pages answer JSON to an
  access token, and the terminal commands use them.
- **Deleting people.** People are disabled, so history keeps their names.
- **Databases other than PostgreSQL.** Its notifications and row locks are how
  web and workers coordinate.
- **Syntax highlighting.**

## License

Gitman is released under the [MIT license](LICENSE). Dependency licenses are
in [Third-party notices](THIRD_PARTY_NOTICES.md).
