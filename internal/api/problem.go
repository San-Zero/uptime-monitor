package api

import (
	"encoding/json/v2"
	"net/http"
)

// problem is an error answer (RFC 9457). docs/api.md lists them.
type problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
}

var (
	problemInvalidJSON     = problem{"/problems/invalid-json", "The request body is not valid JSON or is too large", http.StatusBadRequest}
	problemWrongLogin      = problem{"/problems/wrong-login", "Wrong login name or password", http.StatusUnauthorized}
	problemLoginRequired   = problem{"/problems/login-required", "Log in first", http.StatusUnauthorized}
	problemCSRFHeader      = problem{"/problems/csrf-header-missing", "The header X-CSRF-Protection: 1 is missing", http.StatusForbidden}
	problemNotFound        = problem{"/problems/not-found", "Not found", http.StatusNotFound}
	problemInvalidFields   = problem{"/problems/invalid-fields", "A field is missing, unknown or not allowed", http.StatusUnprocessableEntity}
	problemTooManyAttempts = problem{"/problems/too-many-attempts", "Too many login attempts, try again later", http.StatusTooManyRequests}
	problemInternal        = problem{"/problems/internal", "Something went wrong on the server", http.StatusInternalServerError}
)

func (p problem) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	// The status is already sent, so a failed write (the client has left) cannot
	// be reported to anybody.
	_ = json.MarshalWrite(w, p)
}
