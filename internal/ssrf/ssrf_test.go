package ssrf

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"testing"
)

const publicIP = "93.184.216.34"

// fakeNet stands in for DNS and for the network. Whatever address the guard
// connects to, the connection goes to one local test server.
type fakeNet struct {
	// answers maps a host to what DNS says, one item per lookup. The last
	// item is repeated.
	answers map[string][][]string
	server  *httptest.Server
	refuse  map[string]bool // addresses that do not accept connections

	lookups map[string]int
	dialed  []string
}

func (f *fakeNet) lookup(_ context.Context, host string) ([]netip.Addr, error) {
	// Like the real resolver, do not ask DNS about an IP address.
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	answers := f.answers[host]
	if len(answers) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	n := min(f.lookups[host], len(answers)-1)
	f.lookups[host]++
	var ips []netip.Addr
	for _, ip := range answers[n] {
		ips = append(ips, netip.MustParseAddr(ip))
	}
	return ips, nil
}

func (f *fakeNet) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	f.dialed = append(f.dialed, addr)
	if f.refuse[addr] {
		return nil, errors.New("connection refused")
	}
	return new(net.Dialer).DialContext(ctx, network, f.server.Listener.Addr().String())
}

// newFake returns a guard on a fake network whose server uses handler.
func newFake(t *testing.T, allowed string, answers map[string][][]string, handler http.HandlerFunc) (*Guard, *fakeNet) {
	t.Helper()
	addrs, err := ParseAllowed(allowed)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	fake := &fakeNet{answers: answers, server: server, lookups: map[string]int{}}
	guard := New(addrs)
	guard.lookup, guard.dial = fake.lookup, fake.dial
	return guard, fake
}

func ok(http.ResponseWriter, *http.Request) {}

func get(guard *Guard, rawURL string) error {
	resp, err := (&http.Client{Transport: guard.Transport()}).Get(rawURL)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// TestURL runs each case twice: as a new site and as a real request.
// The numbers are those of the list the owner agreed on.
func TestURL(t *testing.T) {
	answers := map[string][][]string{
		"public.test":   {{publicIP}},
		"internal.test": {{"10.0.0.5"}},
		"mixed.test":    {{publicIP, "10.0.0.5"}},
	}
	tests := []struct {
		name    string
		allowed string
		url     string
		dialed  string // empty when the URL must be blocked
	}{
		{"1 internal IP", "", "http://10.0.0.5/", ""},
		{"2 public IP", "", "http://" + publicIP + "/", publicIP + ":80"},
		{"2 domain with a public IP", "", "http://public.test/", publicIP + ":80"},
		{"3 domain with an internal IP", "", "http://internal.test/", ""},
		{"4 domain with a public and an internal IP", "", "http://mixed.test/", ""},
		{"6 allowed address", "127.0.0.5:8080", "http://127.0.0.5:8080/", "127.0.0.5:8080"},
		{"6 second allowed address", "127.0.0.5:8080, 127.0.0.6:81", "http://127.0.0.6:81/", "127.0.0.6:81"},
		{"7 allowed IP, other port", "127.0.0.5:8080", "http://127.0.0.5/", ""},
		{"9 other scheme", "", "ftp://" + publicIP + "/", ""},
		{"IPv6 loopback", "", "http://[::1]/", ""},
		{"IPv4 loopback written as IPv6", "", "http://[::ffff:127.0.0.1]/", ""},
		{"nothing allowed", "", "http://127.0.0.5:8080/", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			guard, fake := newFake(t, test.allowed, answers, ok)
			u, err := url.Parse(test.url)
			if err != nil {
				t.Fatal(err)
			}

			checkErr := guard.CheckURL(t.Context(), u)
			if len(fake.dialed) != 0 {
				t.Errorf("CheckURL connected to %v", fake.dialed)
			}
			getErr := get(guard, test.url)

			if test.dialed == "" {
				if !errors.Is(checkErr, ErrBlocked) {
					t.Errorf("CheckURL: got %v, want ErrBlocked", checkErr)
				}
				if !errors.Is(getErr, ErrBlocked) {
					t.Errorf("get: got %v, want ErrBlocked", getErr)
				}
				if len(fake.dialed) != 0 {
					t.Errorf("connected to %v", fake.dialed)
				}
				return
			}
			if checkErr != nil || getErr != nil {
				t.Errorf("CheckURL: %v, get: %v", checkErr, getErr)
			}
			if !slices.Equal(fake.dialed, []string{test.dialed}) {
				t.Errorf("connected to %v, want %s", fake.dialed, test.dialed)
			}
		})
	}
}

func TestRedirect(t *testing.T) {
	for name, target := range map[string]string{
		"5 to an internal IP": "http://10.0.0.5/",
		"to another scheme":   "ftp://" + publicIP + "/",
	} {
		t.Run(name, func(t *testing.T) {
			guard, fake := newFake(t, "", nil, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target, http.StatusFound)
			})
			if err := get(guard, "http://"+publicIP+"/"); !errors.Is(err, ErrBlocked) {
				t.Errorf("got %v, want ErrBlocked", err)
			}
			if !slices.Equal(fake.dialed, []string{publicIP + ":80"}) {
				t.Errorf("connected to %v, want only the public address", fake.dialed)
			}
		})
	}
}

// Case 8: DNS gives another answer after the check.
func TestDNSChange(t *testing.T) {
	guard, fake := newFake(t, "", map[string][][]string{
		"rebind.test": {{publicIP}, {"10.0.0.5"}},
	}, ok)
	client := &http.Client{Transport: guard.Transport()}

	resp, err := client.Get("http://rebind.test/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// The same client must look the name up again, not reuse the connection.
	if _, err := client.Get("http://rebind.test/"); !errors.Is(err, ErrBlocked) {
		t.Errorf("second request: got %v, want ErrBlocked", err)
	}
	if !slices.Equal(fake.dialed, []string{publicIP + ":80"}) {
		t.Errorf("connected to %v, want only the public address", fake.dialed)
	}
}

func TestNextAddress(t *testing.T) {
	guard, fake := newFake(t, "", map[string][][]string{
		"two.test": {{"93.184.216.35", publicIP}},
	}, ok)
	fake.refuse = map[string]bool{"93.184.216.35:80": true}
	if err := get(guard, "http://two.test/"); err != nil {
		t.Errorf("the second address works, but got %v", err)
	}
}

func TestLookupFailureIsNotBlocked(t *testing.T) {
	guard, _ := newFake(t, "", nil, ok)
	err := get(guard, "http://missing.test/")
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || errors.Is(err, ErrBlocked) {
		t.Errorf("got %v, want a DNS error that is not ErrBlocked", err)
	}
}

// The guard connects to an IP address, but the certificate must still be
// checked against the host name.
func TestCertificateName(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(ok)) // for example.com
	t.Cleanup(server.Close)
	guard, fake := newFake(t, "", map[string][][]string{
		"example.com": {{publicIP}},
		"other.test":  {{publicIP}},
	}, ok)
	fake.server = server

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	rt := guard.Transport().(*transport)
	rt.base.TLSClientConfig = &tls.Config{RootCAs: roots}
	client := &http.Client{Transport: rt}

	resp, err := client.Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	var nameErr x509.HostnameError
	if _, err := client.Get("https://other.test/"); !errors.As(err, &nameErr) {
		t.Errorf("got %v, want a host name error", err)
	}
}

func TestIsPublic(t *testing.T) {
	// The first and the last address of every range that is not public.
	special := []string{
		"0.0.0.0", "0.255.255.255",
		"10.0.0.0", "10.255.255.255",
		"100.64.0.0", "100.127.255.255",
		"127.0.0.0", "127.255.255.255",
		"169.254.0.0", "169.254.169.254", "169.254.255.255",
		"172.16.0.0", "172.31.255.255",
		"192.0.0.0", "192.0.0.255",
		"192.0.2.0", "192.0.2.255",
		"192.88.99.0", "192.88.99.255",
		"192.168.0.0", "192.168.255.255",
		"198.18.0.0", "198.19.255.255",
		"198.51.100.0", "198.51.100.255",
		"203.0.113.0", "203.0.113.255",
		"224.0.0.0", "239.255.255.255",
		"240.0.0.0", "255.255.255.255",
		"::", "::1", "::ffff:10.0.0.5",
		"64:ff9b::a00:5",         // NAT64 for 10.0.0.5
		"fd00:ec2::254",          // AWS metadata
		"fe80::1", "fe80::1%lo0", // link-local
		"ff02::1", // multicast
		"2001::", "2001:1ff:ffff:ffff:ffff:ffff:ffff:ffff",
		"2001:db8::", "2001:db8:ffff:ffff:ffff:ffff:ffff:ffff",
		"2002:a00:5::1", // 6to4 for 10.0.0.5
		"3fff::", "3fff:fff:ffff:ffff:ffff:ffff:ffff:ffff",
	}
	// Mostly the direct neighbours of those ranges, so that a range that is
	// too large is found too.
	public := []string{
		"1.0.0.0", "9.255.255.255", "11.0.0.0",
		"100.63.255.255", "100.128.0.0",
		"126.255.255.255", "128.0.0.0",
		"169.253.255.255", "169.255.0.0",
		"172.15.255.255", "172.32.0.0",
		"191.255.255.255", "192.0.1.0", "192.0.3.0",
		"192.88.98.255", "192.88.100.0",
		"192.167.255.255", "192.169.0.0",
		"198.17.255.255", "198.20.0.0",
		"198.51.99.255", "198.51.101.0",
		"203.0.112.255", "203.0.114.0", "223.255.255.255",
		"::ffff:8.8.8.8",
		"2001:200::1", "2001:db7::1", "2001:db9::1", "2003::1",
		"2606:4700:4700::1111", "3ffe:ffff::1", "3fff:1000::1",
	}
	for _, ip := range special {
		if isPublic(netip.MustParseAddr(ip)) {
			t.Errorf("%s: got public, want not public", ip)
		}
	}
	for _, ip := range public {
		if !isPublic(netip.MustParseAddr(ip)) {
			t.Errorf("%s: got not public, want public", ip)
		}
	}
}

func TestParseAllowed(t *testing.T) {
	for _, setting := range []string{"", " "} {
		if got, err := ParseAllowed(setting); err != nil || len(got) != 0 {
			t.Errorf("%q: got %v, %v, want nothing", setting, got, err)
		}
	}
	for _, setting := range []string{
		"127.0.0.5",         // no port
		"127.0.0.5/32",      // a range
		"localhost:8080",    // a name
		"127.0.0.5:0",       // no real port
		"127.0.0.5:8080,",   // an empty entry
		"127.0.0.5:8080,xx", // only one of the two is right
	} {
		if got, err := ParseAllowed(setting); err == nil {
			t.Errorf("%q: got %v, want an error", setting, got)
		}
	}
}
