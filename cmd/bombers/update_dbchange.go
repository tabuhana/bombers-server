package main

import (
	"fmt"
	"strings"
)

// The real-database tests run ONLY when the operator types `bombers update --test`.
// A plain `bombers update` pulls, builds and stages without them. The user chose
// this on 2026-12-20: the earlier rule ran them whenever an update "changed the
// database", which in practice was nearly every update.
//
// There is no automatic decision any more, and none may come back: nothing here
// compares migrations, commits or packages, and no record of the installed version
// is kept.

// skippedNotAsked is the stage record's reason for running no tests.
const skippedNotAsked = "not asked for (no --test)"

// ── the arguments ───────────────────────────────────────────────────────────

type updateArgs struct {
	// Apply is `update apply`.
	Apply bool
	// Test is `update --test`: the only way the database tests run.
	Test bool
}

// parseUpdateArgs accepts exactly `update`, `update --test` and `update apply`.
func parseUpdateArgs(args []string) (updateArgs, error) {
	switch {
	case len(args) == 0:
		return updateArgs{}, nil
	case len(args) == 1 && args[0] == "apply":
		return updateArgs{Apply: true}, nil
	case len(args) == 1 && args[0] == "--test":
		return updateArgs{Test: true}, nil
	}
	return updateArgs{}, fmt.Errorf("unknown argument %q — use `bombers update`, `bombers update --test` or `bombers update apply`", strings.Join(args, " "))
}
