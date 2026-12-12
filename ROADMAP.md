# Roadmap

Gitman is a small, self-hosted Git server and Docker CI/CD system. This file
tracks outstanding work, not the history of implementation phases. Shipped
changes belong in [CHANGELOG.md](CHANGELOG.md).

## Release readiness

- [ ] Build and test the exact release candidate with the supported Go and PostgreSQL versions.
- [ ] Pass Git transport, worker, Docker, browser and backup/restore integration tests.
- [ ] Verify PostgreSQL persistence through container recreation and restore on a separate host.
- [ ] Rehearse failures (worker loss, database interruption, disk exhaustion) on disposable hosts.
- [ ] Run representative pipelines against non-production deployments.
- [ ] Verify published binaries, container images, source archive and release notes before tagging.

## Later

- Compute retention's protected-run set once per pass, and bound Home's
  deployment comparisons instead of walking every deployed repository.
- Complete the live-region and focus sweep for streamed updates, including
  announcements when a run or activity feed changes under the reader.
- Add shell completion for the admin CLI and a consistent `--help` path for
  every command group.
- Evaluate retention of historical pipeline and repository-operation payloads.
- Design a clearer protocol outcome for pushes applied successfully but recorded late.
- Consider pagination for repositories with very large numbers of refs.
- Replace unnecessary time-based waits in tests where deterministic synchronization is possible.

## Out of scope for now

SSH transport and pipeline artifacts are intentionally not part of the current
product. See [Not added, on purpose](README.md#not-added-on-purpose).
