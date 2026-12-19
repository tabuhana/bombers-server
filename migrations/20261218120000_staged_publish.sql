-- +goose Up
-- STAGED PUBLISH, for the four stores that carry asset files: apps, activities
-- (games), engines and packs. See docs/pushes-and-wiring-2.md, section d.
--
-- THIS MIGRATION ONLY ADDS. It deletes and rewrites no store or user data: one
-- nullable column per live table and two new tables per store.
--
-- A new version used to go live at step 1 of a two-step publish, with its files
-- still to come. Now step 1 writes a PENDING STAGE (the bundle, its name and
-- version, and for apps and games the contract and the built ready copies) plus
-- the declared file list; the version goes live only when the last file has
-- arrived, in one transaction.
--
-- asset_set: the stage id a live item's files live under
-- (asset-sets/<store>/<id>/<asset_set>/<path>). NULL means the layout from before
-- this deploy, <store>/<id>/<path>, so every item already published keeps
-- serving as it does with no copying and no backfill.
ALTER TABLE apps       ADD COLUMN asset_set TEXT;
ALTER TABLE activities ADD COLUMN asset_set TEXT;
ALTER TABLE engines    ADD COLUMN asset_set TEXT;
ALTER TABLE packs      ADD COLUMN asset_set TEXT;

-- One pending stage per item (the UNIQUE on the item id). NO foreign key to the
-- live table: a FIRST publish has no live row until it commits. A stage nobody
-- finishes is swept after 24 hours, hence the created_at index.
CREATE TABLE app_stages (
    stage_id   TEXT        PRIMARY KEY,
    app_id     TEXT        NOT NULL UNIQUE,
    name       TEXT        NOT NULL,
    version    TEXT        NOT NULL,
    bundle     JSONB       NOT NULL,
    contract   INT         NOT NULL,
    copies     JSONB       NOT NULL DEFAULT '[]'::jsonb,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX app_stages_created_idx ON app_stages (created_at);

CREATE TABLE app_stage_assets (
    stage_id     TEXT        NOT NULL REFERENCES app_stages(stage_id) ON DELETE CASCADE,
    path         TEXT        NOT NULL,
    content_type TEXT        NOT NULL,
    size         BIGINT      NOT NULL,
    sha256       TEXT        NOT NULL,
    received_at  TIMESTAMPTZ,
    PRIMARY KEY (stage_id, path)
);

CREATE TABLE activity_stages (
    stage_id    TEXT        PRIMARY KEY,
    activity_id TEXT        NOT NULL UNIQUE,
    name        TEXT        NOT NULL,
    version     TEXT        NOT NULL,
    bundle      JSONB       NOT NULL,
    contract    INT         NOT NULL,
    copies      JSONB       NOT NULL DEFAULT '[]'::jsonb,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX activity_stages_created_idx ON activity_stages (created_at);

CREATE TABLE activity_stage_assets (
    stage_id     TEXT        NOT NULL REFERENCES activity_stages(stage_id) ON DELETE CASCADE,
    path         TEXT        NOT NULL,
    content_type TEXT        NOT NULL,
    size         BIGINT      NOT NULL,
    sha256       TEXT        NOT NULL,
    received_at  TIMESTAMPTZ,
    PRIMARY KEY (stage_id, path)
);

-- Engines and packs have no ready copies and no contract column, so their stage
-- is the bundle alone.
CREATE TABLE engine_stages (
    stage_id   TEXT        PRIMARY KEY,
    engine_id  TEXT        NOT NULL UNIQUE,
    name       TEXT        NOT NULL,
    version    TEXT        NOT NULL,
    bundle     JSONB       NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX engine_stages_created_idx ON engine_stages (created_at);

CREATE TABLE engine_stage_assets (
    stage_id     TEXT        NOT NULL REFERENCES engine_stages(stage_id) ON DELETE CASCADE,
    path         TEXT        NOT NULL,
    content_type TEXT        NOT NULL,
    size         BIGINT      NOT NULL,
    sha256       TEXT        NOT NULL,
    received_at  TIMESTAMPTZ,
    PRIMARY KEY (stage_id, path)
);

CREATE TABLE pack_stages (
    stage_id   TEXT        PRIMARY KEY,
    pack_id    TEXT        NOT NULL UNIQUE,
    name       TEXT        NOT NULL,
    version    TEXT        NOT NULL,
    bundle     JSONB       NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX pack_stages_created_idx ON pack_stages (created_at);

CREATE TABLE pack_stage_assets (
    stage_id     TEXT        NOT NULL REFERENCES pack_stages(stage_id) ON DELETE CASCADE,
    path         TEXT        NOT NULL,
    content_type TEXT        NOT NULL,
    size         BIGINT      NOT NULL,
    sha256       TEXT        NOT NULL,
    received_at  TIMESTAMPTZ,
    PRIMARY KEY (stage_id, path)
);

-- +goose Down
-- Only what this migration added goes. A stage is scratch space by definition;
-- a live item's own rows and files are untouched.
DROP TABLE pack_stage_assets;
DROP TABLE engine_stage_assets;
DROP TABLE activity_stage_assets;
DROP TABLE app_stage_assets;
DROP TABLE pack_stages;
DROP TABLE engine_stages;
DROP TABLE activity_stages;
DROP TABLE app_stages;
ALTER TABLE packs      DROP COLUMN asset_set;
ALTER TABLE engines    DROP COLUMN asset_set;
ALTER TABLE activities DROP COLUMN asset_set;
ALTER TABLE apps       DROP COLUMN asset_set;
