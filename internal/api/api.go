// Package api answers the requests described in docs/api.md.
package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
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

	// The client chooses the method and the path, so the log only gets the start.
	maxLoggedMethodBytes = 16
	maxLoggedPathBytes   = 200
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

	// The CSRF check comes first: a refused request is not worth reading.
	return requireCSRFHeader(limitTime(mux)), nil
}

// limitTime reads the body, then makes the database calls of the request stop
// after requestTimeout. A client that sends slowly must not use up that time;
// the ReadTimeout of the server limits the reading. Every route gets this, so a
// new one does not have to think of it.
func limitTime(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		// The handler reads the same bytes and then gets the same error, so it
		// answers a broken or too large body as if it had read it itself.
		if err == nil {
			err = io.EOF
		}
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), errorReader{err}))

		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// errorReader has no bytes, only an error.
type errorReader struct{ err error }

func (e errorReader) Read([]byte) (int, error) { return 0, e.err }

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
// already answered the request. limitTime has already limited the size.
func readJSON(w http.ResponseWriter, r *http.Request, body any) bool {
	err := json.UnmarshalRead(r.Body, body, json.RejectUnknownMembers(true))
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
	s.logger.Error("request failed", "method", shorten(r.Method, maxLoggedMethodBytes),
		"path", shorten(r.URL.Path, maxLoggedPathBytes), "error", err)
	problemInternal.write(w)
}

// shorten keeps at most limit bytes of s, and adds "..." when it cut.
func shorten(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	// The cut may be inside a character. ToValidUTF8 removes the broken rest.
	return strings.ToValidUTF8(s[:limit], "") + "..."
}
