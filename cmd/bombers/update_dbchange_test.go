package main

import (
	"strings"
	"testing"
)

// `bombers update` runs the database tests only on `--test`; the argument parsing
// is the whole of that rule that can be tested without a database.

func TestParseUpdateArgs(t *testing.T) {
	ok := map[string]updateArgs{
		"":       {},
		"apply":  {Apply: true},
		"--test": {Test: true},
	}
	for in, want := range ok {
		var args []string
		if in != "" {
			args = strings.Fields(in)
		}
		got, err := parseUpdateArgs(args)
		if err != nil || got != want {
			t.Errorf("%q: got %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"apply --test", "--test apply", "--tests", "test", "apply apply", "-test", "now"} {
		if _, err := parseUpdateArgs(strings.Fields(bad)); err == nil {
			t.Errorf("%q must be a usage error", bad)
		}
	}
}
