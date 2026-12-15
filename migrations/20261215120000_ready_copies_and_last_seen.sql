-- +goose Up
-- READY COPIES: ONE SOURCE + ONE READY COPY PER ITEM, and a republish replaces
-- BOTH. An app or a game is published as source (`bundle`); the server now also
-- compiles it at publish time and keeps the result beside it (`ready`), so a
-- client runs finished code instead of compiling on every machine.
--
--   contract           the number the PUBLISHING client sent, stamped on every
--                      copy the server builds (rebuilds included). The server
--                      never derives or raises it. 1 for everything published
--                      before the column existed.
--   ready              the compiled copy as JSON; NULL = no copy yet (a boot
--                      rebuild fills it from the kept source).
--   source_deleted_at  set when the operator frees the source and keeps only the
--                      ready copy; NULL = source kept. A republish clears it.
--
-- Engines, packs and nodes are untouched: they have no ready copy.
ALTER TABLE apps
    ADD COLUMN contract          INT         NOT NULL DEFAULT 1,
    ADD COLUMN ready             JSONB,
    ADD COLUMN source_deleted_at TIMESTAMPTZ;

ALTER TABLE activities
    ADD COLUMN contract          INT         NOT NULL DEFAULT 1,
    ADD COLUMN ready             JSONB,
    ADD COLUMN source_deleted_at TIMESTAMPTZ;

-- WHEN SOMEONE WAS LAST AROUND, for the admin's users view. One overwritten
-- date and never a log: a history of when a person was at their computer is a
-- surveillance feature, which presence deliberately refuses to be.
ALTER TABLE users ADD COLUMN last_seen_at TIMESTAMPTZ;

-- WHAT EACH PERSON HAS INSTALLED, per device, so the admin can show an install
-- count per item. It records WHAT is installed (and its version) and never
-- anything inside it; a deleted user takes their rows with them. `item_id` has
-- no foreign key on purpose: an uninstall after the item was removed from the
-- store must still work. A device is the client's own random id; `seen_at` is
-- when it last said anything, so a machine nobody uses stops counting.
CREATE TABLE install_devices (
    user_id TEXT        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device  TEXT        NOT NULL,
    seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, device)
);

CREATE TABLE store_installs (
    user_id    TEXT        NOT NULL,
    device     TEXT        NOT NULL,
    kind       TEXT        NOT NULL CHECK (kind IN ('app', 'game', 'engine', 'theme', 'sound')),
    item_id    TEXT        NOT NULL,
    version    TEXT,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, device, kind, item_id),
    FOREIGN KEY (user_id, device) REFERENCES install_devices (user_id, device) ON DELETE CASCADE
);

CREATE INDEX store_installs_item_idx ON store_installs (kind, item_id);

-- +goose Down
DROP TABLE store_installs;
DROP TABLE install_devices;

ALTER TABLE users DROP COLUMN last_seen_at;

ALTER TABLE activities
    DROP COLUMN source_deleted_at,
    DROP COLUMN ready,
    DROP COLUMN contract;

ALTER TABLE apps
    DROP COLUMN source_deleted_at,
    DROP COLUMN ready,
    DROP COLUMN contract;
