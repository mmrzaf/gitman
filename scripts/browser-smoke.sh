#!/usr/bin/env bash
# Rendered UI checks without a Docker daemon; full live execution is browser.sh.
# shellcheck source=scripts/integration-lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/integration-lib.sh"
integration_init smoke "${GITMAN_BROWSER_PORT:-18081}"
bootstrap_admin
"$BIN" admin repo create --description 'Payments, refunds and reconciliation across multiple providers and currencies' demo >/dev/null
"$BIN" admin repo create empty >/dev/null
"$BIN" admin person add mina >/dev/null
"$BIN" admin rule set --run --deploy demo branch main >/dev/null
TOKEN=$("$BIN" admin token create --write --repos demo carol laptop | awk '/^Token:/ {print $2}')
git -C "$W" init -q -b main
git -C "$W" config user.name Integration
git -C "$W" config user.email integration@example.invalid
printf 'image: alpine:3.20\nsteps:\n  - name: test\n    run: echo hello\n' >"$W/.gitman.yml"
mkdir -p "$W/docs"
printf '# Payments\n' >"$W/README.md"
printf '# Deployment\n\nReview the deployment configuration before starting the service.\n' >"$W/docs/deployment-and-disaster-recovery-procedures.md"
git -C "$W" add -A
git -C "$W" commit -qm 'Start payments'
git -C "$W" tag v1.0.0
printf '\nReconcile transactions across providers before issuing refunds.\n' >>"$W/README.md"
git -C "$W" commit -qam 'Document reconciliation across payment providers before issuing refunds and completing settlement'
git -C "$W" branch feature/reconciliation-across-payment-providers-and-currencies
git -C "$W" tag v1.1.0
git -C "$W" push -q "http://carol:$TOKEN@127.0.0.1:$PORT/demo.git" main feature/reconciliation-across-payment-providers-and-currencies --tags
"$BIN" admin token create --repos demo carol production-deployment-and-disaster-recovery >/dev/null
curl -sS -b "$JAR" -H 'Sec-Fetch-Site: same-origin' --data-urlencode key=DEPLOY_TOKEN --data-urlencode value=smoke-secret -o /dev/null "$BASE/demo/settings/secrets"
# No worker runs here, so what production runs is written down directly: a
# version whose run failed after deploying it, and the one before it.
psql -q -v ON_ERROR_STOP=1 -d "$DATABASE" >/dev/null <<SQL
INSERT INTO deployments (id, repo_id, target, version, commit_hash, source_kind, source_name, outcome, created_at)
SELECT v.id, repos.id, 'production', v.version, v.commit_hash, 'branch', 'main', v.outcome, now() - v.age
FROM repos, (VALUES
  ('smoke-previous', 'v1.0.0', '$(git -C "$W" rev-parse v1.0.0)', 'passed', interval '2 days'),
  ('smoke-live', 'v1.1.0', '$(git -C "$W" rev-parse v1.1.0)', 'failed', interval '1 hour')
) v(id, version, commit_hash, outcome, age)
WHERE repos.name = 'demo';
SQL
BASE="$BASE" PASSWORD="$PASSWORD" SHOTS="$RUN/screenshots" node "$ROOT/scripts/browser-smoke.mjs"
