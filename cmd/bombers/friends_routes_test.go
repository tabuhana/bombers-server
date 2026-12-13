package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/tabuhana/bombers-server/internal/apitokens"
	"github.com/tabuhana/bombers-server/internal/friends"
)

// The real handler must fit the slice main mounts, or this stops compiling.
var _ friendWriter = (*friends.Handler)(nil)

// stubFriendWriter stands in for the handler: reaching it is all the test asks.
type stubFriendWriter struct{ reached *string }

func (s stubFriendWriter) hit(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		*s.reached = name
		w.WriteHeader(http.StatusOK)
	}
}

func (s stubFriendWriter) SendRequest(w http.ResponseWriter, r *http.Request) {
	s.hit("SendRequest")(w, r)
}
func (s stubFriendWriter) AcceptRequest(w http.ResponseWriter, r *http.Request) {
	s.hit("AcceptRequest")(w, r)
}
func (s stubFriendWriter) RejectRequest(w http.ResponseWriter, r *http.Request) {
	s.hit("RejectRequest")(w, r)
}
func (s stubFriendWriter) CancelRequest(w http.ResponseWriter, r *http.Request) {
	s.hit("CancelRequest")(w, r)
}
func (s stubFriendWriter) RemoveFriend(w http.ResponseWriter, r *http.Request) {
	s.hit("RemoveFriend")(w, r)
}
func (s stubFriendWriter) Block(w http.ResponseWriter, r *http.Request) { s.hit("Block")(w, r) }
func (s stubFriendWriter) Unblock(w http.ResponseWriter, r *http.Request) {
	s.hit("Unblock")(w, r)
}

const friendTarget = "01HZZZZZZZZZZZZZZZZZZZZZZZ"

var friendWriteRoutes = []struct {
	method, path, handler string
}{
	{http.MethodPost, "/friends/requests", "SendRequest"},
	{http.MethodPost, "/friends/requests/" + friendTarget + "/accept", "AcceptRequest"},
	{http.MethodPost, "/friends/requests/" + friendTarget + "/reject", "RejectRequest"},
	{http.MethodDelete, "/friends/requests/" + friendTarget, "CancelRequest"},
	{http.MethodDelete, "/friends/" + friendTarget, "RemoveFriend"},
	{http.MethodPost, "/friends/" + friendTarget + "/block", "Block"},
	{http.MethodPost, "/friends/" + friendTarget + "/unblock", "Unblock"},
}

// Every friends write is `friends:write` for a token, and nothing for a session.
// A refusal is the same `403 insufficient_scope` every other scoped route gives.
func TestFriendWritesNeedTheScope(t *testing.T) {
	allBut := []string{}
	for _, s := range apitokens.All {
		if s != apitokens.FriendsWrite {
			allBut = append(allBut, string(s))
		}
	}
	token := func(scopes ...string) func(context.Context) context.Context {
		return func(c context.Context) context.Context {
			return apitokens.WithHolder(c, apitokens.Holder{UserID: "u1", Scopes: apitokens.NewSet(scopes)})
		}
	}

	callers := []struct {
		name   string
		ctx    func(context.Context) context.Context
		passes bool
	}{
		{"a session", func(c context.Context) context.Context { return c }, true},
		{"a token with friends:write", token(string(apitokens.FriendsWrite)), true},
		{"a token with friends:read only", token(string(apitokens.FriendsRead)), false},
		{"a token with every scope but friends:write", token(allBut...), false},
		{"a token with no scopes", token(), false},
	}

	for _, route := range friendWriteRoutes {
		for _, caller := range callers {
			t.Run(route.method+" "+route.path+": "+caller.name, func(t *testing.T) {
				reached := ""
				r := chi.NewRouter()
				registerFriendWrites(r, stubFriendWriter{reached: &reached})

				req := httptest.NewRequest(route.method, route.path, strings.NewReader(`{}`))
				req = req.WithContext(caller.ctx(req.Context()))
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)

				if caller.passes {
					if rec.Code != http.StatusOK || reached != route.handler {
						t.Errorf("status %d, reached %q; want 200 and %s", rec.Code, reached, route.handler)
					}
					return
				}
				if reached != "" {
					t.Errorf("reached %s without the scope", reached)
				}
				if rec.Code != http.StatusForbidden {
					t.Errorf("status = %d, want 403", rec.Code)
				}
				var body struct {
					Error string `json:"error"`
				}
				_ = json.Unmarshal(rec.Body.Bytes(), &body)
				if body.Error != "insufficient_scope" {
					t.Errorf("error = %q, want insufficient_scope", body.Error)
				}
			})
		}
	}
}

// The test above only means something if main mounts the writes through
// registerFriendWrites, and nowhere else. A write registered bare in main is
// valid Go that any token can call.
func TestMainMountsFriendWritesOnlyThroughTheGate(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	if strings.Count(text, "registerFriendWrites(r, friendsHandler)") != 1 {
		t.Error("main.go must call registerFriendWrites(r, friendsHandler) exactly once")
	}
	for _, route := range friendWriteRoutes {
		if strings.Contains(text, "friendsHandler."+route.handler) {
			t.Errorf("main.go registers friendsHandler.%s directly, outside the friends:write gate", route.handler)
		}
	}
}
