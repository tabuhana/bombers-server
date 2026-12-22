# Ready-copy fixtures

One folder per wiring; `TestFixtures` builds each case with `BuildFor(<wiring>, ...)`.

- `wiring-1/` is frozen at the 0.4.3 rules (defineNode, tile/modal/commands/offers
  and node.js wired, modalSize/edgeToEdge written). Its expected files were made by
  this Go builder and checked by hand, because the client's compiler no longer runs
  those rules.
- `wiring-2/` expected files come from the client's `--write`d fixtures (its new
  compiler: defineApp, screen/widget/share only). Games build identically under both
  wirings, so the game cases are the same files in both folders, and
  `unknown-import-fails` only checks that the build is refused.

The two engine cases (`engine-core-and-part`, `engine-imports-bombers`) are in
`wiring-2/` only: engines have no ready copy under wiring 1, so a wiring-1 pass skips
any `"kind": "engine"` case. An engine case holds `expected.js` (the core's code,
exactly) and `expected-engine-parts.json` (one line of JSON: part name to that part's
built code, keys sorted, trailing newline), compared byte for byte against the JSON of
`Copy.EngineParts`. A refused engine case has `expected-error.txt`, which, like every
refused case, only has to be refused: the build must be a `*BuildError`, its text is
not compared. All five files are copied byte for byte from the client's
`scripts/fixtures/ready-copy`.

`app-ordinary-pieces` (a screen that imports `./modal`, plus a `commands.js` and a
`tile.jsx` nothing imports) is in both folders. Under wiring 2 it builds and holds
only the screen and the modal. Under wiring 1 it is REFUSED, and that is the frozen
0.4.3 behaviour, not a fault: those rules take `modal.jsx` out of an app's files
(`withoutModal`), so `./modal` matches nothing. Its `expected-error.txt` holds the
words this builder says.

`app-start` (an app with a `start.js`, copied byte for byte from the client) is in
`wiring-2/` only. Under wiring 1 `start.js` is an ordinary file nothing imports,
which `TestWiring1IgnoresStart` in `build_test.go` pins separately, using the same
input.
