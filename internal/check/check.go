// Package check runs one check of one site: it sends a request and says
// whether the site works. The rules are in docs/adr/0003-down-detection.md.
package check

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/San-Zero/uptime-monitor/internal/sitestate"
	"github.com/San-Zero/uptime-monitor/internal/ssrf"
)

const (
	// siteTimeout is for the whole check of the site: the DNS lookup, the
	// connection and every redirect together.
	siteTimeout = 10 * time.Second
	// referenceTimeout is for the reference sites, which are asked together.
	referenceTimeout = 3 * time.Second
	maxRedirects     = 10

	userAgent = "uptime-monitor"
)

// ErrorKind says why a check got no final response from the site.
type ErrorKind string

const (
	NoError    ErrorKind = ""         // the zero value: there was a final response
	Timeout    ErrorKind = "timeout"  // the check took longer than siteTimeout
	DNS        ErrorKind = "dns"      // the domain could not be looked up
	Connect    ErrorKind = "connect"  // none of the addresses could be reached
	TLS        ErrorKind = "tls"      // for example a wrong certificate
	Blocked    ErrorKind = "blocked"  // stopped by the SSRF check
	Redirect   ErrorKind = "redirect" // more than maxRedirects redirects
	OtherError ErrorKind = "other"
)

var errTooManyRedirects = errors.New("too many redirects")

// Result is the result of one check.
type Result struct {
	Outcome   sitestate.Outcome
	CheckedAt time.Time // when the check started
	// StatusCode is that of the final response, after the redirects. It is
	// zero when ErrorKind is set.
	StatusCode int
	ErrorKind  ErrorKind
}

// Cause says why the check failed, for example "404" or "timeout". It is empty
// after a success.
func (r Result) Cause() string {
	if r.Outcome == sitestate.Success {
		return ""
	}
	if r.ErrorKind != NoError {
		return string(r.ErrorKind)
	}
	return strconv.Itoa(r.StatusCode)
}

// Checker runs checks. Several goroutines may use it at the same time.
type Checker struct {
	site       *http.Client
	reference  *http.Client
	references []string
}

// New returns a Checker that sends its requests through transport, which must
// be the one of ssrf.Guard outside the tests. The references are the URLs that
// show whether our own network works. They come from ParseReferences.
func New(transport http.RoundTripper, references []string) *Checker {
	return &Checker{
		site: &http.Client{
			Transport: transport,
			CheckRedirect: func(_ *http.Request, via []*http.Request) error {
				// via holds the requests already sent: the first one and one
				// for each redirect followed so far.
				if len(via) > maxRedirects {
					return errTooManyRedirects
				}
				return nil
			},
		},
		reference: &http.Client{
			Transport: transport,
			// A redirect is an answer too, so there is no need to follow it.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		references: references,
	}
}

// Check checks the site at url once. It returns an error only when ctx ends
// before there is a result, for example because the worker stops. That says
// nothing about the site: do not store a result, and run the check again.
func (c *Checker) Check(ctx context.Context, url string) (Result, error) {
	result := Result{CheckedAt: time.Now()}

	result.StatusCode, result.ErrorKind = c.getSite(ctx, url)
	switch result.ErrorKind {
	case NoError:
		result.Outcome = sitestate.Failure
		if result.StatusCode >= 200 && result.StatusCode <= 299 {
			result.Outcome = sitestate.Success
		}
		return result, nil
	case Blocked, Redirect:
		// Our own network is not the reason, so there is no need to test it.
		result.Outcome = sitestate.Failure
		return result, nil
	}

	// No answer: either the site is broken or our own network is.
	online := c.online(ctx)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	result.Outcome = sitestate.Unknown
	if online {
		result.Outcome = sitestate.Failure
	}
	return result, nil
}

// getSite returns the status code of the final response, or why there is none.
func (c *Checker) getSite(ctx context.Context, url string) (int, ErrorKind) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, siteTimeout)
	defer cancel()

	// The errors of a failed TLS handshake have no type in common, so ask the
	// transport to report it. It may do so from another goroutine.
	var tlsFailed atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err != nil {
				tlsFailed.Store(true)
			}
		},
	})

	statusCode, err := get(ctx, c.site, url)
	if err == nil {
		return statusCode, NoError
	}

	var dnsErr *net.DNSError
	var opErr *net.OpError
	switch {
	case errors.Is(err, ssrf.ErrBlocked):
		return 0, Blocked
	case errors.Is(err, errTooManyRedirects):
		return 0, Redirect
	// Before the next ones: running out of time can look like any of them.
	case time.Since(start) >= siteTimeout:
		return 0, Timeout
	case errors.As(err, &dnsErr):
		return 0, DNS
	case tlsFailed.Load():
		return 0, TLS
	case errors.As(err, &opErr) && opErr.Op == "dial":
		return 0, Connect
	default:
		return 0, OtherError
	}
}

// online reports whether our own network works: whether at least one reference
// site answers. Any answer counts, also an error such as 500.
func (c *Checker) online(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, referenceTimeout)
	defer cancel() // after the first answer, this stops the other requests

	// The channel has room for every answer. Without it, the requests that
	// finish after the return would wait forever for somebody to read theirs.
	answered := make(chan bool, len(c.references))
	for _, url := range c.references {
		go func() {
			_, err := get(ctx, c.reference, url)
			answered <- err == nil
		}()
	}
	for range c.references {
		if <-answered {
			return true
		}
	}
	return false
}

// get sends one GET request and returns the status code. It does not read the
// body.
func get(ctx context.Context, client *http.Client, url string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}
