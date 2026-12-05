package store

import (
	"net"
	"net/url"
	"strings"
)

// trackingParams are query parameters that only track where a click came
// from; two links that differ only in these show the same page.
var trackingParams = map[string]bool{
	"fbclid": true, "gclid": true, "dclid": true, "gbraid": true, "wbraid": true, "msclkid": true,
	"yclid": true, "igshid": true, "mc_cid": true, "mc_eid": true, "_hsenc": true, "_hsmi": true,
	"mkt_tok": true, "ref_src": true, "ref_url": true,
}

// CanonicalURL returns the form of an http(s) link used to find the same
// story from several sources, or "" for anything else. It is conservative:
// only differences that never change the page are removed (scheme, case and
// "www." of the host, default port, a trailing slash, a fragment that isn't
// a route ("#/…", "#!…"), tracking parameters); the other parameters are kept,
// sorted.
func CanonicalURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	host = strings.TrimPrefix(host, "www.")
	if p := u.Port(); p != "" && p != "80" && p != "443" {
		host = net.JoinHostPort(host, p)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]" // IPv6 literal
	}
	s := host + strings.TrimRight(u.EscapedPath(), "/")
	// A query Go can't parse (e.g. with ";") is kept as it is.
	if q, err := url.ParseQuery(u.RawQuery); err != nil {
		s += "?" + u.RawQuery
	} else {
		for k := range q {
			if lk := strings.ToLower(k); trackingParams[lk] || strings.HasPrefix(lk, "utm_") {
				q.Del(k)
			}
		}
		if len(q) > 0 {
			s += "?" + q.Encode()
		}
	}
	if f := u.EscapedFragment(); strings.HasPrefix(f, "/") || strings.HasPrefix(f, "!") {
		s += "#" + f
	}
	return s
}
