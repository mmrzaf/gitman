-- A run started with an access token records the token's name beside the
-- person, so a run a deploy script started reads "alice, token deploy-bot".
-- It is the name as it was, not a reference: a token is revoked and pruned
-- long before the runs it started are. Empty for a run started from a
-- browser and for a run a push started.
ALTER TABLE runs ADD COLUMN token_name text NOT NULL DEFAULT ''
    CHECK (char_length(token_name) <= 100);
