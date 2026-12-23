# Pipeline patterns

Gitman has no artifact service and no deployment plugins. A step runs
whatever the target needs, as it would outside Gitman, and its container has
full outbound network access. These are common shapes; the
[configuration reference](configuration.md) has every field.

## Deploy over the Docker socket

On the same host as the worker, with `docker: true` granted only on the ref
that deploys. A step's own filesystem is only the checkout, so it reaches a
host directory through a container it starts on the host's Docker:

```yaml
- name: deploy
  type: deploy
  when: production
  run: |
    docker run --rm \
      --mount type=bind,src=/var/run/docker.sock,dst=/var/run/docker.sock \
      --mount type=bind,src=/srv/apps/example-app,dst=/srv/apps/example-app \
      --workdir /srv/apps/example-app \
      docker:29-cli sh -ec "
        sed -i 's#^APP_IMAGE=.*#APP_IMAGE=example-app:$GITMAN_VERSION#' .env
        docker compose up -d"
```

## Test against a throwaway database

With `docker: true`. `/workspace` exists only in the step's container, so a
container the step starts mounts the checkout by its host path. Gitman removes
the containers and the network when the run ends, however it ends:

```yaml
- name: test
  run: |
    docker network create "test-$GITMAN_RUN"
    docker run -d --network "test-$GITMAN_RUN" --name db -e POSTGRES_PASSWORD=test postgres:18-alpine
    docker run --rm --network "test-$GITMAN_RUN" -v "$GITMAN_WORKSPACE_HOST:/src" -w /src \
      -e DATABASE_URL=postgres://postgres:test@db/postgres golang:1.27.5-alpine go test ./...
```

## Build and push an image to a registry

With a `REGISTRY_TOKEN` [secret](secrets.md) and secrets allowed on the ref:

```yaml
- name: publish
  when: production
  run: |
    echo "$REGISTRY_TOKEN" | docker login registry.example.com -u deploy --password-stdin
    docker build -t registry.example.com/example-app:"$GITMAN_VERSION" .
    docker push registry.example.com/example-app:"$GITMAN_VERSION"
```

## Deploy over SSH

With the private key and `known_hosts` stored as secrets. A secret's value may
span several lines, such as a whole key file:

```yaml
- name: deploy
  type: deploy
  when: production
  run: |
    install -m 600 -D /dev/stdin ~/.ssh/id_ed25519 <<< "$DEPLOY_KEY"
    install -m 644 -D /dev/stdin ~/.ssh/known_hosts <<< "$KNOWN_HOSTS"
    ssh deploy@app.example.com "cd /srv/apps/example-app && git pull && ./restart.sh"
```

## Upload a build output

```yaml
- name: upload
  run: |
    go build -o bin/example-app .
    curl -fsS -H "Authorization: Bearer $UPLOAD_TOKEN" -T bin/example-app \
      https://artifacts.example.com/example-app/"$GITMAN_VERSION"
```

## Going back to an earlier version

**Deploy again**, **Run again** and `gitman run --again` run an earlier commit's
whole pipeline, deploy script included, against today's database. Gitman cannot
know what a version's migrations did, so a deploy script that migrates should
find out before it stops anything whether the version it was given knows the
schema that is there, and refuse if it does not:

```sh
applied=$(docker run --rm --network data --env-file .env "$IMAGE" app db applied-version)
docker run --rm "$IMAGE" app db knows-version "$applied" || {
  echo "$GITMAN_VERSION is older than the database ($applied); restore a backup or deploy a newer version" >&2
  exit 1
}
```

`app db applied-version` and `knows-version` stand for whatever your migration
tool offers. Without such a check the usual order, stop, migrate, start, stops
the working version and then fails to migrate. The check has to ship in a
version before it can protect that version, since each runs its own script.

A script that keeps release state of its own must also accept being given a
version it has deployed before, or going back ends at its deploy step.
