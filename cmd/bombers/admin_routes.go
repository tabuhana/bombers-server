package main

import (
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/admin"
	"github.com/tabuhana/bombers-server/internal/adminapi"
	"github.com/tabuhana/bombers-server/internal/apitokens"
	"github.com/tabuhana/bombers-server/internal/bugreports"
	"github.com/tabuhana/bombers-server/internal/startupreports"
)

// mountAdmin is the ONE place the operator's routes are gated and registered:
// session only (a token must never reach the operator's view), then admin, then
// the data view, the bug reports and the startup reports. main calls it, and the
// gate test calls the same function, so the test cannot drift from what main
// serves. r must already be behind RequireAuth.
func mountAdmin(r chi.Router, pool *pgxpool.Pool, data *adminapi.Handler, reports *bugreports.Handler, startup *startupreports.Handler) {
	r.Group(func(r chi.Router) {
		r.Use(apitokens.SessionOnly)
		r.Use(admin.RequireAdmin(pool))
		data.Mount(r)
		reports.MountAdmin(r)
		startup.MountAdmin(r)
	})
}
