// Package ssrf keeps the checks away from internal addresses. Without it,
// somebody could enter a URL, or change where a domain points, and make the
// worker connect to machines that only the worker can reach.
package ssrf

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"
)

// ErrBlocked means that the rules do not allow the URL or its address. Test
// for it with errors.Is. Other errors, such as a failed DNS lookup, are not
// ErrBlocked.
var ErrBlocked = errors.New("blocked")

// connectTimeout is how long to wait for one address before trying the next.
const connectTimeout = 3 * time.Second

// Guard decides which addresses may be reached.
type Guard struct {
	allowed map[netip.AddrPort]bool

	// The tests replace these two, so that they never use the real network.
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	dial   func(ctx context.Context, network, addr string) (net.Conn, error)
}

// New returns a Guard that allows public addresses and those in allowed.
func New(allowed []netip.AddrPort) *Guard {
	g := &Guard{
		allowed: make(map[netip.AddrPort]bool),
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		dial: (&net.Dialer{Timeout: connectTimeout}).DialContext,
	}
	for _, addr := range allowed {
		g.allowed[netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())] = true
	}
	return g
}

// CheckURL looks up the host of u and returns ErrBlocked if u may not be
// checked. It is for a new site. It does not make a later connection safe,
// because the domain can change: use Transport for that.
func (g *Guard) CheckURL(ctx context.Context, u *url.URL) error {
	if err := checkScheme(u); err != nil {
		return err
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	_, err := g.resolve(ctx, u.Hostname(), port)
	return err
}

// Transport returns a RoundTripper for an http.Client. It applies the rules to
// every request, and so also to every redirect that the client follows.
func (g *Guard) Transport() http.RoundTripper {
	return &transport{base: &http.Transport{
		DialContext: g.dialContext,
		// Through a proxy we would only see the address of the proxy.
		Proxy: nil,
		// A reused connection would skip the lookup and the check.
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: 10 * time.Second,
	}}
}

type transport struct {
	base *http.Transport
}

// RoundTrip sends one request. http.Client calls it again for each redirect.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := checkScheme(req.URL); err != nil {
		if req.Body != nil {
			req.Body.Close() // a RoundTripper must always close the body
		}
		return nil, err
	}
	return t.base.RoundTrip(req)
}

func checkScheme(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%w: scheme %q is not http or https", ErrBlocked, u.Scheme)
	}
	return nil
}

// dialContext connects to addr, which is "host:port".
func (g *Guard) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	targets, err := g.resolve(ctx, host, port)
	if err != nil {
		return nil, err
	}

	var dialErrs []error
	for _, target := range targets {
		// Dial the address that was checked, not the host name: a second
		// lookup could give another answer.
		conn, err := g.dial(ctx, network, target.String())
		if err == nil {
			return conn, nil
		}
		dialErrs = append(dialErrs, err)
	}
	return nil, errors.Join(dialErrs...)
}

// resolve looks up host once and returns its addresses. If even one of them is
// not allowed, it returns ErrBlocked and no addresses.
func (g *Guard) resolve(ctx context.Context, host, port string) ([]netip.AddrPort, error) {
	portNumber, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("port %q: %w", port, err)
	}
	// An IP address as host comes back as it is, without a DNS query.
	ips, err := g.lookup(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("look up %q: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("look up %q: no addresses", host)
	}

	targets := make([]netip.AddrPort, 0, len(ips))
	for _, ip := range ips {
		target := netip.AddrPortFrom(ip.Unmap(), uint16(portNumber))
		if !isPublic(ip) && !g.allowed[target] {
			return nil, fmt.Errorf("%w: %q has the address %s, which is not public", ErrBlocked, host, target)
		}
		targets = append(targets, target)
	}
	return targets, nil
}
