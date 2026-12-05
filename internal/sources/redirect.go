package sources

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
)

const maxRedirects = 10

// CheckRedirect is an http.Client redirect policy: it refuses to downgrade
// https to http and stops after maxRedirects. Which addresses may be reached
// is enforced at connect time by Transport. Errors never include the URL
// (Telegram's holds the bot token).
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return errors.New("refusing redirect from https to " + req.URL.Scheme)
	}
	return nil
}

// NewClient returns an HTTP client that uses Transport(allow) and
// CheckRedirect. Give each feed with a private host its own client, so that
// no other source (or redirect from one) can reach that host.
func NewClient(allow ...string) *http.Client {
	return &http.Client{Timeout: 30 * time.Second, Transport: Transport(allow), CheckRedirect: CheckRedirect}
}

// Transport returns an HTTP transport that refuses to connect to loopback,
// private, CGNAT, NAT64, reserved, link-local, multicast or unspecified
// addresses, so a compromised feed can't point newsagent at internal
// services. The check runs on the address actually dialed, after DNS resolution, so DNS rebinding
// can't slip past it. Hosts in allow skip the check (and their DNS is
// trusted): pass only the private host or IP literal of the feed the
// transport is used for.
func Transport(allow []string) *http.Transport {
	ok := make(map[string]bool, len(allow))
	for _, h := range allow {
		ok[strings.ToLower(h)] = true
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		d := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		if !ok[strings.ToLower(host)] {
			d.Control = func(_, address string, _ syscall.RawConn) error {
				ip, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				if p := net.ParseIP(ip); p == nil || !public(p) {
					return fmt.Errorf("refusing to connect to %s: non-public address %s", host, ip)
				}
				return nil
			}
		}
		return d.DialContext(ctx, network, addr)
	}
	return t
}

// blocked are non-public ranges the net.IP methods don't cover. IPv4 ranges
// also match IPv4-mapped IPv6 (::ffff:a.b.c.d).
var blocked = func() []*net.IPNet {
	var nets []*net.IPNet
	for _, c := range []string{
		"100.64.0.0/10",  // shared address space (RFC 6598); Tailscale uses it for IPv4
		"240.0.0.0/4",    // reserved (RFC 1112), incl. broadcast
		"64:ff9b::/96",   // NAT64 (RFC 6052): embeds an IPv4 address, possibly a private one
		"64:ff9b:1::/48", // local-use NAT64 (RFC 8215)
	} {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		nets = append(nets, n)
	}
	return nets
}()

func public(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, n := range blocked {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}
