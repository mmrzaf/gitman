-- Instance variables are environment variables every pipeline gets, set by
-- an admin for the whole instance: package mirrors and the like, which
-- would otherwise be repeated in every repository's .gitman.yml. A
-- pipeline's own env overrides them. Names follow the pipeline env rule:
-- uppercase letters, digits and underscores, not starting with a digit,
-- and never Gitman's reserved prefix. Values are not secret.
CREATE TABLE instance_variables (
    name       text PRIMARY KEY CHECK (name ~ '^[A-Z_][A-Z0-9_]*$' AND name NOT LIKE 'GITMAN\_%' AND length(name) <= 128),
    value      text NOT NULL CHECK (octet_length(value) <= 8192),
    updated_at timestamptz NOT NULL DEFAULT now(),
    updated_by text REFERENCES people(id) ON DELETE SET NULL
);

-- A run keeps the instance variables as they were when it was created, so
-- an edit never changes what a queued run gets and the run's page can say
-- exactly what it ran with.
ALTER TABLE runs ADD COLUMN instance_variables jsonb NOT NULL DEFAULT '{}'::jsonb
    CHECK (jsonb_typeof(instance_variables) = 'object');

-- A deployment is compared with the ref its target follows now: that of the
-- latest admitted run that resolved to the target.
CREATE INDEX idx_runs_repo_target_admitted
    ON runs(repo_id, target, queued_at DESC, number DESC)
    WHERE started_at IS NOT NULL AND target <> '';
