package friends

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tabuhana/bombers-server/internal/auth"
)

// There is no Postgres in these tests, on purpose (the same choice messaging
// makes). fakeDB answers the one statement CancelRequest runs by doing in Go
// what deletePendingRequestSQL says, which checks the handler's wiring — what
// it asks, what it answers, whom it nudges — and NOT the SQL itself. The SQL's
// clauses are pinned separately, as text, in TestDeletePendingRequestSQL: a
// fake agreeing with a query that had lost its `state = 'pending'` would prove
// nothing.

// Real ULIDs, ordered me < them < other, so canonicalPair puts me first.
const (
	me    = "01J0000000000000000000000A"
	them  = "01J0000000000000000000000B"
	other = "01J0000000000000000000000C"
)

type fakeDB struct {
	rows    map[[2]string]friendshipRow
	execs   int
	execErr error
}

func newFakeDB(rows ...friendshipRow) *fakeDB {
	db := &fakeDB{rows: map[[2]string]friendshipRow{}}
	for _, r := range rows {
		db.rows[[2]string{r.UserA, r.UserB}] = r
	}
	return db
}

func (f *fakeDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.execs++
	if f.execErr != nil {
		return pgconn.CommandTag{}, f.execErr
	}
	if sql != deletePendingRequestSQL {
		return pgconn.CommandTag{}, fmt.Errorf("fakeDB: unexpected statement %q", sql)
	}
	key := [2]string{args[0].(string), args[1].(string)}
	by := args[2].(string)
	row, ok := f.rows[key]
	if !ok || row.State != StatePending || row.RequestedBy != by {
		return pgconn.NewCommandTag("DELETE 0"), nil
	}
	delete(f.rows, key)
	return pgconn.NewCommandTag("DELETE 1"), nil
}

func (f *fakeDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return errRow{}
}

type errRow struct{}

func (errRow) Scan(...any) error { return errors.New("fakeDB: QueryRow is not expected on this path") }

// pair builds a canonical friendships row between a and b.
func pair(a, b, state, requestedBy string) friendshipRow {
	userA, userB := canonicalPair(a, b)
	return friendshipRow{UserA: userA, UserB: userB, State: state, RequestedBy: requestedBy}
}

// testHandler wires CancelRequest exactly as main.go registers it, behind a
// stand-in for RequireAuth that puts `caller` in the context ("" = no user).
func testHandler(db *fakeDB, caller string) (http.Handler, *[]string) {
	var nudged []string
	h := &Handler{db: db, notify: func(userID string) { nudged = append(nudged, userID) }}
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if caller != "" {
				req = req.WithContext(auth.WithUserID(req.Context(), caller))
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Delete("/friends/requests/{addresseeID}", h.CancelRequest)
	return r, &nudged
}

func cancel(t *testing.T, h http.Handler, addressee string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/friends/requests/"+addressee, nil))
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body is not JSON: %q (%v)", rec.Body.String(), err)
	}
	return body.Error
}

func TestCancelRequestRemovesMyPendingRequestAndNudgesThem(t *testing.T) {
	db := newFakeDB(pair(me, them, StatePending, me))
	h, nudged := testHandler(db, me)

	rec := cancel(t, h, them)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body %q)", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 carries a body: %q", rec.Body.String())
	}
	if len(db.rows) != 0 {
		t.Errorf("the pending row is still there: %+v", db.rows)
	}
	if len(*nudged) != 2 || (*nudged)[0] != them || (*nudged)[1] != me {
		t.Errorf("nudged %v, want the addressee then the actor [%s %s]", *nudged, them, me)
	}
}

// The pair is canonical, so a request sent "downwards" (the caller's id sorts
// AFTER the addressee's) must be found just the same.
func TestCancelRequestWorksWhicheverWayThePairSorts(t *testing.T) {
	db := newFakeDB(pair(them, me, StatePending, them))
	h, nudged := testHandler(db, them)

	if rec := cancel(t, h, me); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body %q)", rec.Code, rec.Body.String())
	}
	// Here the caller is `them` and the addressee is `me`: addressee, then actor.
	if len(db.rows) != 0 || len(*nudged) != 2 || (*nudged)[0] != me || (*nudged)[1] != them {
		t.Errorf("rows %+v, nudged %v", db.rows, *nudged)
	}
}

func TestCancelRequestNothingToCancelIs404AndChangesNothing(t *testing.T) {
	cases := []struct {
		name      string
		rows      []friendshipRow
		addressee string
	}{
		{"no row at all", nil, them},
		{"already friends", []friendshipRow{pair(me, them, StateAccepted, me)}, them},
		{"I blocked them", []friendshipRow{pair(me, them, StateBlocked, me)}, them},
		{"they blocked me", []friendshipRow{pair(me, them, StateBlocked, them)}, them},
		{"they sent it, not me", []friendshipRow{pair(me, them, StatePending, them)}, them},
		{"my request is to someone else", []friendshipRow{pair(me, other, StatePending, me)}, them},
		{"myself", nil, me},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newFakeDB(tc.rows...)
			before := len(db.rows)
			h, nudged := testHandler(db, me)

			rec := cancel(t, h, tc.addressee)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404 (body %q)", rec.Code, rec.Body.String())
			}
			if code := errorCode(t, rec); code != errNoPendingRequest {
				t.Errorf("error = %q, want %q", code, errNoPendingRequest)
			}
			if len(db.rows) != before {
				t.Errorf("rows changed: %+v", db.rows)
			}
			if len(*nudged) != 0 {
				t.Errorf("nudged %v on a refusal", *nudged)
			}
		})
	}
}

func TestCancelRequestTwiceIs404TheSecondTime(t *testing.T) {
	db := newFakeDB(pair(me, them, StatePending, me))
	h, nudged := testHandler(db, me)

	if rec := cancel(t, h, them); rec.Code != http.StatusNoContent {
		t.Fatalf("first cancel: status = %d, want 204", rec.Code)
	}
	rec := cancel(t, h, them)
	if rec.Code != http.StatusNotFound || errorCode(t, rec) != errNoPendingRequest {
		t.Fatalf("second cancel: %d %q, want 404 %q", rec.Code, rec.Body.String(), errNoPendingRequest)
	}
	if len(*nudged) != 2 {
		t.Errorf("nudged %v, want two nudges (addressee, actor) for the one cancel that landed", *nudged)
	}
}

func TestCancelRequestMalformedIDIs400BeforeAnyQuery(t *testing.T) {
	for _, id := range []string{
		"not-a-user",
		"01J0000000000000000000000",   // 25 characters
		"01J0000000000000000000000AA", // 27 characters
		"01J000000000000000000000IU",  // I and U are not Crockford base32
		"81J0000000000000000000000A",  // overflows 128 bits
		"%00",
	} {
		t.Run(id, func(t *testing.T) {
			db := newFakeDB(pair(me, them, StatePending, me))
			h, nudged := testHandler(db, me)

			rec := cancel(t, h, id)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %q)", rec.Code, rec.Body.String())
			}
			if code := errorCode(t, rec); code != errInvalidUserID {
				t.Errorf("error = %q, want %q", code, errInvalidUserID)
			}
			if db.execs != 0 || len(*nudged) != 0 {
				t.Errorf("a malformed id reached the database (%d execs) or nudged %v", db.execs, *nudged)
			}
		})
	}
}

func TestCancelRequestDatabaseFailureIs500WithNoNudge(t *testing.T) {
	db := newFakeDB(pair(me, them, StatePending, me))
	db.execErr = errors.New("connection reset")
	h, nudged := testHandler(db, me)

	rec := cancel(t, h, them)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if len(*nudged) != 0 {
		t.Errorf("nudged %v after a failed delete", *nudged)
	}
}

func TestCancelRequestWithoutAUserIs401(t *testing.T) {
	db := newFakeDB(pair(me, them, StatePending, me))
	h, nudged := testHandler(db, "")

	rec := cancel(t, h, them)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if db.execs != 0 || len(*nudged) != 0 {
		t.Errorf("an unauthenticated call reached the database or nudged")
	}
}

// The fake above does in Go what this statement says. These are the clauses
// that make it say the right thing; losing any one of them would let a cancel
// delete a friendship, a block, or a request the caller didn't send.
func TestDeletePendingRequestSQL(t *testing.T) {
	sql := strings.Join(strings.Fields(deletePendingRequestSQL), " ")
	for _, clause := range []string{
		"DELETE FROM friendships",
		"user_a_id = $1 AND user_b_id = $2",
		"state = 'pending'",
		"requested_by = $3",
	} {
		if !strings.Contains(sql, clause) {
			t.Errorf("deletePendingRequestSQL has lost %q:\n%s", clause, deletePendingRequestSQL)
		}
	}
}
