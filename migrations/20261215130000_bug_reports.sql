-- +goose Up
-- BUG REPORTS: a short text a signed-in person sends from the app's Settings,
-- read and deleted only by an admin. A row is exactly what the person sent and
-- nothing the app gathered on its own:
--
--   user_id      who sent it (from the session, never from the body). A deleted
--                user takes their reports with them.
--   app_version  the Bombers version the app says it is, so a fix can be matched
--                to a build. Text, because it is the app's own string.
--   body         the report as typed (trimmed, never cut short; the handler holds
--                the 4000-character limit, so the column carries none).
--   created_at   the SERVER's clock, set by the insert and never sent.
--
-- The id is a ULID as text, like every other table's.
CREATE TABLE bug_reports (
    id          TEXT        PRIMARY KEY,
    user_id     TEXT        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    app_version TEXT        NOT NULL,
    body        TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The rate limit counts one person's recent reports; it also serves the cascade
-- when a user is deleted.
CREATE INDEX bug_reports_user_created_idx ON bug_reports (user_id, created_at);

-- The admin's list: newest first, keyset-paged on (created_at, id). Both halves
-- descend because the query orders by both descending, which is what lets one
-- index walk serve the page.
CREATE INDEX bug_reports_created_idx ON bug_reports (created_at DESC, id DESC);

-- +goose Down
DROP TABLE bug_reports;
