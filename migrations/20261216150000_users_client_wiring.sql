-- +goose Up
-- WHICH BOMBERS EACH PERSON LAST RAN, so the server knows which ready-copy
-- wirings clients still in use speak and builds a copy for each. The client sends
-- `Bombers-Client: <version>; wiring=<n>` on its requests; the server keeps the
-- LATEST pair per user and the moment it saw it — one overwritten value, never a
-- log. NULL = never seen (a 0.4.0 client sends nothing).
ALTER TABLE users
    ADD COLUMN client_version  TEXT,
    ADD COLUMN client_wiring   INT,
    ADD COLUMN client_seen_at  TIMESTAMPTZ;

-- +goose Down
ALTER TABLE users
    DROP COLUMN client_seen_at,
    DROP COLUMN client_wiring,
    DROP COLUMN client_version;
