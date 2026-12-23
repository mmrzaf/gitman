-- A deployment records how the rest of its run went: a step after the
-- deploy, usually the one that verifies it, can still fail while the new
-- version is live. The outcome is kept here because a deployment outlives
-- its run. It is empty for a deployment whose run was pruned before this
-- column existed.
ALTER TABLE deployments ADD COLUMN outcome text NOT NULL DEFAULT ''
    CHECK (outcome IN ('', 'running', 'passed', 'failed', 'cancelled'));

UPDATE deployments d SET outcome = r.status
  FROM runs r
 WHERE r.id = d.run_id AND r.status <> 'queued';

-- Why a run last waited before it started, as seen while it was queued.
-- The blockers themselves are gone by the time anyone asks.
ALTER TABLE runs ADD COLUMN wait_reason text NOT NULL DEFAULT ''
    CHECK (char_length(wait_reason) <= 1000);
