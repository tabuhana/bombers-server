-- +goose Up
-- ENGINES GET READY COPIES, the way apps and games already have them (the user's
-- call, 2026-12-20): the server compiles an engine's source once, per wiring, and
-- a client from 0.4.5 on installs that instead of downloading and compiling the
-- 3.3 MB source itself. Only wirings from 2 are built for an engine; a client on
-- an older wiring sees no ready copy and keeps compiling locally, as before.
--
-- THIS MIGRATION ONLY ADDS. It deletes and rewrites no store or user data.
--
-- `contract` is the number the PUBLISHING client sent with the bundle. Every
-- client so far speaks contract 1, so that is what an engine already published
-- is taken to have been published under; the publishing client sends the real
-- number from now on.
ALTER TABLE engines ADD COLUMN contract INT NOT NULL DEFAULT 1;

-- ONE TABLE PER STORE, not one with a `kind` column, for the reason the apps
-- migration (ready_copies_per_wiring) gives: an id is only unique within its own
-- store, and only a table of its own can carry a real foreign key, so
-- unpublishing an engine takes its copies with it in the same statement.
--
-- `engine_parts` is the engine's own pieces, name to compiled text, which an
-- engine copy carries beside its `code` (an app's and a game's copy has none).
CREATE TABLE engine_ready_copies (
    engine_id    TEXT        NOT NULL REFERENCES engines(id) ON DELETE CASCADE,
    wiring       INT         NOT NULL,
    contract     INT         NOT NULL,
    esbuild      TEXT        NOT NULL,
    code         TEXT        NOT NULL,
    parts        JSONB       NOT NULL DEFAULT '[]',
    engine_parts JSONB       NOT NULL DEFAULT '{}',
    built_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (engine_id, wiring)
);

-- A pending stage carries what it will make live: the contract and the copies
-- built at step 1 (a JSON array of ready copies), as an app's stage does.
ALTER TABLE engine_stages
    ADD COLUMN contract INT   NOT NULL DEFAULT 1,
    ADD COLUMN copies   JSONB NOT NULL DEFAULT '[]'::jsonb;

-- +goose Down
-- Engines have no ready copies again: the table and the three columns go. The
-- engine rows, their bundles and their assets are untouched.
ALTER TABLE engine_stages
    DROP COLUMN copies,
    DROP COLUMN contract;
DROP TABLE engine_ready_copies;
ALTER TABLE engines DROP COLUMN contract;
