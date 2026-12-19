package friends

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/auth"
	"github.com/tabuhana/bombers-server/internal/dbtest"
)

// These run the real handlers against Postgres with a recording Notify, to pin
// WHO is nudged by each write. They skip on a desktop with no database. The ids
// are the ULID-shaped constants cancel_test.go declares (me < them < other).

// The ids are upper-case ULIDs, and users_username_canonical_matches requires
// username_canonical to be the lower-cased username, so it is lower($1).
func dbAddUser(t *testing.T, pool *pgxpool.Pool, id string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO users (id, username, username_canonical, friend_code) VALUES ($1, $1, lower($1), $1)`, id); err != nil {
		t.Fatalf("insert user %s: %v", id, err)
	}
}

func dbAddFriendship(t *testing.T, pool *pgxpool.Pool, a, b, state, requestedBy string) {
	t.Helper()
	userA, userB := canonicalPair(a, b)
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO friendships (user_a_id, user_b_id, state, requested_by) VALUES ($1, $2, $3, $4)`,
		userA, userB, state, requestedBy); err != nil {
		t.Fatalf("insert friendship: %v", err)
	}
}

// dbRouter mounts the write routes as main.go does, behind a stand-in for
// RequireAuth that reads the caller from X-Test-User.
func dbRouter(pool *pgxpool.Pool) (http.Handler, *[]string) {
	var nudged []string
	h := NewHandler(pool, func(userID string) { nudged = append(nudged, userID) })
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if u := req.Header.Get("X-Test-User"); u != "" {
				req = req.WithContext(auth.WithUserID(req.Context(), u))
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Post("/friends/requests/{requesterID}/accept", h.AcceptRequest)
	r.Post("/friends/{userID}/block", h.Block)
	r.Post("/friends/{userID}/unblock", h.Unblock)
	return r, &nudged
}

func dbPost(h http.Handler, caller, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.Header.Set("X-Test-User", caller)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func wantNudges(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("nudged %v, want %v", got, want)
	}
}

func TestDBBlockFromAcceptedNudgesActorAndTarget(t *testing.T) {
	pool := dbtest.New(t)
	dbAddUser(t, pool, me)
	dbAddUser(t, pool, them)
	dbAddFriendship(t, pool, me, them, StateAccepted, me)
	h, nudged := dbRouter(pool)

	rec := dbPost(h, me, "/friends/"+them+"/block")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	wantNudges(t, *nudged, me, them)
}

func TestDBBlockWithNoRowNudgesActorOnly(t *testing.T) {
	pool := dbtest.New(t)
	dbAddUser(t, pool, me)
	dbAddUser(t, pool, them)
	h, nudged := dbRouter(pool)

	rec := dbPost(h, me, "/friends/"+them+"/block")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	wantNudges(t, *nudged, me)
}

func TestDBUnblockNudgesActorOnly(t *testing.T) {
	pool := dbtest.New(t)
	dbAddUser(t, pool, me)
	dbAddUser(t, pool, them)
	dbAddFriendship(t, pool, me, them, StateBlocked, me)
	h, nudged := dbRouter(pool)

	rec := dbPost(h, me, "/friends/"+them+"/unblock")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	wantNudges(t, *nudged, me)
}

func TestDBAcceptNudgesRequesterAndActor(t *testing.T) {
	pool := dbtest.New(t)
	dbAddUser(t, pool, me)
	dbAddUser(t, pool, them)
	// `them` asked; `me` accepts.
	dbAddFriendship(t, pool, me, them, StatePending, them)
	h, nudged := dbRouter(pool)

	rec := dbPost(h, me, "/friends/requests/"+them+"/accept")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	wantNudges(t, *nudged, them, me)
}
