-- +goose Up
-- The tokens a gateway or a SQL API accepts, managed in the console instead of
-- in a deploy's environment. Only the sha256 of a secret is kept: the secret
-- is shown once, when it is made, and cannot be read back. New tables only,
-- nothing renamed: a rolling update is safe.
CREATE TABLE api_tokens (
    id             TEXT        PRIMARY KEY,
    name           TEXT        NOT NULL,
    kind           TEXT        NOT NULL CHECK (kind IN ('gateway', 'endpoints')),
    owner          TEXT        NOT NULL,
    tenant         TEXT        NOT NULL DEFAULT '',
    prefix         TEXT        NOT NULL,
    hash           BYTEA       NOT NULL UNIQUE,
    previous_hash  BYTEA,
    previous_until TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    rotated_at     TIMESTAMPTZ,
    revoked_at     TIMESTAMPTZ,
    last_used_at   TIMESTAMPTZ
);

COMMENT ON TABLE api_tokens IS
  'The bearer tokens of gateways and SQL APIs. A revoked row stays, so the console can show what was.';
COMMENT ON COLUMN api_tokens.kind IS 'gateway or endpoints.';
COMMENT ON COLUMN api_tokens.owner IS 'The gateway''s or the API''s name, as the console knows it.';
COMMENT ON COLUMN api_tokens.tenant IS 'The tenant this token reads as; empty when the owner does not use tenants.';
COMMENT ON COLUMN api_tokens.prefix IS 'The first characters of the secret, to recognize it by; not enough to use it.';
COMMENT ON COLUMN api_tokens.hash IS 'sha256 of the secret; the secret is never stored.';
COMMENT ON COLUMN api_tokens.previous_hash IS 'The hash before the last rotation, still accepted until previous_until.';

CREATE TABLE api_token_syncs (
    kind     TEXT        NOT NULL,
    owner    TEXT        NOT NULL,
    instance TEXT        NOT NULL,
    version  TEXT        NOT NULL,
    seen_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (kind, owner, instance)
);

COMMENT ON TABLE api_token_syncs IS
  'The token list version each running replica last fetched; the console compares it with the current one to say whether a change has reached them.';

-- +goose Down
DROP TABLE api_token_syncs;
DROP TABLE api_tokens;
