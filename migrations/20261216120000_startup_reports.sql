-- +goose Up
-- STARTUP REPORTS: once per launch the desktop app sends how long its startup
-- took, so the operator can see which versions start slowly and which step is
-- the cause. Only an admin reads them. A row is what the app measured and
-- nothing about the person's notes or machine:
--
--   user_id            who sent it (from the session, never from the body). A
--                      deleted user takes their reports with them.
--   app_version        the Bombers version the app says it is.
--   first_after_update true when this was the first launch after an update. That
--                      launch runs one-off carries and is slower on purpose, so
--                      the admin's medians keep it apart.
--   reveal_ms          how long until the app showed its first screen.
--   detail             the per-step timings. Re-encoded by the server from the
--                      checked fields, never the raw body, so only known fields
--                      are ever stored.
--   created_at         the SERVER's clock, set by the insert and never sent.
--
-- The id is a ULID as text, like every other table's. The handler keeps only the
-- newest 30 per person, so the table cannot grow without bound.
CREATE TABLE startup_reports (
    id                 TEXT             PRIMARY KEY,
    user_id            TEXT             NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    app_version        TEXT             NOT NULL,
    first_after_update BOOLEAN          NOT NULL,
    reveal_ms          DOUBLE PRECISION NOT NULL,
    detail             JSONB            NOT NULL,
    created_at         TIMESTAMPTZ      NOT NULL DEFAULT now()
);

-- The day limit and the prune both read one person's reports by time; it also
-- serves the cascade when a user is deleted.
CREATE INDEX startup_reports_user_created_idx ON startup_reports (user_id, created_at);

-- The admin's list: newest first, keyset-paged on (created_at, id). Both halves
-- descend because the query orders by both descending.
CREATE INDEX startup_reports_created_idx ON startup_reports (created_at DESC, id DESC);

-- +goose Down
DROP TABLE startup_reports;
