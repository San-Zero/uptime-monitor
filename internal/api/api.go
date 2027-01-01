// Package api answers the requests described in docs/api.md.
package api

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/San-Zero/uptime-monitor/internal/account"
)

const (
	// Browsers only accept a cookie with the prefix __Host- when it is Secure,
	// has Path=/ and names no domain, so a subdomain cannot replace it.
	sessionCookie = "__Host-session"

	requestTimeout = 10 * time.Second
	maxBodyBytes   = 4 << 10 // 4 KiB
)

type server struct {
	logger *slog.Logger
	db     *pgxpool.Pool
	logins *account.Logins
}

// New returns the handler for every request.
func New(logger *slog.Logger, db *pgxpool.Pool) (http.Handler, error) {
	logins, err := account.NewLogins(db)
	if err != nil {
		return nil, err
	}
	s := &server{logger: logger, db: db, logins: logins}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	// Everything else needs a login, also paths that do not exist: a route that
	// is added without thinking of the login is not open by accident.
	private := http.NewServeMux()
	private.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { problemNotFound.write(w) })
	mux.Handle("/", s.requireLogin(private))

	return limitTime(requireCSRFHeader(mux)), nil
}

// limitTime makes the database calls of a request stop after requestTimeout.
func limitTime(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// requireCSRFHeader refuses a change that another site may have caused: the
// browser adds our cookie by itself, but another site cannot add this header.
func requireCSRFHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Naming the safe methods protects every other one, such as DELETE.
		safe := r.Method == http.MethodGet || r.Method == http.MethodHead
		if !safe && r.Header.Get("X-CSRF-Protection") != "1" {
			problemCSRFHeader.write(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) requireLogin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookie)
		if err != nil { // the only possible error is that there is no cookie
			problemLoginRequired.write(w)
			return
		}
		// The routes that need to know the account come with the sites.
		_, err = account.SessionUser(r.Context(), s.db, cookie.Value)
		if errors.Is(err, account.ErrNoSession) {
			problemLoginRequired.write(w)
			return
		}
		if err != nil {
			s.internalError(w, r, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		LoginName string `json:"login_name"`
		Password  string `json:"password"`
	}
	if !readJSON(w, r, &body) {
		return
	}
	if body.LoginName == "" || body.Password == "" {
		problemInvalidFields.write(w)
		return
	}

	token, err := s.logins.Login(r.Context(), body.LoginName, body.Password)
	var tooMany *account.TooManyAttemptsError
	switch {
	case err == nil:
		setSessionCookie(w, token, int(account.SessionLifetime.Seconds()))
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, account.ErrBadName):
		problemInvalidFields.write(w)
	case errors.Is(err, account.ErrWrongLogin):
		problemWrongLogin.write(w)
	case errors.As(err, &tooMany):
		// Rounded up: a client that waits for exactly this long must not be early.
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(tooMany.RetryAfter.Seconds()))))
		problemTooManyAttempts.write(w)
	default:
		s.internalError(w, r, err)
	}
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		if err := account.EndSession(r.Context(), s.db, cookie.Value); err != nil {
			// Keep the cookie: the session still works, and the user must be able
			// to try again.
			s.internalError(w, r, err)
			return
		}
	}
	setSessionCookie(w, "", -1) // -1 tells the browser to delete it
	w.WriteHeader(http.StatusNoContent)
}

func setSessionCookie(w http.ResponseWriter, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
}

// readJSON fills body, a pointer to a struct. When it returns false, it has
// already answered the request.
func readJSON(w http.ResponseWriter, r *http.Request, body any) bool {
	err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, maxBodyBytes), body, json.RejectUnknownMembers(true))
	// Semantic: correct JSON, but a field is unknown or has the wrong type.
	var semantic *json.SemanticError
	switch {
	case err == nil:
		return true
	case errors.As(err, &semantic):
		problemInvalidFields.write(w)
	default:
		problemInvalidJSON.write(w)
	}
	return false
}

// internalError logs the reason and does not show it to the client.
func (s *server) internalError(w http.ResponseWriter, r *http.Request, err error) {
	// The client has left. That is not our fault, and logging it would let
	// anybody fill the disk. Our own time limit is DeadlineExceeded instead.
	if errors.Is(r.Context().Err(), context.Canceled) {
		return
	}
	s.logger.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
	problemInternal.write(w)
}
