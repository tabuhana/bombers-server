-- +goose Up
-- READY COPIES, ONE PER WIRING. A client can only run a store item from a ready
-- copy of ITS wiring (how a ready build links to the Bombers that runs it; it
-- changes only in a Bombers release), and the server no longer hands out source
-- to anyone but an admin. So the server keeps a copy for every wiring a client
-- still in use speaks, instead of the single `ready` JSON an item carried.
--
-- TWO TABLES, NOT ONE WITH A `kind` COLUMN. An item's id is only unique within
-- its own store (an app and a game may share one), and a polymorphic row cannot
-- carry a foreign key to two tables. With one table per store the foreign key is
-- real: unpublishing an app or a game takes its copies with it, in the same
-- statement, and no cleanup step can forget.
--
-- `code` is the compiled text, `parts` the engine parts a game names (always an
-- array, [] for an app), `contract` the number the PUBLISHING client sent and
-- `esbuild` the compiler that built it, so a compiler bump can tell which copies
-- to rebuild.
CREATE TABLE app_ready_copies (
    app_id   TEXT        NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
    wiring   INT         NOT NULL,
    contract INT         NOT NULL,
    esbuild  TEXT        NOT NULL,
    code     TEXT        NOT NULL,
    parts    JSONB       NOT NULL DEFAULT '[]',
    built_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (app_id, wiring)
);

CREATE TABLE activity_ready_copies (
    activity_id TEXT        NOT NULL REFERENCES activities(id) ON DELETE CASCADE,
    wiring      INT         NOT NULL,
    contract    INT         NOT NULL,
    esbuild     TEXT        NOT NULL,
    code        TEXT        NOT NULL,
    parts       JSONB       NOT NULL DEFAULT '[]',
    built_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (activity_id, wiring)
);

-- COPY WHAT IS THERE. Every existing `ready` value becomes a row (only where it
-- is set and carries all its fields). The old `ready` columns are KEPT and are no
-- longer read or written: house rule, a migration never deletes. They are dead
-- weight to drop in a later migration of their own, once nobody doubts this one.
INSERT INTO app_ready_copies (app_id, wiring, contract, esbuild, code, parts)
SELECT id,
       (ready->>'wiring')::int,
       (ready->>'contract')::int,
       ready->>'esbuild',
       ready->>'code',
       COALESCE(ready->'parts', '[]'::jsonb)
FROM apps
WHERE ready IS NOT NULL
  AND ready->>'wiring' IS NOT NULL AND ready->>'contract' IS NOT NULL
  AND ready->>'esbuild' IS NOT NULL AND ready->>'code' IS NOT NULL;

INSERT INTO activity_ready_copies (activity_id, wiring, contract, esbuild, code, parts)
SELECT id,
       (ready->>'wiring')::int,
       (ready->>'contract')::int,
       ready->>'esbuild',
       ready->>'code',
       COALESCE(ready->'parts', '[]'::jsonb)
FROM activities
WHERE ready IS NOT NULL
  AND ready->>'wiring' IS NOT NULL AND ready->>'contract' IS NOT NULL
  AND ready->>'esbuild' IS NOT NULL AND ready->>'code' IS NOT NULL;

-- +goose Down
DROP TABLE activity_ready_copies;
DROP TABLE app_ready_copies;
