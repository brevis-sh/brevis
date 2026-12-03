-- +goose Up
-- Where callers reach each gateway and SQL API, as their manifests publish
-- it, for the engine's single OpenAPI document. New table and a defaulted
-- column only: a rolling update is safe.
CREATE TABLE gateway_manifests (
    gateway      TEXT        PRIMARY KEY,
    public_url   TEXT        NOT NULL DEFAULT '',
    published_at TIMESTAMPTZ NOT NULL
);

ALTER TABLE api_manifests ADD COLUMN public_url TEXT NOT NULL DEFAULT '';

COMMENT ON COLUMN gateway_manifests.public_url IS
  'The gateway''s `public_url`: the OpenAPI document''s server for its streams; empty = none published.';
COMMENT ON COLUMN api_manifests.public_url IS
  'The API''s `public_url`: the OpenAPI document''s server for its endpoints; empty = none published.';

-- +goose Down
ALTER TABLE api_manifests DROP COLUMN public_url;
DROP TABLE gateway_manifests;
