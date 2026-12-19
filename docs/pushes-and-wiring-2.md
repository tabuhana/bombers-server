# Plan: the missing pushes, and ready-copy wiring 2

Status: GO from the user (2026-12-18), with all-or-nothing (staged) publishing in
place of the `.../published` route. Building now. Read from the code as it stands
at ca2eb6c.

Two parts, which ship separately:

- **Part 1** adds pushes on the nudge socket (`internal/notify`) and the staged
  publish for the four stores. It needs a server deploy and ONE migration (the
  stage tables). It needs no client floor.
- **Part 2** is ready-copy wiring 2 (`internal/readycopy`). It needs a server
  deploy BEFORE the client release that moves to wiring 2.

---

## Part 1: the missing pushes

### What is there today

- Kinds: `dm`, `typing`, `read`, `profile`, `friend`, `record`, `invite`,
  `presence`.
- `friend` goes only to the OTHER person:
  - `SendRequest` → the addressee;
  - `actOnRequest` (accept or reject) → the requester;
  - `CancelRequest` → the addressee;
  - `RemoveFriend` → the other person.
- Never sent today:
  - `friend` to the actor's own other windows;
  - anything on `Block`, `Unblock`, the about-card writes, a release, or the stores.
- `Hub.Send` drops a frame silently when a socket's 16-frame queue is full.
- Nothing is replayed after a reconnect.
- A 0.4.3 client turns every frame into `server.notify.<t>` on its bus and ignores
  kinds nobody listens to (`core/realtime/notify.ts`). So new kinds are safe for
  old clients.

### One new piece of plumbing: `notify.Hub.Broadcast` + a cross-process announce

A release and a store change go to EVERY connected user, and some of them happen
in the standalone console process (`bombers console`). That process has no hub:
- `unpublish-release`;
- `publish-game` and `unpublish-game`;
- `publish-pack` and `unpublish-pack`.

A push only from the HTTP path would miss those, so both paths go through
Postgres `LISTEN/NOTIFY`:

- **`internal/announce`** (new, pgx only, no domain imports):
  - `Send(ctx, db, kind, data)` runs `SELECT pg_notify('bombers_announce', <json frame>)`.
    Called inside the write's own transaction where there is one, Postgres
    delivers it only on COMMIT, so a rolled-back publish announces nothing.
  - `Listen(ctx, pool, deliver)` holds one connection on `LISTEN bombers_announce`
    and calls `deliver(kind, data)` for each payload.
    - It reconnects with a backoff after an error.
    - After a reconnect it delivers one `dropped` with every broadcast kind to every
      socket, because a notification sent while it was not listening is lost.
  - A payload is a few hundred bytes, far under Postgres's 8000-byte limit.
- **`notify.Hub.Broadcast(kind, data)`** sends one encoded frame to every socket of
  every user, with the same non-blocking drop as `Send`.
- **main.go** starts `announce.Listen` once after the pool opens, with
  `deliver = notifyHub.Broadcast`, and stops it on shutdown.

No domain imports `notify`, and the console needs no hub.

### a. About cards → new kind `about` (not `profile`)

`profile` means "re-read GET /profiles/{from}", someone's own card, sent to every
friend. An about-card is a different read (`GET /about/{authorID}`) with a
different audience (one person), so reusing `profile` would make the client
re-read the wrong thing.

- **Kind:** `about`.
- **Payload:** `{"from": "<author id>"}`.
- **Who gets it:**
  - **The subject**, but only when the card was OR is `visibility: subject`, and
    only while the two are accepted friends. A private card never sends anything to
    its subject: a frame would tell them a note about them exists, which is the one
    thing "private" means.
    - private → subject: told (the card appears).
    - subject → subject: told (it changed).
    - subject → private: told (it disappears, which they would see on their next
      read anyway).
    - Delete of a subject card: told.
  - **The author's own sockets**, every time. Here `from` is the author, so the
    client reads it as "re-read GET /me/about".
- **Trigger sites:**
  - `profiles/about_handler.go` `UpsertMyAbout`, after `upsertAbout` succeeds.
  - `DeleteMyAbout`, after `deleteAbout`.
- **Code change to know the OLD visibility, with no extra round trip:**
  - `upsertAboutSQL` gains a CTE:
    `WITH old AS (SELECT visibility FROM about_cards WHERE author_id=$1 AND subject_id=$2)`.
    It returns `(SELECT visibility FROM old)` beside the row; NULL means it is new.
  - `deleteAboutSQL` gains `RETURNING visibility`.
  - The friendship check for the subject reuses `guardSubject`'s `areFriends`.
    Delete already skips that gate, and its push asks it.
- The profiles handler gains a second injected func, `aboutNudge(authorID string, subjectID *string)`,
  wired in main.go the way `profileNudge` is.

### b. Block and unblock → `friend`, to the right people only

A block must never be announced to the person blocked unless they could already
see the relationship it ends. `blockUser` knows which case it is in.

- **Block** (`friends/handler.go` `Block`):
  - **The target** gets `friend` only when the row was `accepted` or `pending`
    before (the `default:` branch of the switch). Their friends list or request
    list loses an entry, as an unfriend or cancel would show.
  - No row, already blocked by me, or blocked by them: NOTHING to the target.
  - **The actor's own sockets** get `friend` in every case that succeeded.
- **Unblock** (`Unblock`):
  - **The actor's own sockets** only.
  - The target never saw the block, so an unblock changes nothing they can read.
- **To do this, `blockUser` returns** whether the target could see the change: a
  bool from the `default:` branch.
- **The actor's own sockets, for every friends write** (new, the same gap): the
  four sites that nudge today also send `friend` to the actor, so a request
  accepted on the laptop clears from the desktop. Seven writes in all:
  send, accept, reject, cancel, remove, block, unblock.
- **Payload:** unchanged, no `d`. The client re-reads its friends and requests
  either way.

### c. A client release → new kind `release`, to everyone

- **Kind:** `release`.
- **Payload:** `{"version": "<the version now offered>" | null}`.
  - That is the newest published row whose bytes arrived (`latestSQL`'s rule), or
    null when nothing is offered.
  - It is a hint. `core/appUpdate.ts` still runs its own check, because the
    signature check is the Tauri updater's.
- **Who gets it:** every connected socket (`Broadcast`, through `announce`).
- **Trigger sites:**
  - `releases/handler.go` `PublishArtifact`, after the bytes are stored and the
    row's size is written. That is the moment `Latest` starts offering it. NOT
    `Publish` (step one): until the artifact lands, `Latest` still offers the old
    release.
  - `releases/handler.go` `Unpublish`, after the delete (a rollback changes what
    is offered).
  - The console's `runUnpublishRelease` (cross-process, which is why it goes
    through `announce`).
  - Not the prune inside `Publish`: it only removes releases older than the
    newest three, so what is offered does not change.

### d. Store catalogue changes → new kind `store`, to everyone, fired by a STAGED publish

- **Kind:** `store`.
- **Payload:** `{"kind": "app"|"game"|"engine"|"pack", "id": "<id>", "op": "published"|"removed", "version": "<new version>"}`.
  `version` is only on `published`.
- **Who gets it:** every connected socket. Every catalogue is open to any
  signed-in user, so there is no list to get wrong.

**The user's decision (2026-12-18): all-or-nothing.** A new version is never
visible, to a read or a push, until every one of its files has arrived. There is
no `.../published` route: the server itself knows when the upload is complete,
and the push fires from the commit that makes the version live.

**The trap this removes.** Today apps, games, engines and packs publish in TWO
steps: `POST /<store>` stores the bundle, makes it live and CLEARS the asset
folder; then one `PUT /<store>/{id}/assets/*` per file. Between the two, every
catalogue read already sees a version whose art is missing, and a push at step 1
would send every auto-updating client to install it.

#### How a staged publish works

1. **Step 1 declares the files.** The `POST` body carries a new top-level key,
   `staged_assets`: `[{"path", "size", "sha256", "content_type"}]`, one per
   file that will follow (an empty list for a version with no files). It is taken
   off the body before the bundle is judged or stored, the way `contract` is
   (`readycopy.SplitContract`'s twin), so the stored bundle is byte for byte what
   it is today. A different key from `assets` on purpose: a downloaded bundle
   already has an `assets` list spliced in, and a republish of one must not be
   read as a declaration.
   - The server checks every declared path (`ValidAssetPath`), the per-file cap
     (8 MiB), no path twice, a 64-hex sha256, at most 2,000 files. Any fault is
     `400 invalid_staged_assets` and nothing is written.
   - It builds the ready copies NOW (apps and games), exactly as today, so a
     source that will not build is still refused at step 1 (`422 wont_build`).
   - It writes a **pending stage**: the bundle, its name and version, the
     contract, the built copies, and the declared file list. **Nothing live
     changes**: the catalogue, `/bundle`, `/ready` and `/assets/*` keep serving
     the old version and its files.
   - It answers `202 {"id", "version", "stage": "<stage id>", "live": false}`.
   - **A version with no files commits at once**, in this same request, and
     answers `200 {..., "live": true}`.
   - One pending stage per item. A new step 1 for the same item replaces an
     earlier pending stage (its rows and its bytes go).
2. **Each file is PUT into the stage:** `PUT /<store>/{id}/assets/<path>?stage=<stage id>`.
   - The path must be one the stage declared (`400 asset_not_declared`), and the
     bytes must have the declared size and sha256 (`400 asset_mismatch`; nothing
     is recorded). A repeat PUT of a received path is accepted and overwrites:
     a retry after a lost answer is safe.
   - An unknown or swept stage is `404 stage_not_found`, and so is a stage of
     another item.
   - The bytes go to the stage's own prefix (below), never to the live files.
   - Answer: `201 {"path", "size_bytes", "live": false, "remaining": N}`.
3. **The PUT that delivers the LAST declared file commits**, in that request, and
   answers `{"live": true, "remaining": 0}`. The commit is ONE transaction:
   - lock the stage row (`FOR UPDATE`), mark the file received, check every file
     is received;
   - upsert the item from the stage (name, version, bundle, contract,
     `source_deleted_at = NULL`), as `PublishBuilt` does today;
   - replace the item's ready copies with the stage's (apps, games);
   - replace the item's asset rows with the stage's, and point the item at the
     stage's file set (below);
   - delete the stage;
   - `announce.Send(tx, "store", {kind, id, op: "published", version})`. Postgres
     delivers it only on COMMIT, so the push can never come before the version is
     readable, and a rolled-back commit pushes nothing.
   - After the commit, the OLD file set is deleted straight away (see "The old
     files" below).
   - Two last PUTs racing: the stage lock orders them; the second finds the stage
     gone, sees the item already live at that version, and answers
     `200 {"live": true, "remaining": 0}`.

#### Where the files live: a file set per publish

An object store cannot rename a folder in one step, so the swap is a pointer, not
a move.
- Each stage's bytes go under **`asset-sets/<store>/<id>/<stage id>/<path>`**.
- The live item gains `asset_set TEXT NULL`: the stage id its files live under.
  `NULL` means the old layout (`<store>/<id>/<path>`), so every item published
  before this deploy keeps serving exactly as it does, with no copying and no
  backfill.
- Serving an asset reads the item's `asset_set` with the asset row (one query, the
  same as today's `GetAsset` plus a join) and builds the key from it.
- The new prefix is outside `<store>/<id>/`, so removing an old-layout folder can
  never touch a new set.
- `internal/backup` walks every key, so the sets ride along with no change.

#### The old files: deleted after the commit, and swept if that failed

A republish must not leave a full copy of the old files in storage. Both, in this
order:
- **Straight after the commit**, in the same request, the set the item pointed at
  before is removed (`RemovePrefix` on `asset-sets/<store>/<id>/<old set>/`). On
  the item's FIRST staged publish the "old set" is the pre-deploy flat layout,
  and `<store>/<id>/` is removed the same way.
- **The sweep catches what that missed** (a store briefly down, a crash between
  commit and removal). It runs at boot and at every step 1, beside the 24-hour
  stage sweep, and for each item of the store:
  - lists `asset-sets/<store>/<id>/` (`media.Store.ListObjects`, the call backup
    already uses) and removes every set that is neither the item's `asset_set`
    nor an open stage's id;
  - for an item whose `asset_set` is set, removes anything left under the flat
    `<store>/<id>/`;
  - for a set folder whose item no longer exists at all (an unpublish whose
    removal failed), removes the whole `asset-sets/<store>/<id>/`.
- **The race, closed with a lock.** A step 1 on another request could create a
  stage after the sweep read the database and start PUTting its files, and the
  sweep would delete a set it never saw. So the sweep and stage creation take the
  SAME Postgres advisory lock, one key per store:
  - the sweep takes it (`pg_advisory_lock`, on one held connection) BEFORE it
    reads the live pointers and the open stages, and releases it only after its
    last delete;
  - stage creation takes it (`pg_advisory_xact_lock`) inside the transaction that
    writes the stage, so a stage either exists before the sweep reads, or is
    created after the sweep has finished deleting;
  - a set's files are only ever PUT after its stage row is committed, so every
    set the sweep can see belongs to a stage it read or to none.
  - The commit (the pointer flip) does not need the lock: a set that stops being
    live during a sweep is exactly the set the commit deletes anyway, and the new
    set was an open stage when the sweep read, so it is kept.
  - A PUT that lands after a 24-hour sweep removed its stage leaves bytes no row
    names; the next sweep removes them.
- What it removes is store files only, never user data.
- The migration only adds (tables and one nullable column).

#### Tables (one migration, four stores)

Per store (`apps`, `activities`, `engines`, `packs`), with the names following
each store's own:
- **`<store>_stages`**: `stage_id` (ULID, primary key), `item_id` (unique: one
  pending stage per item), `name`, `version`, `bundle` JSONB, `contract` (apps and
  games), `copies` JSONB (the built ready copies, apps and games), `created_at`.
- **`<store>_stage_assets`**: `stage_id` (cascades with the stage), `path`,
  `content_type`, `size`, `sha256`, `received_at` NULL until it arrives; primary
  key `(stage_id, path)`.
- **`<store>.asset_set TEXT NULL`** on the live table.
- No foreign key from a stage to the live row: a FIRST publish has no live row
  until it commits.

#### Housekeeping

- **A stage nobody finishes is swept after 24 hours**: rows and bytes. The sweep
  runs at boot and at every step 1 (no timer, no poll). Until then it costs only
  storage, and it is never visible.
- **Unpublish removes the item's stage too** (rows and bytes), and so do
  `adminapi`'s `DELETE /admin/items/{kind}/{id}` and the console's
  `unpublish-game` / `unpublish-pack`.
- **The admin items view** gains `pending: {version, received, declared,
  created_at} | null` per item, so a publish that stopped halfway is visible and
  not silent.
- **RebuildStale ignores stages.** A stage carries the copies built at its step 1.
  If a server update adds a wiring while a stage is pending, the commit stores the
  stage's copies and the next boot's rebuild adds the missing wiring.

#### The console publishes the same way

`runPublishGame` and `runPublishPack` read the whole folder first, so they call
the same store functions in one process: stage with the declared list, put every
file into the set, then commit. The announce rides the commit's own transaction,
so the HTTP server's listener pushes it even though the console has no hub.

#### An old client's publish (the window until the client release)

The 0.4.3 client's `store publish` sends no `staged_assets`. Until the client
release that sends it, a `POST` WITHOUT the key does what it does today: live at
once, the asset folder cleared, the files PUT after it (with no `?stage=`) to the
live item. It **announces nothing**, exactly as today. This is a compatibility
window and not a second way to publish: the server release AFTER the client one
refuses a `POST` without `staged_assets` (`400 staged_assets_required`) and a
`PUT` without `?stage=`, and deletes the old path. Only an admin publishes, so the
window is only as long as the user takes to update his own client.

#### `removed`, and what is not announced

- **`removed`** comes from each store's `Unpublish` (in its delete's
  transaction), `adminapi`'s `DELETE /admin/items/{kind}/{id}` (only when it
  removed a row), and the console's `unpublish-game` / `unpublish-pack`.
- **Not announced:**
  - step 1 of a staged publish (nothing is visible yet), and every PUT but the
    last;
  - a swept or replaced stage;
  - `DELETE /admin/items/{kind}/{id}/source` (the catalogue is unchanged);
  - the boot and console `RebuildStale` (the version is unchanged, and a client
    holding a copy of its wiring keeps it);
  - the node store. It is being retired, and the client did not ask; say so if it
    should.

### e. Dropped frames → a `dropped` marker

When `Send` (or `Broadcast`) finds a socket's queue full, the frame is lost.
Today nobody knows.

- **The marker:** `{"t": "dropped", "d": {"kinds": ["dm", "profile"]}}`. It lists
  the kinds that were lost, unique and sorted, so the client re-reads only those:
  - `dm` → the catch-up feed (`GET /messages?since=`);
  - everything else → its ordinary read.
  - A client that wants to keep it simple can treat any `dropped` as a reconnect.
- **Where it goes in the stream:** AFTER every frame that was queued before the
  loss. A frame queued before the loss is older than what a re-read returns, so
  applying it after the re-read could undo newer state (an old `dm` `edit` over a
  fresher read).
- **How (`notify.go` + `handler.go`):**
  - `conn` gains a small lock, a `lost` set of kinds and a 1-slot `wake` channel.
  - On a drop, `Send` adds the kind to `lost` and does a non-blocking send on `wake`.
  - The connection's one writer, after every write and on `wake`, checks: if the
    queue is now empty and `lost` is not, it takes the set and writes the marker
    itself.
  - The writer is still the only goroutine that writes to the socket.
  - The `wake` covers the race where the queue empties before the drop marks `lost`.
- A dropped `pong` is not counted: it is a timing sample, not state.
- After an `announce` listener reconnect, every socket gets one `dropped` with
  `["release", "store"]` (see the plumbing above).
- The 16-frame queue stays. Broadcasts add a frame per publish, which is rare. I
  will raise it only if the marker shows up in practice; the admin status view can
  count markers sent (`notify` gains a counter beside `Sockets`).

### Part 1: the API.md §12C text (Client pastes it; I will write it to the scratchpad when built)

- New kinds:
  - `about` `{from}`;
  - `release` `{version|null}`;
  - `store` `{kind, id, op, version?}`;
  - `dropped` `{kinds}`.
- `friend` now also goes:
  - to the actor's own sockets on all seven friends writes;
  - to a block's target only when they were friends or had a pending request.
- No new route. The staged publish changes the two publish steps of every store
  (§9A, §11, and the engine and pack sections):
  - `POST /<store>` takes `staged_assets` `[{path, size, sha256, content_type}]`
    and answers `202 {id, version, stage, live: false}`, or `200 {…, live: true}`
    when the list is empty; `400 invalid_staged_assets`.
  - `PUT /<store>/{id}/assets/<path>?stage=<stage>` answers
    `201 {path, size_bytes, live, remaining}`; the last file makes it live;
    `400 asset_not_declared`, `400 asset_mismatch`, `404 stage_not_found`.
  - Without `staged_assets` (an old client) it is today's publish and announces
    nothing; the next server release refuses it (`400 staged_assets_required`).
  - `GET /admin/items` gains `pending` per item.
- The reconnect rule is unchanged: nothing is replayed, and the client re-reads on
  connect. `dropped` is the same rule for a socket that stayed open.

### Part 1: tests (no database needed unless marked DB)

- `notify`:
  - `Broadcast` reaches every socket of every user.
  - A drop records the kind.
  - The marker comes after the queued frames and only once the queue is empty, with
    the kinds unique and sorted.
  - The wake race: a drop marked after the writer went idle still sends the marker.
  - A dropped pong sends no marker.
  - One run over a real socket.
- `announce`:
  - The frame encoding.
  - DB: a `Send` inside a rolled-back transaction delivers nothing; a committed one
    delivers once.
  - `Listen` reconnects.
- `friends`: block sends to the target only from accepted or pending; unblock never
  sends to the target; every write sends to the actor. These use fake
  `dbExecutor` / recorder funcs, as `cancel_test.go` does.
- `profiles`: the visibility table above, row by row, including no frame to the
  subject for private → private, and the friendship gate on delete. The SQL's CTE
  is pinned as text, plus a DB test for the old-visibility read.
- `releases`: the push fires after the artifact and the unpublish, not on step one.
- Stores, the staged publish (one set of cases per store; the stage SQL pinned as
  text, the rest DB):
  - step 1 changes nothing live (catalogue, bundle, ready, assets all the old
    version) and announces nothing;
  - `staged_assets` is stripped: the stored bundle equals today's bytes;
  - every `invalid_staged_assets` shape refused, nothing written;
  - a PUT of an undeclared path, a wrong size, a wrong sha256 is refused and
    records nothing; an unknown stage and another item's stage are `404`;
  - the last PUT commits: the new version, its copies, its asset rows and its
    file set go live together, and `store … published` is delivered once, after
    the commit;
  - two last PUTs at once: one commit, one announce, both answer `live: true`;
  - an empty list commits at step 1;
  - a second step 1 replaces the pending stage and its bytes;
  - the old file set is removed after the commit (the flat layout on an item's
    first staged publish), and an old-layout item (`asset_set` NULL) still serves
    until its next publish;
  - the sweep removes a set nothing points at, leaves the live set and every
    open stage's set alone, clears a leftover flat folder, and clears the sets of
    an item that is gone;
  - the 24-hour sweep removes a stage and its bytes and announces nothing;
  - unpublish removes the stage too and announces `removed`;
  - the legacy publish (no `staged_assets`) behaves as today and announces
    nothing;
  - the console's `publish-game` and `publish-pack` go through the same commit.
- `cmd/bombers`: the wiring test pins the new kinds equal across `notify`,
  `profiles`, `releases` and the stores (as it does for `dm` and `invite`).

---

## Part 2: ready-copy wiring 2

### What the client changed, and what the Go builder does today

The client's compiler (`client/src/core/compile/compile.ts`) already looks only
for `screen`, `widget` and `share`, and treats `tile`, `modal`, `commands`,
`offers` and `node.js` as ordinary files. That is what `docs/READY_COPY.md` says
wiring 1 is. **The Go builder does not match it** (`readycopy/build.go`):

- `pieceOrder` still has `tile`, `modal`, `commands` and `offers`.
- `appEntry` still takes a non-blank `node.js` as the whole entry.
- `withoutModal` deletes `modal.jsx`/`modal.js`, so an app that imports `./modal`
  fails on the server and builds on the client.
- `synthesizeEntry` still writes `modalSize` and `edgeToEdge` lines, which the
  client never writes.
- The no-piece refusal still names a tile and a modal.

Every app in `bombers/apps/` today has none of those files and no `modalSize` or
`edgeToEdge`, so no stored copy differs yet (the fixtures pass). One app published
with a `commands.js` or an imported `./modal` would get a different program from
the server than the client would make.

The new rules the client wants:
1. `defineNode` → `defineApp` in the generated entry.
2. No `size: { w: 16, h: 9 }` line.
3. The import refusal says "an app can import". The server's sentence already
   says that; READY_COPY.md lets the two differ, so no server change.
4. The Go builder drops the tile, commands, offers, modal and node.js pieces.

### (1) and (2) are a WIRING BUMP, not an edit to wiring 1

A built copy reaches `defineApp` through the link line:
`globalThis.__BOMBERS_LINK__("bombers").defineApp`. A 0.4.3 client's `bombers` has
only `defineNode`, so a `defineApp` copy run on 0.4.3 throws on load and the app
breaks. READY_COPY.md already says a change to its rules is a wiring bump on both
sides. This is exactly what the per-wiring copies were built for.

**How 0.4.3 keeps working:**
- No `requiresApp` floor is needed and no dual window. The version on the copy
  already exists: its `wiring` field.
- 0.4.3 sends `wiring=1` and gets wiring-1 copies, unchanged.
- The new client sends `wiring=2` and gets wiring-2 copies.
- The server builds both while anyone on 0.4.3 has been seen in the last 30 days
  (`users.SupportedWirings`). Nothing about `contract` changes.

**The change (`readycopy`):**
- `Wiring = 2`.
- `builders = {1: buildWiring1, 2: buildWiring2}`.
- `buildWiring2` shares everything with wiring 1 except the app entry.
  - Its entry is the client's new `synthesizeEntry`: pieces `screen`, `widget`,
    `share` only; the first line `import { defineApp } from 'bombers';`; the
    definition `export default defineApp({`; and NO `size`, `modalSize` or
    `edgeToEdge` lines.
  - No `node.js` entry and no `withoutModal`.
  - The refusal: "add a screen.jsx (the page it opens as) or a widget.jsx (its deck
    face)".
- Games are byte-identical between the two wirings (no synthesized entry). They
  still get a wiring-2 copy, because the client keys the copy by wiring. That
  costs one extra build per game per publish.
- The `Copy` it returns says `Wiring: 2`.

### (4) for wiring 1: FROZEN (answered 2026-12-18)

**Answer (Client and Conductor):** the released 0.4.3 still wires tile, modal,
commands, offers and node.js, keeps modal.jsx, and writes modalSize and
edgeToEdge; the old-era removal ran in the 0.4.4 dev cycle. So the Go wiring 1
MATCHES 0.4.3 and stays exactly as it is, frozen, while 0.4.3 users are seen.
Only wiring 2 drops the old pieces. The two cases below are kept as the record of
why.

Wiring 1 is what 0.4.3 runs, and its stored copies are what 0.4.3 users have. Two
cases:

- **If the 0.4.3 client's compiler already looked only for screen, widget and
  share** (the client can say, from its 0.4.3 tag), the Go wiring 1 is simply wrong
  and is fixed to match. Wiring 1 keeps `defineNode` and the `size` line, drops the
  old pieces, `node.js`, `withoutModal`, `modalSize` and `edgeToEdge`.
  - No stored copy moves: a `rebuild` after the deploy is checked against the copies
    already stored, byte for byte. A test builds every app in the store's kept
    sources and compares them.
- **If 0.4.3 still wired the old pieces,** Go wiring 1 matched it and stays as it
  is, frozen. Only wiring 2 drops them.

**Question for Client (answered: yes, it still had them):** did 0.4.3's
`pickEntry` / `synthesizeEntry` still have tile, modal, commands, offers and
node.js?

### Fixtures

- `testdata/ready-copy/` becomes `testdata/ready-copy/wiring-1/` (today's
  cases, kept as they are: they ARE wiring 1) and `testdata/ready-copy/wiring-2/`.
- `TestFixtures` runs each folder through `BuildFor(<its wiring>, …)`.
- **From Client, before the server work starts:**
  - The `--write`d expected files from its wiring-2 compiler, for the same six cases.
  - One new case for both wirings, `app-ordinary-pieces`: a screen plus a
    `commands.js` and a `tile.jsx` that nothing imports, and a `modal.jsx` that the
    screen does import. It pins that those files are ordinary files, on the wiring
    where the decision above says so.
  - Wiring 1 is frozen at the 0.4.3 rules, which today's client no longer runs,
    so its expected files for that case are made by the GO wiring-1 builder and
    checked by hand (the old pieces wired, modal.jsx kept). Only the wiring-2
    expected files come from Client's compiler.
- READY_COPY.md becomes two sections (wiring 1 as it was, wiring 2 the new entry).
  That is Client's file.

### Part 2: tests

- `TestFixtures` per wiring, as above.
- `TestWiringsRegistry` expects `[1, 2]`. `TestBuildForMatchesBuild` builds
  wiring 2.
- `TestBuildRefusals`: the new no-piece sentence on wiring 2. On wiring 2, a
  `node.js` app with no screen or widget is refused.
- `TestBuildSetRule` already covers the newest failing (refuses) versus an older
  one failing (skipped); it moves to the newest being 2.
- `apps` and `activities`: a publish stores two copies (1 and 2) while a wiring-1
  user is recent; `/ready?wiring=2` serves the wiring-2 copy. These are DB tests,
  updated by hand, since they skip here.
- `users.supportedFrom`: newest 2 is always included and 1 is kept while it is seen.
- (If wiring 1 is fixed) every stored app rebuilt under wiring 1 equals its stored
  copy. This one runs on the VPS (DB).

### Part 2: API.md §9C text (Client pastes)

- Wiring 2 exists. The server keeps a copy per wiring a client in use speaks.
- A wiring-2 client asks `?wiring=2`.
- An item published before this deploy with its source deleted
  (`DELETE /admin/items/{kind}/{id}/source`) has no wiring-2 copy until it is
  republished. A wiring-2 client gets `404 no_ready_copy` for it and shows "needs
  an update".

---

## Deploy, and the order against the client release

Part 1 has one migration (the stage tables and `asset_set`); Part 2 has none.
`bombers update apply` runs it. Each is the usual two-step update on the VPS (run
as root):

```
su - bombers -c 'bombers update'
systemctl stop BombersServer; su - bombers -c 'bombers update apply'; systemctl start BombersServer
```

The second line runs only if the first passed. The DB test count goes up by the
new DB tests. I will give the exact expected number with the build.

**Part 1 order:** the server deploy, then the client release that listens.
- Old clients ignore the new kinds.
- Until the client's `store publish` sends `staged_assets`, its publishes are
  today's (live at once, no announce); unpublishes and the console's publishes do
  announce. Once the client release is out, the next server release removes the
  old path.
- After the deploy, check the boot log for the line saying the announce listener
  started.

**Part 2 order: the server FIRST, then the client release that sets `WIRING = 2`.**
- At boot the new server's `RebuildStale` builds the missing wiring-2 copy for
  every item that still has its source. The rebuild's log line counts built and
  failed.
- Then `GET /admin/items` (the admin console's store box): `has_ready` now describes
  the wiring-2 copy, so every `false` is an item a wiring-2 client could not run.
  Republish each one (a new version) BEFORE the client release goes out.
- If the client release went first, every store install on it would show "needs an
  update" until the server caught up.
- Wiring-1 copies keep being built while 0.4.3 users are seen, so nobody on 0.4.3
  notices any of this.

**Suggested sequence:**
1. Client produces the wiring-2 fixtures and the `app-ordinary-pieces` case, and
   answers the 0.4.3 question.
2. Server builds Parts 1 and 2. One grouped compile after Conductor's GO.
3. One push on the user's yes, then the VPS update above.
4. Check the rebuild log and `has_ready`; republish anything false.
5. Client releases with `WIRING = 2`, the new pushes wired, and `store publish` /
   `store republish` sending `staged_assets` and `?stage=`.
6. The next server release refuses a publish without `staged_assets` and deletes
   the old path.
