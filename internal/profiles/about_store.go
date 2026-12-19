package profiles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// About-card visibility values — mirror the CHECK constraint in the migration.
// 'private' (author only) is the default; 'subject' also lets the person the
// card is about read it.
const (
	AboutVisibilityPrivate = "private"
	AboutVisibilitySubject = "subject"
)

// ErrAboutNotFound is returned when no about-card row exists for an (author,
// subject) pair. Callers branch on it (e.g. GetMyAbout returns an empty default).
var ErrAboutNotFound = errors.New("about-card not found")

// aboutRecord is the in-memory view of an about_cards row. Content is the opaque
// client-owned JSON blob, carried as raw bytes (the server never inspects it).
type aboutRecord struct {
	AuthorID   string
	SubjectID  string
	Content    json.RawMessage
	Visibility string
	UpdatedAt  time.Time
}

const getAboutSQL = `
SELECT author_id, subject_id, content, visibility, updated_at
FROM about_cards
WHERE author_id = $1 AND subject_id = $2
`

func getAbout(ctx context.Context, db dbExecutor, authorID, subjectID string) (*aboutRecord, error) {
	var a aboutRecord
	err := db.QueryRow(ctx, getAboutSQL, authorID, subjectID).Scan(
		&a.AuthorID, &a.SubjectID, &a.Content, &a.Visibility, &a.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrAboutNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get about-card: %w", err)
	}
	return &a, nil
}

// upsertAbout inserts or replaces the caller's about-card for one subject. One
// row per (author, subject), so ON CONFLICT overwrites content + visibility and
// bumps updated_at; created_at is preserved.
//
// The old CTE also returns the card's visibility BEFORE this write, in the same
// round trip: a data-modifying statement's CTE sees the table as it was before
// the statement ran, so it reads the old row even though the upsert replaces it.
// NULL means the card is new. The push needs it to know whether the subject
// could see the card before this write.
const upsertAboutSQL = `
WITH old AS (
  SELECT visibility FROM about_cards WHERE author_id = $1 AND subject_id = $2
)
INSERT INTO about_cards (author_id, subject_id, content, visibility, updated_at)
VALUES ($1, $2, $3, $4, NOW())
ON CONFLICT (author_id, subject_id) DO UPDATE SET
  content    = EXCLUDED.content,
  visibility = EXCLUDED.visibility,
  updated_at = NOW()
RETURNING author_id, subject_id, content, visibility, updated_at, (SELECT visibility FROM old)
`

// upsertAbout returns the saved card and the visibility it had before this write
// (nil when the card is new).
func upsertAbout(ctx context.Context, pool *pgxpool.Pool, a *aboutRecord) (*aboutRecord, *string, error) {
	var out aboutRecord
	var oldVis *string
	err := pool.QueryRow(ctx, upsertAboutSQL, a.AuthorID, a.SubjectID, a.Content, a.Visibility).Scan(
		&out.AuthorID, &out.SubjectID, &out.Content, &out.Visibility, &out.UpdatedAt, &oldVis,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("upsert about-card: %w", err)
	}
	return &out, oldVis, nil
}

const deleteAboutSQL = `DELETE FROM about_cards WHERE author_id = $1 AND subject_id = $2 RETURNING visibility`

// deleteAbout removes the card and returns the visibility it had, and whether a
// row was there at all. Deleting nothing is not an error.
func deleteAbout(ctx context.Context, db dbExecutor, authorID, subjectID string) (string, bool, error) {
	var vis string
	err := db.QueryRow(ctx, deleteAboutSQL, authorID, subjectID).Scan(&vis)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("delete about-card: %w", err)
	}
	return vis, true, nil
}

// aboutRecipients is who hears about a write to an about-card. oldVis and newVis
// are the card's visibility before and after; nil oldVis is a new card, nil newVis
// a deleted one. The author always hears (their other windows re-read
// GET /me/about). The subject hears only when the card was or is shared with
// them AND the two are accepted friends: a private card tells its subject
// nothing, since a frame would reveal that a note about them exists.
func aboutRecipients(authorID, subjectID string, oldVis, newVis *string, friends bool) []string {
	out := []string{authorID}
	shared := (oldVis != nil && *oldVis == AboutVisibilitySubject) ||
		(newVis != nil && *newVis == AboutVisibilitySubject)
	if shared && friends {
		out = append(out, subjectID)
	}
	return out
}

// listAboutByAuthor returns all about-cards the author has written, regardless
// of current friendship — this drives cross-device restore of a user's whole
// private notebook. Ordered by subject for a stable response.
const listAboutByAuthorSQL = `
SELECT author_id, subject_id, content, visibility, updated_at
FROM about_cards
WHERE author_id = $1
ORDER BY subject_id
`

func listAboutByAuthor(ctx context.Context, db dbExecutor, authorID string) ([]aboutRecord, error) {
	rows, err := db.Query(ctx, listAboutByAuthorSQL, authorID)
	if err != nil {
		return nil, fmt.Errorf("list about-cards: %w", err)
	}
	defer rows.Close()

	var out []aboutRecord
	for rows.Next() {
		var a aboutRecord
		if err := rows.Scan(&a.AuthorID, &a.SubjectID, &a.Content, &a.Visibility, &a.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan about-card: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate about-cards: %w", err)
	}
	return out, nil
}
