# Pipeline fixtures

These pipelines have the shapes production pipelines have, under invented
names and hosts. They are golden fixtures for the pipeline parser and the
worker's step execution.

- **notifier.gitman.yml** — one target (`production`, matched by `v*`
  tags). Build and check steps run on every push; the deploy step, gated
  by `when: production`, runs only on a release tag. Declares its built image with `keep: 3`.
- **buildbase.gitman.yml** — no targets. Every step is gated by `when: tag`, so
  a branch push runs nothing and a tag push runs all three steps. Declares its built image with `keep: 2`; another pipeline requires its
  `1.0` tag, which classification protects by exact reference.
- **storefront.gitman.yml** — two targets: `staging` (branch `develop`) and
  `production` (`v*` tags), each with its own environment overrides. Every
  step is gated by `when: target`, so a push that matches neither, such as
  a backup tag, runs nothing. Declares the five images it builds with
  `keep: 3`.
