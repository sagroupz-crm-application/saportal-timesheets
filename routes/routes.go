// Package routes — routes.go: timesheets service endpoint registrations.
package routes

import (
	"net/http"

	"timesheets/handler"
	"timesheets/services"
)

// New builds the HTTP mux with all timesheets routes wired.
func New(h *handler.Handler, jwtm *services.Manager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", Health("timesheets"))
	mux.HandleFunc("GET /openapi.yaml", OpenAPI)

	authed := func(next http.Handler) http.Handler {
		return Authn(jwtm)(RequireFeature(h.DB, "timesheets")(next))
	}

	mux.Handle("POST /api/v1/timesheets", authed(http.HandlerFunc(h.UpsertEntry)))
	mux.Handle("GET /api/v1/timesheets", authed(http.HandlerFunc(h.ListEntries)))
	mux.Handle("PATCH /api/v1/timesheets/{id}", authed(http.HandlerFunc(h.PatchEntry)))
	mux.Handle("DELETE /api/v1/timesheets/{id}", authed(http.HandlerFunc(h.DeleteEntry)))
	mux.Handle("POST /api/v1/timesheets/submit", authed(http.HandlerFunc(h.SubmitWeek)))
	mux.Handle("POST /api/v1/timesheets/decide", authed(http.HandlerFunc(h.DecideWeek)))
	mux.Handle("GET /api/v1/timesheets/submissions/{id}", authed(http.HandlerFunc(h.GetSubmission)))

	return Chain(mux, Logger, CORS, ClientIP)
}
