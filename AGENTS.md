# AGENTS.md: guide for a subagent working in server/

Read this first, then ONLY the files your brief names. Don't read the whole
codebase. `CLAUDE.md` is the long reference: `grep -n "<your package>/" CLAUDE.md`
and read just that bullet.

## The rules of the job

- **Edit only.** No `go build`/`go vet`/`go test`, no compile of any kind: the
  lead runs one grouped check after every edit is in. `gofmt -w` / `gofmt -l` on
  the files you touched is fine and expected.
- No git, no starting the server, no Postgres. This desktop has no database.
- This drive: `find` returns nothing and ripgrep may time out. Use `ls`, `cat`,
  `grep -n`, or the Read/Edit/Write tools. A file isn't missing because `find`
  didn't show it.
- Write code with Edit/Write, never a heredoc or `sed -i`. Files are LF.
- Never a person's real name anywhere: say "the user".
- Comments say WHY, in plain words, like the code around them.
- Build exactly what the brief says. If it turns out wrong, stop and say so.
  Don't substitute an easier thing.
- Report: every file changed, the exact JSON of any new route, and anything
  you were unsure of. Never claim it compiles.

## Where things live

- `cmd/bombers/main.go` holds every route (chi). It has an auth group
  (`issuer.RequireAuth`), a store-read scope group, and one admin group per
  store.
  - `r.Use` must come before any route in a group, or chi panics.
  - CORS `AllowedHeaders` must list any new request header.
- `cmd/bombers/admin_routes.go`: `mountAdmin`, the session-only, admin-only
  routes (bug reports, startup reports). Each new admin route also goes in
  `admin_gate_db_test.go`.
- `cmd/bombers/admin_deps.go`: `buildAdminDeps`, which wires the stores into
  `internal/adminapi` (the admin console's data: usage, users, items).
- `cmd/bombers/update*.go` and `install.go`: `bombers update` / `update apply`.
- `internal/<domain>/` holds one package per domain: `handler.go` (HTTP) and
  `store.go` (SQL).
  - A domain never imports another domain.
  - Shared plumbing: `auth` (`auth.UserIDFromContext`), `httpx`
    (`WriteJSON`, `WriteError(w, status, "error_code")`), `types`, `store`
    (files storage), `logx`.
- Stores, as parallel copies and not shared code:
  - `apps` (apps), `activities` (games), `engines`, `packs` (themes and
    sounds), `nodes` (retiring).
  - `readycopy` builds the compiled copy of apps and games, one per wiring.
  - Only admins get an app's or game's source (`bundleFor`,
    `types.WithoutSource`).
- Others: users, friends, messaging (DMs), profiles, presence, notify (push
  socket), rooms, transfers (p2p), noderecords, nodeshare, media, releases
  (app installers), patchnotes, installs, bugreports, startupreports,
  apitokens, admin (the IsAdmin check), metrics, backup, console.
- `migrations/`: goose SQL, embedded through `embed.go`.

## Recipes

**A new route**
1. Write the handler method in `internal/<domain>/handler.go`.
2. Put the SQL in `store.go`.
3. Register it in `main.go`, in the right group.
4. Errors are `httpx.WriteError(w, status, "snake_code")`; bodies are
   `httpx.WriteJSON`.
5. Unknown JSON fields are refused where the domain already does that.

**A new migration**
- The file is `migrations/YYYYMMDDHHMMSS_what.sql`, newer than the last one
  (`ls migrations | tail -3`).
- It has a `-- +goose Up` and a `-- +goose Down` section.
- It NEVER deletes user data: copy into the new shape and keep the old column.
  A comment says why.

**A database test**
- The file is `<x>_db_test.go`, the function `func TestDB<Name>(t *testing.T)`,
  and it opens a pool with `pool := dbtest.New(t)`.
- It SKIPS on this desktop and only runs on the VPS during `bombers update`.
  The update finds every package with a `*_db_test.go` file by itself.
  - Because it never runs here, read every assertion twice.
  - If your change alters a shape a DB test checks (a list, an order, a
    field), grep the `*_db_test.go` files and update them by hand. Nothing
    here will tell you.
- Pass untyped SQL parameters with casts (`$1::text`, `$2::jsonb`).

**A test without a database**: put the logic in a pure function and test that.
That's the only kind of test that runs on this desktop.

## Traps already paid for

- `json.Marshal` of a `json.RawMessage` compacts and HTML-escapes it. To keep
  published bytes exact, write the object by hand.
- Postgres can't store NUL. Refuse it; don't strip it.
- App ids may hold a `:`. Read them PathUnescaped (`appID`).
- Advisory lock classes in use: 7003 bug reports, 7004 startup reports. Pick a
  new number for a new one.
- The old installed binary runs each update. A change to the update code
  itself takes effect one update late.
