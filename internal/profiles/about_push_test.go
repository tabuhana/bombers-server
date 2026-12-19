package profiles

import (
	"reflect"
	"strings"
	"testing"
)

func vis(s string) *string { return &s }

func TestAboutRecipients(t *testing.T) {
	const author, subject = "author", "subject"
	both := []string{author, subject}
	only := []string{author}

	cases := []struct {
		name     string
		oldVis   *string
		newVis   *string
		friends  bool
		expected []string
	}{
		{"new private", nil, vis("private"), true, only},
		{"private to private", vis("private"), vis("private"), true, only},
		{"private to subject", vis("private"), vis("subject"), true, both},
		{"new subject", nil, vis("subject"), true, both},
		{"subject to subject", vis("subject"), vis("subject"), true, both},
		{"subject to private", vis("subject"), vis("private"), true, both},
		{"delete of subject", vis("subject"), nil, true, both},
		{"delete of private", vis("private"), nil, true, only},
		{"private to subject, not friends", vis("private"), vis("subject"), false, only},
		{"subject to subject, not friends", vis("subject"), vis("subject"), false, only},
		{"subject to private, not friends", vis("subject"), vis("private"), false, only},
		{"delete of subject, not friends", vis("subject"), nil, false, only},
	}
	for _, c := range cases {
		got := aboutRecipients(author, subject, c.oldVis, c.newVis, c.friends)
		if !reflect.DeepEqual(got, c.expected) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.expected)
		}
	}
}

// The two statements carry the old visibility out of the write itself. Losing
// either clause would leave the push unable to tell a private card from a shared
// one, so they are pinned as text (the DB test checks they work).
func TestAboutSQLReturnsTheOldVisibility(t *testing.T) {
	up := strings.Join(strings.Fields(upsertAboutSQL), " ")
	for _, clause := range []string{
		"WITH old AS ( SELECT visibility FROM about_cards WHERE author_id = $1 AND subject_id = $2 )",
		"RETURNING author_id, subject_id, content, visibility, updated_at, (SELECT visibility FROM old)",
	} {
		if !strings.Contains(up, clause) {
			t.Errorf("upsertAboutSQL has lost %q:\n%s", clause, upsertAboutSQL)
		}
	}

	del := strings.Join(strings.Fields(deleteAboutSQL), " ")
	if !strings.Contains(del, "RETURNING visibility") {
		t.Errorf("deleteAboutSQL has lost RETURNING visibility:\n%s", deleteAboutSQL)
	}
}
