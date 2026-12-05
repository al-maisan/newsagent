package sources

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestCheckRedirect(t *testing.T) {
	req := func(u string) *http.Request {
		p, _ := url.Parse(u)
		return &http.Request{URL: p}
	}
	from := []*http.Request{req("https://feed.example/rss")}
	if err := CheckRedirect(req("https://cdn.example/rss"), from); err != nil {
		t.Errorf("https -> https: %v", err)
	}
	if err := CheckRedirect(req("http://cdn.example/rss"), from); err == nil {
		t.Error("https -> http must be refused")
	}
	if err := CheckRedirect(req("http://cdn.example/"), []*http.Request{req("http://feed.example/")}); err != nil {
		t.Errorf("http -> http must be allowed: %v", err)
	}
	many := make([]*http.Request, maxRedirects)
	for i := range many {
		many[i] = from[0]
	}
	if err := CheckRedirect(req("https://cdn.example/"), many); err == nil {
		t.Error("want error after too many redirects")
	}
}

func TestPublic(t *testing.T) {
	for ip, want := range map[string]bool{
		"93.184.216.34":          true,
		"10.0.0.5":               false,
		"192.168.1.1":            false,
		"169.254.169.254":        false, // link-local (cloud metadata)
		"127.0.0.1":              false,
		"::1":                    false,
		"fd7a:115c::1":           false, // Tailscale IPv6 (ULA)
		"100.101.102.103":        false, // CGNAT / Tailscale IPv4
		"100.63.255.255":         true,  // just below 100.64/10
		"100.128.0.1":            true,  // just above 100.64/10
		"0.0.0.0":                false,
		"224.0.0.1":              false,
		"240.0.0.1":              false, // reserved
		"255.255.255.255":        false, // broadcast
		"239.255.255.255":        false,
		"223.255.255.255":        true,
		"64:ff9b::a00:5":         false, // NAT64 of 10.0.0.5
		"64:ff9b::5db8:d822":     false, // NAT64, even of a public address
		"64:ff9b:1::1":           false, // local-use NAT64
		"64:ff9a::1":             true,
		"::ffff:10.0.0.5":        false, // IPv4-mapped IPv6
		"::ffff:127.0.0.1":       false,
		"::ffff:100.101.102.103": false,
		"::ffff:240.0.0.1":       false,
		"::ffff:93.184.216.34":   true,
		"2606:4700::1":           true,
	} {
		if got := public(net.ParseIP(ip)); got != want {
			t.Errorf("public(%s) = %v, want %v", ip, got, want)
		}
	}
}

// loopbackServer serves body on 127.0.0.1 and returns its port.
func loopbackServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, string) {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	return srv, port
}

func TestTransportChecksDialedAddress(t *testing.T) {
	_, port := loopbackServer(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("INTERNAL")) })
	feed, _ := loopbackServer(t, func(w http.ResponseWriter, r *http.Request) {
		// "localhost" is not on the allow list; it resolves to loopback only
		// at connect time, like a rebinding DNS answer would.
		http.Redirect(w, r, "http://localhost:"+port+"/latest", http.StatusFound)
	})
	c := &http.Client{Transport: Transport([]string{"127.0.0.1"}), CheckRedirect: CheckRedirect}
	if _, err := get(context.Background(), c, feed.URL, nil); err == nil || !strings.Contains(err.Error(), "non-public address") {
		t.Fatalf("redirect to a host resolving to loopback: want refused, got %v", err)
	}
	// The allowed (configured) host itself still works, also when it is private.
	if body, err := get(context.Background(), c, "http://127.0.0.1:"+port+"/", nil); err != nil || string(body) != "INTERNAL" {
		t.Fatalf("allowed private host: %q %v", body, err)
	}
	// A host that is not allowed is refused even without a redirect.
	c = &http.Client{Transport: Transport(nil)}
	if _, err := get(context.Background(), c, "http://127.0.0.1:"+port+"/", nil); err == nil || !strings.Contains(err.Error(), "non-public address") {
		t.Fatalf("not-allowed private host: want refused, got %v", err)
	}
}

// A private host is reachable only through the client of the feed it was
// configured for: a redirect from another feed to it is refused.
func TestPrivateHostOnlyForItsFeed(t *testing.T) {
	_, port := loopbackServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/rss", http.StatusFound) // within the private host
			return
		}
		w.Write([]byte("PRIVATE"))
	})
	private := "http://localhost:" + port // a feed marked private
	if body, err := get(context.Background(), NewClient("localhost"), private+"/old", nil); err != nil || string(body) != "PRIVATE" {
		t.Fatalf("private feed, redirect within its host: %q %v", body, err)
	}
	// Another feed (given by IP address, so its own host is allowed)
	// redirects to the private host.
	other, _ := loopbackServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, private+"/rss", http.StatusFound)
	})
	if _, err := get(context.Background(), NewClient("127.0.0.1"), other.URL, nil); err == nil || !strings.Contains(err.Error(), "non-public address") {
		t.Fatalf("redirect from another feed to a private host: want refused, got %v", err)
	}
	// The shared client (HN, X, Telegram, public feeds) can't reach it either.
	if _, err := get(context.Background(), NewClient(), private+"/rss", nil); err == nil || !strings.Contains(err.Error(), "non-public address") {
		t.Fatalf("shared client to a private host: want refused, got %v", err)
	}
}
