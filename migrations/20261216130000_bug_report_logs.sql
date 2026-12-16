-- +goose Up
-- BUG REPORT LOGS: a report may carry the app's newest crash or freeze log, a
-- plain-text file the desktop app writes. The person sees the log before
-- sending and chooses to attach it, so a row has one only when they said yes.
--
--   log  the log text exactly as sent (not trimmed, never cut: the handler
--        refuses one over 64 KB rather than shortening it). NULL when none was
--        attached, which is most reports. Only an admin reads it, one report at
--        a time; the list carries just its size.
ALTER TABLE bug_reports ADD COLUMN log TEXT;

-- +goose Down
ALTER TABLE bug_reports DROP COLUMN log;
