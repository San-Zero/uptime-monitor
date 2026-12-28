package check

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/San-Zero/uptime-monitor/internal/sitestate"
	"github.com/San-Zero/uptime-monitor/internal/ssrf"
)

// behaviour is what a fake site does with a request.
type behaviour func(req *http.Request) (*http.Response, error)

// fakeNetwork is a RoundTripper that maps a host name to its behaviour, so
// that these tests never use the real network.
type fakeNetwork struct {
	hosts map[string]behaviour

	mu         sync.Mutex // the reference sites are contacted at the same time
	contacted  []string
	unfinished int
}

func (n *fakeNetwork) RoundTrip(req *http.Request) (*http.Response, error) {
	n.mu.Lock()
	n.contacted = append(n.contacted, req.URL.Host)
	n.unfinished++
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		n.unfinished--
		n.mu.Unlock()
	}()
	return n.hosts[req.URL.Host](req)
}

func response(status int, location string) *http.Response {
	resp := &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody}
	if location != "" {
		resp.Header.Set("Location", location)
	}
	return resp
}

func answer(status int) behaviour {
	return func(*http.Request) (*http.Response, error) { return response(status, ""), nil }
}

// hang never answers, so the request ends when its time is up.
func hang(req *http.Request) (*http.Response, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func refuse(*http.Request) (*http.Response, error) {
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
}

func answerAfter(delay time.Duration) behaviour { return redirect(0, delay) }

// redirect answers with count redirects and then 200. Each answer takes delay.
func redirect(count int, delay time.Duration) behaviour {
	return func(req *http.Request) (*http.Response, error) {
		select {
		case <-time.After(delay):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		if count == 0 {
			return response(200, ""), nil
		}
		count--
		return response(302, "/next"), nil
	}
}

var testReferences = []string{"http://google.test/", "http://cloudflare.test/", "http://apple.test/"}

func newFakeNetwork(site, google, cloudflare, apple behaviour) *fakeNetwork {
	return &fakeNetwork{hosts: map[string]behaviour{
		"site.test":       site,
		"google.test":     google,
		"cloudflare.test": cloudflare,
		"apple.test":      apple,
	}}
}

// The letters are those of the cases that the owner listed for issue #6.
func TestCheck(t *testing.T) {
	const (
		success = sitestate.Success
		failure = sitestate.Failure
		unknown = sitestate.Unknown
	)
	tests := []struct {
		name                      string
		site                      behaviour
		google, cloudflare, apple behaviour
		want                      sitestate.Outcome
		wantCause                 string
		wantTime                  time.Duration // how long the whole check takes
		wantReferences            int           // how many are contacted: all or none
	}{
		{"A: refused, no reference answers", refuse, refuse, refuse, refuse, unknown, "connect", 0, 3},
		{"B: no answer, Google answers", refuse, answer(204), hang, hang, failure, "connect", 0, 3},
		{"C: no answer, only Apple answers", refuse, refuse, refuse, answer(200), failure, "connect", 0, 3},
		{"D: 200", answer(200), hang, hang, hang, success, "", 0, 0},
		{"E: 500, no reference answers", answer(500), hang, hang, hang, failure, "500", 0, 0},
		{"F: too slow, no reference answers", hang, hang, hang, hang, unknown, "timeout", 13 * time.Second, 3},
		{"G: 10 redirects", redirect(10, 0), hang, hang, hang, success, "", 0, 0},
		{"H: 11 redirects", redirect(11, 0), hang, hang, hang, failure, "redirect", 0, 0},
		{"J: no answer, Google answers 500", refuse, answer(500), hang, hang, failure, "connect", 0, 3},
		{"K: every answer in time, but not together", redirect(2, 4*time.Second), answer(204), hang, hang, failure, "timeout", 10 * time.Second, 3},
		{"N: Google hangs, Cloudflare answers", refuse, hang, answer(200), hang, failure, "connect", 0, 3},
		{"only a slow reference answers", refuse, refuse, answerAfter(2 * time.Second), hang, failure, "connect", 2 * time.Second, 3},
		{"every reference is too slow", refuse, answerAfter(4 * time.Second), hang, hang, unknown, "connect", 3 * time.Second, 3},
		{"404", answer(404), hang, hang, hang, failure, "404", 0, 0},
		{"redirect without a target", answer(302), hang, hang, hang, failure, "302", 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Inside synctest the clock is fake: it jumps ahead when everybody
			// is waiting, so 10 seconds take no time.
			synctest.Test(t, func(t *testing.T) {
				network := newFakeNetwork(tt.site, tt.google, tt.cloudflare, tt.apple)
				start := time.Now()

				got, err := New(network, testReferences).Check(t.Context(), "http://site.test/")
				if err != nil {
					t.Fatalf("Check() error = %v", err)
				}
				if got.Outcome != tt.want || got.Cause() != tt.wantCause {
					t.Errorf("Check() = %s with cause %q, want %s with cause %q", got.Outcome, got.Cause(), tt.want, tt.wantCause)
				}
				if !got.CheckedAt.Equal(start) {
					t.Errorf("CheckedAt = %v, want the start %v", got.CheckedAt, start)
				}
				if took := time.Since(start); took != tt.wantTime {
					t.Errorf("Check() took %v, want %v", took, tt.wantTime)
				}
				synctest.Wait() // until the stopped requests have ended too
				if network.unfinished != 0 {
					t.Errorf("%d requests still run after Check()", network.unfinished)
				}
				references := slices.DeleteFunc(network.contacted, func(host string) bool { return host == "site.test" })
				if len(references) != tt.wantReferences {
					t.Errorf("contacted the references %v, want %d of them", references, tt.wantReferences)
				}
			})
		})
	}
}

// Case L: when the worker stops, there is no result.
func TestCheckStopped(t *testing.T) {
	tests := []struct {
		name  string
		site  behaviour
		after time.Duration
	}{
		{"L: while waiting for the site", hang, time.Second},
		{"while waiting for a reference site", refuse, time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(tt.after, cancel)
				start := time.Now()

				network := newFakeNetwork(tt.site, hang, hang, hang)
				got, err := New(network, testReferences).Check(ctx, "http://site.test/")
				if !errors.Is(err, context.Canceled) {
					t.Errorf("Check() = %+v, %v, want context.Canceled", got, err)
				}
				if took := time.Since(start); took != tt.after {
					t.Errorf("Check() took %v to stop, want %v", took, tt.after)
				}
			})
		})
	}
}

// Cases I and M need the errors of real connections, so they use the real
// transport and servers on this machine.
func TestCheckErrorKinds(t *testing.T) {
	ok := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	plain := httptest.NewServer(ok)
	defer plain.Close()
	badCertificate := httptest.NewTLSServer(ok) // nobody trusts its certificate
	defer badCertificate.Close()
	toInternal := httptest.NewServer(http.RedirectHandler("http://10.0.0.5/", http.StatusFound))
	defer toInternal.Close()
	closed := httptest.NewServer(ok)
	closed.Close()
	hangsUp := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler) // closes the connection without an answer
	}))
	defer hangsUp.Close()

	var allowed []netip.AddrPort
	for _, server := range []*httptest.Server{plain, badCertificate, toInternal, closed, hangsUp} {
		allowed = append(allowed, netip.MustParseAddrPort(server.Listener.Addr().String()))
	}
	transport := ssrf.New(allowed).Transport()

	tests := []struct {
		name string
		url  string
		want ErrorKind
	}{
		{"I: redirect to an internal address", toInternal.URL, Blocked},
		{"M: wrong certificate", badCertificate.URL, TLS},
		{"M: no TLS at all", strings.Replace(plain.URL, "http:", "https:", 1), TLS},
		{"M: nobody listens", closed.URL, Connect},
		{"connection closed without an answer", hangsUp.URL, OtherError},
		{"not a URL", "http://%zz/", OtherError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := New(transport, []string{plain.URL}).Check(t.Context(), tt.url)
			if err != nil {
				t.Fatalf("Check() error = %v", err)
			}
			if got.Outcome != sitestate.Failure || got.ErrorKind != tt.want {
				t.Errorf("Check() = %s, %q, want failure, %q", got.Outcome, got.ErrorKind, tt.want)
			}
		})
	}

	t.Run("I: blocked is a failure although no reference answers", func(t *testing.T) {
		got, err := New(transport, []string{closed.URL}).Check(t.Context(), toInternal.URL)
		if err != nil || got.Outcome != sitestate.Failure {
			t.Errorf("Check() = %+v, %v, want failure", got, err)
		}
	})
}

// Case M for DNS. The error is made by hand, because a real lookup would use
// the real network.
func TestCheckDNSError(t *testing.T) {
	noSuchHost := func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("look up: %w", &net.DNSError{Err: "no such host", IsNotFound: true})
	}
	network := newFakeNetwork(noSuchHost, answer(204), hang, hang)
	got, err := New(network, testReferences).Check(t.Context(), "http://site.test/")
	if err != nil || got.Outcome != sitestate.Failure || got.ErrorKind != DNS {
		t.Errorf("Check() = %+v, %v, want failure, dns", got, err)
	}
}

func TestCheckRequest(t *testing.T) {
	site := func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.UserAgent() != "uptime-monitor" {
			t.Errorf("got %s from %q, want GET from uptime-monitor", req.Method, req.UserAgent())
		}
		return response(200, ""), nil
	}
	network := newFakeNetwork(site, hang, hang, hang)
	if _, err := New(network, testReferences).Check(t.Context(), "http://site.test/"); err != nil {
		t.Fatal(err)
	}
}

func TestParseReferences(t *testing.T) {
	tests := []struct {
		setting string
		want    []string // nil means an error
	}{
		{"", defaultReferences},
		{"  ", defaultReferences},
		{"http://127.0.0.5:8080/", []string{"http://127.0.0.5:8080/"}},
		{"http://a.test/, https://b.test/", []string{"http://a.test/", "https://b.test/"}},
		{"a.test", nil},
		{"ftp://a.test/", nil},
		{"https://", nil},
		{"http://a.test/,", nil},
	}
	for _, tt := range tests {
		t.Run(tt.setting, func(t *testing.T) {
			got, err := ParseReferences(tt.setting)
			if (err != nil) != (tt.want == nil) || !slices.Equal(got, tt.want) {
				t.Errorf("ParseReferences(%q) = %v, %v, want %v", tt.setting, got, err, tt.want)
			}
		})
	}
}
