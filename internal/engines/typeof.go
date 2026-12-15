package engines

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// TypeOf answers the TYPE of a published engine: its manifest's `engine`, read as the
// client reads it (`engineTypeOf`): a JSON STRING only, trimmed; anything else (absent,
// a number, an object) is "". found is false when no engine has that id. A game's ready
// copy is built against this: `bombers/engine/<type>` must be the type of the engine
// the game requires. The server still does not judge what a type MEANS.
//
// A database failure is the error and is never "not found", so a build that could not
// ask is not mistaken for a game that names an engine nobody published.
func TypeOf(ctx context.Context, db dbExecutor, id string) (engineType string, found bool, err error) {
	err = db.QueryRow(ctx, `
SELECT CASE WHEN jsonb_typeof(bundle->'manifest'->'engine') = 'string'
            THEN bundle->'manifest'->>'engine' ELSE '' END
FROM engines WHERE id = $1`, id).Scan(&engineType)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read engine type: %w", err)
	}
	return strings.TrimSpace(engineType), true, nil
}
