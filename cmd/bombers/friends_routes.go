package main

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/tabuhana/bombers-server/internal/apitokens"
)

// friendWriter is the slice of the friends handler that changes the graph.
// *friends.Handler satisfies it; the test hands in a stub that only records
// that it was reached.
type friendWriter interface {
	SendRequest(http.ResponseWriter, *http.Request)
	AcceptRequest(http.ResponseWriter, *http.Request)
	RejectRequest(http.ResponseWriter, *http.Request)
	CancelRequest(http.ResponseWriter, *http.Request)
	RemoveFriend(http.ResponseWriter, *http.Request)
	Block(http.ResponseWriter, *http.Request)
	Unblock(http.ResponseWriter, *http.Request)
}

// registerFriendWrites mounts every route that changes the friend graph behind
// `friends:write`. A session passes unscoped, as it does on every scoped route;
// a token must hold the scope or is refused `403 insufficient_scope`. Before
// this these sat bare in the auth group, so a token granted only `store:read`
// could send, accept and remove friends and block people.
//
// It must be called inside the RequireAuth group.
func registerFriendWrites(r chi.Router, h friendWriter) {
	r.Group(func(r chi.Router) {
		r.Use(apitokens.RequireScope(apitokens.FriendsWrite))
		r.Post("/friends/requests", h.SendRequest)
		r.Post("/friends/requests/{requesterID}/accept", h.AcceptRequest)
		r.Post("/friends/requests/{requesterID}/reject", h.RejectRequest)
		r.Delete("/friends/requests/{addresseeID}", h.CancelRequest)
		r.Delete("/friends/{userID}", h.RemoveFriend)
		r.Post("/friends/{userID}/block", h.Block)
		r.Post("/friends/{userID}/unblock", h.Unblock)
	})
}
