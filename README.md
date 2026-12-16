# Bombers Server

The Go backend for **Bombers**. See [`PRODUCT.md`](./PRODUCT.md) for the product vision and [`SERVER.md`](./SERVER.md) for the server spec.

The Tauri/React client lives in a separate repo — this codebase is server-only.

> **The server runs on Linux.** It's developed on a Windows desktop and deployed
> to Linux — an Ubuntu VPS — and that's the only place it's
> expected to run. Go compiles for Windows and macOS if you ask it to, but
> nothing here is tested there and the install path assumes a Unix filesystem.

## Running it

Five commands, from inside the folder you cloned. You never type `go` or `goose`.

```bash
git clone https://github.com/tabuhana/bombers-server.git
cd bombers-server

./bombers install    # once: builds and puts `bombers` on your PATH
bombers setup        # configure the database + media, then migrate
bombers start        # run it in the background
bombers              # open the admin console (exiting leaves the server running)
bombers stop         # stop it
```

`./bombers` in the repo root is a launcher script: it compiles the server if the
binary is missing or out of date, then runs it. That's why a fresh clone needs no
`go build`. After `install`, the script is out of the picture — you just type
`bombers` from anywhere.

`install` and `setup` are deliberately separate: reconfiguring later never means
reinstalling. `install` builds and records where your checkout lives (in
`<dataDir>/install.json`, so `update` works from any directory); it configures
nothing and touches no database.

The binary lands in `/usr/local/bin` when that's writable (a container running as
root), otherwise `~/.local/bin`. If that directory isn't on your PATH, `install`
prints the `export` line to add — it won't edit a shell config for you.

### Requirements

- **Go 1.25+** — the server is built from source on your machine. There are no
  release binaries.
- **A 64-bit machine** if you want the built-in database. The embedded Postgres
  is published for amd64/arm64 only; on 32-bit, `setup` warns you at the pick and
  `start` refuses with an explanation. Point it at your own Postgres instead.

Nothing else. No Docker, no Postgres install, no S3 account, no `goose` CLI —
`bombers setup` offers a bundled Postgres and plain-files media storage, and both
are the default answers.

### What `setup` asks

A short sequence, each step a choice and then its details:

1. **Where you're running it** — a computer on your network, or a server with a domain name
2. **Port**
3. **Database** — a built-in Postgres it manages for you, or a connection URL you provide
4. **Media** — files on disk, or an S3-compatible store (MinIO, Cloudflare R2)

At a terminal these are menus you arrow through. Piped or scripted input falls
back to typed prompts answering the same four questions, so an install can be
automated.

Answers are saved to `config.json` in the data directory and it migrates on the
way out. Re-run `bombers setup` any time to change them.

**Environment variables always win.** They're read first, and the saved config
only fills what they don't set — so a fully configured environment (a container,
a systemd unit with `Environment=` lines) never sees the wizard at all.

### Putting it on the internet (a rented VPS)

Pick **"Anyone, at a domain name"** and setup asks for the domain, keeps the
server bound to `localhost`, and finishes by printing the three steps it can't do
for you. In short:

1. Point an **A record** for your domain at the machine's IP address.
2. [Install Caddy](https://caddyserver.com/docs/install).
3. Put two lines in `/etc/caddy/Caddyfile` and reload it:

```
bombers.example.com {
	reverse_proxy 127.0.0.1:1337
}
```

Caddy obtains the HTTPS certificate and renews it on its own — no account, no
paperwork. The DNS record is the proof of ownership the certificate authority
checks, which is why it has to exist first. If the domain is on Cloudflare, set
that record to **DNS only** (grey cloud), or the check never reaches your
machine.

**Why a proxy rather than HTTPS in the server.** Certificates are issued against
ports 80 and 443, and binding those on Linux needs root. Nothing in this install
path needs sudo, and a reverse proxy is already a system service holding exactly
those privileges — so Bombers stays an ordinary unprivileged process listening on
localhost, and only Caddy faces the internet.

You'll also want it running after a reboot — see **Start on boot** below.

> **Don't skip this and just open the port.** Binding `0.0.0.0` on a public VPS
> works, and every password and token then crosses the internet readable. The
> client refuses a bare public IP for that reason: anything that isn't loopback
> or a private LAN address gets `https://` forced onto it.

### Where things live

The data directory is `~/.config/Bombers`, or wherever `BOMBERS_DATA_DIR` points.
It holds `config.json`, `install.json`, `server.log`, the pidfile, filesystem
media, and the embedded Postgres data directory and cached binaries.

**That one directory is the whole server.** Everything the server owns is in it,
which is what makes backing up and moving to another machine a copy:

```bash
bombers stop
tar czf bombers-backup.tar.gz ~/.config/Bombers
bombers start
```

Stop first — a Postgres data directory copied while it's running may not restore.
To move machines, install there, untar, start, and repoint DNS. Which is also why
clients should be given a domain rather than an IP: then a move is a DNS change
and nobody has to re-enter anything.

### The rest of the commands

| Command | What it does |
| ------- | ------------ |
| `bombers` | Open the admin console against the running server |
| `bombers install` | Build and put `bombers` on your PATH — once, from your checkout |
| `bombers setup` | The config wizard, then migrate. Re-run to reconfigure |
| `bombers start` | Run in the background (`--foreground` to stay attached, `--headless` for no console) |
| `bombers stop` | Stop the background server |
| `bombers restart` | Stop it and start it again — the command to use after `bombers update` |
| `bombers status` | Is it running, and where are its logs |
| `bombers logs [lines]` | Tail the background server's log |
| `bombers update` | Pull, build and run the database tests. The server may be running; changes nothing live |
| `bombers update apply` | Migrate and swap in the tested build. The server must be stopped |
| `bombers doctor` | Check the local setup for problems (exits 1 on any failure) |
| `bombers console` | Admin console against a headless/service server — same DB, separate process |
| `bombers service …` | Register as an OS background service (see below) |
| `bombers uninstall` | Remove the service and delete the data directory |
| `bombers version` · `bombers help` | Print and exit |

### After a `git pull`

An update is two commands, so the slow part never adds to downtime:

```bash
bombers update          # the server can stay RUNNING
sudo systemctl stop BombersServer      # (or `bombers stop`)
bombers update apply    # needs the server stopped; takes seconds
sudo systemctl start BombersServer     # (or `bombers start`)
```

On the VPS the whole update is one line, as root. It only stops the server once
the tests have passed, and starts it again whatever `apply` does:

```bash
su - bombers -c 'bombers update' && { systemctl stop BombersServer; su - bombers -c 'bombers update apply'; systemctl start BombersServer; }
```

**`bombers update`** pulls the checkout it recorded at install time and builds the
new binary beside the installed one (`<binary>.new`) without installing it. Then,
**when the update could change what they prove**, it runs the **database tests**
against throwaway databases on your Postgres
(`bombers_test_<random>`, created and dropped by the tests; the live database is
never touched, and any left behind by a crash are swept before and after). With
the embedded Postgres it uses the running server's own database server; the
`bombers` user there can create databases. With your own Postgres, the user in
`DATABASE_URL` needs `ALTER ROLE <user> CREATEDB;`.

- **If the tests pass** you see one line per package (`internal/bugreports  11
  passed`), then `Update ready: built, and N database tests passed.` and the three
  commands to finish. A small record beside the staged binary
  (`<binary>.new.json`) notes the commit that was tested and the count per package.
- **If nothing changed** you see `No database change and no change to code with
  database tests since the installed version: database tests skipped.` The stage
  record then says `tests: 0` and `skipped_reason: "no database change"`. A skip
  is not a failure. `bombers update --test` runs them anyway. (Only `update`,
  `update --test` and `update apply` are accepted.)
- **If they fail** the test output is shown, the staged binary is deleted and you
  see `The update stopped` and `Nothing was changed. The running server is
  untouched`. Fix it, push, and run `bombers update` again.

**What fails the update:** any expected test that did not pass, named by package
as missing, skipped or failed; a package that has a `*_db_test.go` file but no
`TestDB` test; or a checkout with no such package at all.

**`bombers update apply`** refuses while the server is running. It also refuses
when nothing is staged, or when the checkout moved since the tests ran (run
`bombers update` again: untested code is never applied) or has uncommitted
changes. Otherwise it applies pending migrations from the checkout, and only once
that succeeded writes `installed.json` beside `install.json` in the data
directory (the tested commit, and a sha256 per migration file, line endings
normalised), then swaps the binary in and deletes the stage record. If the
migration fails the binary is left as it was and the staged build is kept so you
can retry. It does not start the server.

**When the database tests run.** A database test that skips counts as a failure
*when the tests run*. They run when any of these holds, and the update prints which:
a migration file was added, removed or edited against `installed.json`; code
changed (`git diff --name-only <installed commit> HEAD`) in the database-tested
packages or anything in this module they import (test files included, found with
`go list -deps -test`), or in `go.mod` / `go.sum` (a dependency bump changes
database behaviour); the live database disagrees with the checkout (an applied
version with no file, or a file never applied); or `--test` was given. The update
says which, for example `code the database tests check changed: internal/auth,
go.mod`. A changed file counts only for the directory it sits in directly: a
nested directory is watched only if something imports it.
Every doubt also runs them: no `installed.json` yet (the first update), no commit
in it, a checkout that is not git, a commit the checkout does not have,
`go list -deps` failing, or a database that cannot be reached for the check. The
rule is new, so it takes effect from the update after the one that installs it,
since the old installed binary runs each update.

The database tests are the `TestDB...` tests in every package that has a
`*_db_test.go` file. Nothing lists them: the update **discovers** the packages from
the checkout it just pulled (`go list ./...`), asks `go test -list` which tests
that makes, runs them one package at a time, and checks every one passed. Because
the list comes from the code being tested and not from the binary running the
update, a new package is tested on its very first deploy (only a change to this
discovery logic itself lands one update late). Locally they skip unless
`BOMBERS_TEST_DATABASE_URL` points at a Postgres you may create databases on.

With no install record (a binary that was never `bombers install`ed) there is no
checkout to build or test: `bombers update` only migrates with the binary's own
migrations, with the server stopped, and says so.

**The first update from a binary older than 2026-12-15** has to be run by the NEW
code. The installed binary doesn't know these two steps: its `bombers update`
would pull, build and migrate the old way, with no tests. So, once, run the new
code straight from the checkout:

```bash
cd ~/bombers-server && git pull --ff-only
go run ./cmd/bombers update             # the server can stay RUNNING
sudo systemctl stop BombersServer
go run ./cmd/bombers update apply       # installs the tested build over the old binary
sudo systemctl start BombersServer
```

After that the installed binary is the new one, and the plain commands above work.

### Start on boot

`bombers start` is enough to run in the background day to day. Register it as a
systemd service when you want start-on-boot and restart-on-failure:

```bash
sudo bombers service install       # runs as YOU, not root — see below
bombers service start
```

The service runs as the account that owns the install, not as root. Reaching
root with `sudo` passes that along automatically; if you got there another way,
name it: `bombers service install --user <name>`. It REFUSES to register a
root-run service rather than creating one that can't work — the embedded
Postgres will not start as root, and the data directory would be root's rather
than the one holding everything.

Also: `service stop | restart | status | uninstall`. Run `bombers setup` first —
a service has no terminal to answer the wizard on, so it refuses to start with an
incomplete config.

After a `git pull` the routine is `bombers update`, then stop, `bombers update apply`
and start (see above), or `bombers restart` after the apply. Use `bombers service restart` **only** if you actually
registered a systemd unit — it talks to systemd, so otherwise it asks for a root
password and then fails to restart something that was never registered.

`bombers uninstall` is the full teardown: it deregisters the service, then —
after a confirmation, or `--yes` for scripts — deletes the entire data directory
(config, filesystem media, embedded-Postgres data and cached binaries).

## Health check

```bash
curl http://localhost:1337/health
```

Expected: `{"status":"ok","db":"up","media":"up"}` (HTTP 200). If Postgres is
unreachable you get `{"status":"degraded","db":"down",...}` (HTTP 503). The
`media` field reports object-storage reachability and is informational — only the
database governs the status and the HTTP code.

## Configuration reference

The server reads a `.env` file in the working directory (if present) before the
process environment. A missing `.env` is fine; any other read error aborts
startup. Anything the environment doesn't set falls back to the saved
`config.json`, then to the defaults below.

| Variable              | Required                    | Default                  | Description |
| --------------------- | --------------------------- | ------------------------ | ----------- |
| `PORT`                | no                          | `8080`                   | TCP port to bind. |
| `HOST`                | no                          | all interfaces           | Bind address. `127.0.0.1` for this machine only. |
| `TOKEN_SECRET`        | **yes**                     | —                        | JWT signing key (32+ random bytes, base64). `setup` generates one. |
| `DB_BACKEND`          | no                          | `external`               | `external` (your Postgres) or `embedded` (the bundled one). |
| `DATABASE_URL`        | when `DB_BACKEND=external`  | —                        | e.g. `postgres://user:pass@localhost:5432/bombers?sslmode=disable`. |
| `MEDIA_BACKEND`       | no                          | `s3`                     | `s3` or `fs` (plain files on disk). |
| `MEDIA_DIR`           | when `MEDIA_BACKEND=fs`     | —                        | Filesystem root for media. |
| `S3_ACCESS_KEY`       | when `MEDIA_BACKEND=s3`     | —                        | Access key (doubles as MinIO's root user locally). |
| `S3_SECRET_KEY`       | when `MEDIA_BACKEND=s3`     | —                        | Secret key (doubles as MinIO's root password). |
| `S3_ENDPOINT`         | no                          | `localhost:9000`         | `host:port`, no scheme. |
| `S3_BUCKET`           | no                          | `bombers-media`          | Created on startup if missing. |
| `S3_USE_SSL`          | no                          | `false`                  | `true` for https endpoints (VPS MinIO / R2). |
| `CORS_ALLOWED_ORIGIN` | no                          | `http://localhost:1420`  | Extra browser origins, comma-separated (the website, a dev client). The packaged client is always allowed — see below. |
| `ADMIN_USERNAME`      | no                          | —                        | Promotes that account to admin at boot. An unknown name warns, it doesn't fail. |
| `DISCORD_CLIENT_ID`   | to sign anyone in           | —                        | From the Discord developer portal. |
| `DISCORD_CLIENT_SECRET` | to sign anyone in         | —                        | Lives here and never in the client — a desktop app can't keep a secret. |
| `DISCORD_REDIRECT_URL` | to sign anyone in          | —                        | Must match a redirect registered on the Discord app **exactly**. |
| `SIGNUP_MODE`         | no                          | `list`                   | `list` (only Discord ids on the allowlist may create an account) or `open`. |
| `ICE_STUN_URLS`       | no                          | Google's two public STUN | Comma-separated `stun:host[:port]` / `stuns:` URLs clients use to connect file transfers directly. A `turn:` entry is refused at startup, because transfers are never relayed through a server. |
| `AUTO_MIGRATE`        | no                          | `false`                  | Apply pending migrations at startup (for container hosts). |
| `LOG_TIME_FORMAT`     | no                          | `datetime`               | `time` · `datetime` · `iso`. The console's `logtime` switches it live. |
| `BOMBERS_DATA_DIR`    | no                          | per-OS config dir        | Override where config, logs, media and the embedded DB live. |

A minimal `.env` for the external-Postgres + S3 path:

```
PORT=1337
DATABASE_URL=postgres://user:password@localhost:5432/bombers?sslmode=disable
TOKEN_SECRET=replace-with-a-32-byte-base64-secret
S3_ACCESS_KEY=minioadmin
S3_SECRET_KEY=minioadmin
```

`.env` is gitignored — do not commit local secrets.

### Which browser origins can call the server

- The **packaged desktop client (`http://tauri.localhost`) is always allowed**, in
  code. Every built client loads from that origin, so it isn't something a
  deployment should be able to get wrong.
- `CORS_ALLOWED_ORIGIN` adds the rest, comma-separated — the website, a dev
  client running on another machine, and so on.
- Trailing slashes are trimmed and duplicates collapse; browsers send the bare
  origin, so a pasted `https://example.com/` would otherwise never match.
- The full allowed set is logged at startup, so a wrong one is visible without
  reproducing it.

## Container hosts (Railway, Fly, plain Docker)

`install` / `setup` / `update` and the admin console are the self-hosted path and
don't apply here: there's no PATH to install into, no wizard to answer, no git
pull to react to. Build the binary from the repo, run `bombers start`, configure
with environment variables.

Two behaviours make that work with nothing special configured:

- **`start` stays in the foreground when stdout isn't a terminal.** Backgrounding
  is for a human shell; in a container, forking away looks like the process
  exiting and the platform restarts forever. The same check keeps a
  systemd-launched process attached.
- **`AUTO_MIGRATE=true` applies pending migrations at startup**, so a deploy
  carries its own schema. Opt-in on purpose — on a managed database, schema
  changes shouldn't be a side effect of a restart. Leave it unset and run
  `bombers update` pre-deploy if you'd rather a failed migration block the
  deploy.

`PORT` is read from the environment, `/health` is the health-check path, and
SIGTERM triggers a graceful shutdown.

## Developing on the server

Working *on* this codebase, rather than running it, is the plain Go workflow:

```bash
go build ./...
go vet ./...
go test ./...
gofmt -w .
go run ./cmd/bombers start --headless
```

A local Postgres + MinIO come up together with Docker if you'd rather develop
against the same pair as production:

```bash
docker compose up -d
```

Postgres binds 5432 (`DB_NAME`/`DB_USER`/`DB_PASSWORD`); MinIO serves the S3 API
on 9000 with a web console on 9001 (`S3_ACCESS_KEY`/`S3_SECRET_KEY`). The server
creates the media bucket itself on startup — no manual MinIO setup.

### Migrations

Migrations live in [`migrations/`](./migrations) as goose SQL files, and are
**embedded in the binary**. `bombers setup` applies them on a first install and
`bombers update` applies them after a pull — through the goose *library*, so
neither needs the CLI, an exported `DATABASE_URL`, or a `-dir` flag.

The CLI is still useful for what a library call can't do — rolling back, checking
status, scaffolding a new file:

```bash
go install github.com/pressly/goose/v3/cmd/goose@latest

goose -dir migrations postgres "$DATABASE_URL" status          # applied / pending
goose -dir migrations postgres "$DATABASE_URL" down            # roll back the last one
goose -dir migrations postgres "$DATABASE_URL" create <name> sql
```

New migration filenames are timestamped (`YYYYMMDDHHMMSS_<name>.sql`).
