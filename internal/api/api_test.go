package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/San-Zero/uptime-monitor/internal/account"
	"github.com/San-Zero/uptime-monitor/internal/database/dbtest"
)

const (
	goodLogin = `{"login_name":"mark","password":"correct horse battery"}`
	badLogin  = `{"login_name":"mark","password":"staple battery horse"}`
)

func TestMain(m *testing.M) {
	account.LowerBcryptCostForTests()
	m.Run()
}

type testAPI struct {
	t       *testing.T
	handler http.Handler
	db      *pgxpool.Pool
	log     *bytes.Buffer
}

// newAPI has one account, mark.
func newAPI(t *testing.T) testAPI {
	t.Helper()
	db, err := pgxpool.New(t.Context(), dbtest.Migrated(t).String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := account.Create(t.Context(), db, "mark", "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	log := &bytes.Buffer{}
	handler, err := New(slog.New(slog.NewJSONHandler(log, nil)), db)
	if err != nil {
		t.Fatal(err)
	}
	return testAPI{t, handler, db, log}
}

// send adds the CSRF header, and the cookie when there is one.
func (a testAPI) send(method, path, body string, cookie *http.Cookie) *http.Response {
	a.t.Helper()
	r := httptest.NewRequestWithContext(a.t.Context(), method, path, strings.NewReader(body))
	r.Header.Set("X-CSRF-Protection", "1")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	return a.do(r)
}

func (a testAPI) do(r *http.Request) *http.Response {
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, r)
	return w.Result()
}

func (a testAPI) login() *http.Cookie {
	a.t.Helper()
	res := a.send("POST", "/api/login", goodLogin, nil)
	if res.StatusCode != http.StatusNoContent || len(res.Cookies()) != 1 {
		a.t.Fatalf("login: got status %d and %d cookies, want 204 and 1", res.StatusCode, len(res.Cookies()))
	}
	return res.Cookies()[0]
}

// wantProblem also compares the status in the body with the one of the answer.
func wantProblem(t *testing.T, res *http.Response, want problem) {
	t.Helper()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	var got problem
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("status %d with body %q: %v", res.StatusCode, body, err)
	}
	if got != want || res.StatusCode != want.Status {
		t.Errorf("got status %d and %+v, want %+v", res.StatusCode, got, want)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("got content type %q", ct)
	}
}

func TestSessionFromLoginToLogout(t *testing.T) {
	a := newAPI(t)
	wantProblem(t, a.send("GET", "/api/sites", "", nil), problemLoginRequired)

	cookie := a.login()
	// The whole header, because every attribute matters.
	want := "__Host-session=" + cookie.Value + "; Path=/; Max-Age=604800; HttpOnly; Secure; SameSite=Strict"
	if cookie.Raw != want || cookie.Value == "" {
		t.Errorf("got cookie %q, want %q", cookie.Raw, want)
	}
	// 404 and not 401: the login worked, and there are no sites yet.
	wantProblem(t, a.send("GET", "/api/sites", "", cookie), problemNotFound)

	res := a.send("POST", "/api/logout", "", cookie)
	if res.StatusCode != http.StatusNoContent || len(res.Cookies()) != 1 || res.Cookies()[0].MaxAge != -1 {
		t.Errorf("logout: got status %d and cookies %v, want 204 and a deleted cookie", res.StatusCode, res.Cookies())
	}
	wantProblem(t, a.send("GET", "/api/sites", "", cookie), problemLoginRequired)
}

func TestLogoutWithoutASession(t *testing.T) {
	a := newAPI(t)
	for _, cookie := range []*http.Cookie{nil, {Name: sessionCookie, Value: "unknown"}} {
		if res := a.send("POST", "/api/logout", "", cookie); res.StatusCode != http.StatusNoContent {
			t.Errorf("cookie %v: got status %d, want 204", cookie, res.StatusCode)
		}
	}
}

func TestLoginErrors(t *testing.T) {
	a := newAPI(t)
	tests := []struct {
		name, body string
		want       problem
	}{
		{"wrong password", badLogin, problemWrongLogin},
		{"no such account", strings.Replace(badLogin, "mark", "nobody", 1), problemWrongLogin},
		{"broken JSON", `{"login_name":`, problemInvalidJSON},
		{"no body", ``, problemInvalidJSON},
		{"too large", `{"login_name":"mark","password":"` + strings.Repeat("a", 5000) + `"}`, problemInvalidJSON},
		// The JSON itself is complete and correct here.
		{"too large after the JSON", goodLogin + strings.Repeat(" ", 5000), problemInvalidJSON},
		{"no password", `{"login_name":"mark"}`, problemInvalidFields},
		{"no name", `{"password":"correct horse battery"}`, problemInvalidFields},
		{"null", `null`, problemInvalidFields},
		{"unknown field", `{"login_name":"mark","password":"correct horse battery","admin":true}`, problemInvalidFields},
		{"password is a number", `{"login_name":"mark","password":123456789012345}`, problemInvalidFields},
		{"impossible name", `{"login_name":"two words","password":"correct horse battery"}`, problemInvalidFields},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := a.send("POST", "/api/login", tt.body, nil)
			if len(res.Cookies()) != 0 {
				t.Error("got a cookie")
			}
			wantProblem(t, res, tt.want)
		})
	}
}

func TestLoginIsBlockedAfterFiveFailures(t *testing.T) {
	a := newAPI(t)
	for range 5 {
		wantProblem(t, a.send("POST", "/api/login", badLogin, nil), problemWrongLogin)
	}
	res := a.send("POST", "/api/login", goodLogin, nil)
	wantProblem(t, res, problemTooManyAttempts)
	// The test itself takes a moment, so not exactly 900.
	if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err != nil || s <= 870 || s > 900 {
		t.Errorf("got Retry-After %d and error %v, want about 900", s, err)
	}
}

func TestChangesNeedTheCSRFHeader(t *testing.T) {
	a := newAPI(t)
	cookie := a.login()
	for _, value := range []string{"", "0"} {
		for _, target := range []string{"POST /api/login", "POST /api/logout", "PATCH /api/sites/1", "DELETE /api/sites/1"} {
			method, path, _ := strings.Cut(target, " ")
			r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(goodLogin))
			r.AddCookie(cookie)
			if value != "" {
				r.Header.Set("X-CSRF-Protection", value)
			}
			wantProblem(t, a.do(r), problemCSRFHeader)
		}
	}

	// The refused logout did not end the session, and GET needs no header.
	r := httptest.NewRequestWithContext(t.Context(), "GET", "/api/sites", nil)
	r.AddCookie(cookie)
	wantProblem(t, a.do(r), problemNotFound)
}

func TestDatabaseFailureIsNotShownAndKeepsTheCookie(t *testing.T) {
	a := newAPI(t)
	cookie := a.login()
	a.db.Close()

	wantProblem(t, a.send("POST", "/api/login", goodLogin, nil), problemInternal)
	wantProblem(t, a.send("GET", "/api/sites", "", cookie), problemInternal)
	res := a.send("POST", "/api/logout", "", cookie)
	if len(res.Cookies()) != 0 {
		t.Error("logout deleted the cookie although the session still exists")
	}
	wantProblem(t, res, problemInternal)

	log := a.log.String()
	if n := strings.Count(log, "request failed"); n != 3 {
		t.Errorf("got %d log lines, want 3", n)
	}
	for _, secret := range []string{"correct horse battery", cookie.Value, "mark"} {
		if strings.Contains(log, secret) {
			t.Errorf("the log contains %q", secret)
		}
	}
}

func TestLogStaysShort(t *testing.T) {
	a := newAPI(t)
	a.db.Close()
	cookie := &http.Cookie{Name: sessionCookie, Value: "made up"}
	// A Chinese character is 3 bytes, so the cut is inside one of them.
	path := "/" + strings.Repeat("密", 100_000)

	wantProblem(t, a.send(strings.Repeat("A", 100_000), path, "", cookie), problemInternal)

	var line struct {
		Method string `json:"method"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal(a.log.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("A", 16) + "..."; line.Method != want {
		t.Errorf("got method %q, want %q", line.Method, want)
	}
	if want := "/" + strings.Repeat("密", 66) + "..."; line.Path != want || !utf8.ValidString(line.Path) {
		t.Errorf("got path %q, want %q", line.Path, want)
	}
	if n := a.log.Len(); n > 1000 {
		t.Errorf("the log line has %d bytes", n)
	}
}

func TestClientThatLeftIsNotLogged(t *testing.T) {
	a := newAPI(t)
	cookie := a.login()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	for _, target := range []string{"POST /api/login", "POST /api/logout", "GET /api/sites"} {
		method, path, _ := strings.Cut(target, " ")
		r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(goodLogin))
		r.Header.Set("X-CSRF-Protection", "1")
		r.AddCookie(cookie)
		a.do(r)
	}

	if a.log.Len() != 0 {
		t.Errorf("got log %s", a.log)
	}
}

// deadlines records how much time every query has left. pgx calls it.
type deadlines struct{ left []time.Duration }

func (d *deadlines) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	var left time.Duration // stays 0 without a time limit
	if deadline, ok := ctx.Deadline(); ok {
		left = time.Until(deadline)
	}
	d.left = append(d.left, left)
	return ctx
}

func (d *deadlines) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestEveryQueryHasATimeLimit(t *testing.T) {
	a := newAPI(t)
	config := a.db.Config()
	recorded := &deadlines{}
	config.ConnConfig.Tracer = recorded
	db, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if a.handler, err = New(slog.New(slog.DiscardHandler), db); err != nil {
		t.Fatal(err)
	}

	cookie := a.login()
	a.send("GET", "/api/sites", "", cookie)
	a.send("POST", "/api/logout", "", cookie)

	// The login has two queries, the other requests one each.
	if len(recorded.left) != 4 {
		t.Fatalf("got %d queries, want 4", len(recorded.left))
	}
	for i, left := range recorded.left {
		// Far from both limits, so that a slow machine does not fail the test.
		if left <= 0 || left > 10*time.Second {
			t.Errorf("query %d had %v left, want at most 10s", i, left)
		}
	}
}

// slowBody takes 9.5 seconds to arrive.
type slowBody struct{ io.Reader }

func (b slowBody) Read(p []byte) (int, error) {
	time.Sleep(9500 * time.Millisecond)
	return b.Reader.Read(p)
}

func TestTimeLimitStartsAfterTheBody(t *testing.T) {
	// synctest gives the test a fake clock, so the sleep takes no real time.
	synctest.Test(t, func(t *testing.T) {
		handler := limitTime(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			deadline, ok := r.Context().Deadline()
			if left := time.Until(deadline); !ok || left != 10*time.Second {
				t.Errorf("%v left, want 10s", left)
			}
			if body, err := io.ReadAll(r.Body); string(body) != goodLogin || err != nil {
				t.Errorf("got body %q and error %v", body, err)
			}
		}))
		body := slowBody{strings.NewReader(goodLogin)}
		r := httptest.NewRequestWithContext(t.Context(), "POST", "/api/login", body)
		handler.ServeHTTP(httptest.NewRecorder(), r)
	})
}
