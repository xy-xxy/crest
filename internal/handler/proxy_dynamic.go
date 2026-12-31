package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"crest/internal/vars"
)

// dynamicProxy is the handler of a proxy_pass with variables. It works out the
// target of each request before ReverseProxy sees it, because a Director cannot
// refuse a request.
type dynamicProxy struct {
	url *dynamicURL
	rp  *httputil.ReverseProxy
}

func (p *dynamicProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t, err := p.url.resolve(r)
	if err != nil {
		p.rp.ErrorHandler(w, r, fmt.Errorf("proxy_pass %s: %w", p.url.raw, err))
		return
	}
	p.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, t)))
}

type targetKey struct{}

// proxyTarget is where one request goes.
type proxyTarget struct {
	scheme, host string // host may include a port
	pool         string // the upstream host names, "" when it is an address
	// path is decoded; rawPath is its original encoding, or "" for the default one
	path, rawPath, query string
	forceQuery           bool            // send a "?" even if query is empty
	redirect             RedirectRewrite // the implicit proxy_redirect; From "" = none
}

// String returns the URL that is requested, with each part in its encoded form. Two
// targets have the same one only if the backend gets the same request line.
func (t *proxyTarget) String() string {
	return (&url.URL{
		Scheme: t.scheme, Host: t.host, Path: t.path, RawPath: t.rawPath,
		RawQuery: t.query, ForceQuery: t.forceQuery,
	}).String()
}

// targetOf returns the target dynamicProxy has stored in r.
func targetOf(r *http.Request) *proxyTarget {
	t, _ := r.Context().Value(targetKey{}).(*proxyTarget)
	return t
}

// dynamicURL is a proxy_pass URL with variables. It is taken apart before they
// are expanded, and each part is expanded and checked on its own. Were the whole
// URL expanded first and parsed then, a client could send a capture such as
// "evil.com#" or "evil.com/" in front of a fixed ".example.com", and so choose
// the host crest connects to.
type dynamicURL struct {
	raw       string
	scheme    *vars.Template
	authority []vars.Segment
	uri       []vars.Segment // from the first "/" or "?" written in the URL
	opts      *ProxyOptions
	pools     map[string]bool // names of the upstreams
	// Behind the last fixed text of authority, called suffix, there are only
	// variables. That is where a URI can begin that is not written as such:
	// "https://node$1.example.com$2", "http://$backend$request_uri".
	tail   int
	suffix string
	// inPort says that suffix is a part of the port, or the ":" before it. fixedPort
	// says that this port is complete: see mayFollow.
	inPort, fixedPort bool
	// uriPath is the path of a URI without variables, which then replaces the
	// location prefix as in a proxy_pass without any. "" otherwise.
	uriPath string
	// base is the fixed directory the URI begins with. A ".." must not leave it.
	base string
}

func newDynamicURL(raw string, opts *ProxyOptions, pools map[string]bool) (*dynamicURL, error) {
	scheme, authority, uri, ok := vars.SplitURL(raw)
	if !ok {
		return nil, fmt.Errorf("invalid proxy_pass URL %q", raw)
	}
	d := &dynamicURL{
		raw: raw, scheme: vars.Parse(scheme), opts: opts, pools: pools,
		authority: vars.Parse(authority).Segments(), uri: vars.Parse(uri).Segments(),
	}
	fixed := "" // all fixed text of the authority
	for i, s := range d.authority {
		if s.Var == "" {
			d.tail, d.suffix = i+1, s.Lit
			fixed += s.Lit
		}
	}
	// the colons of an IPv6 address are not in front of a port
	fixed = fixed[strings.LastIndexByte(fixed, ']')+1:]
	d.inPort = strings.Contains(fixed, ":") && !strings.Contains(fixed, "[")
	d.fixedPort = d.inPort && d.tail > 1 && !strings.HasSuffix(d.suffix, ":")
	for i, s := range d.uri {
		if s.Var != "" {
			continue
		}
		lit, _, hasQuery := strings.Cut(s.Lit, "?")
		p, err := url.PathUnescape(lit)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy_pass URL %q: %v", raw, err)
		}
		if i == 0 {
			d.base = p[:strings.LastIndexByte(p, '/')+1]
			if hasParentSegment(d.base) {
				d.base = ""
			}
			if len(d.uri) == 1 {
				d.uriPath = p
			}
		}
		if hasQuery {
			break
		}
	}
	return d, nil
}

// resolve expands the URL for r. An error means that the request must not be sent
// anywhere.
func (d *dynamicURL) resolve(r *http.Request) (*proxyTarget, error) {
	t := &proxyTarget{scheme: strings.ToLower(d.scheme.Expand(vars.Request(r)))}
	if t.scheme != "http" && t.scheme != "https" {
		return nil, fmt.Errorf("invalid upstream scheme %q", t.scheme)
	}
	host, rest, err := d.expandHost(r)
	if err != nil {
		return nil, err
	}
	hasPort, err := checkAuthority(t.scheme, host)
	if err != nil {
		return nil, err
	}
	t.host = host
	if !hasPort && d.pools[host] {
		t.pool = host
	}
	prefix := d.opts.Prefix
	if !strings.HasPrefix(prefix, "/") {
		prefix = "" // a @named location
	}
	origin := t.scheme + "://" + host
	uri := append(rest[:len(rest):len(rest)], d.uri...)
	switch {
	case len(uri) == 0:
		// no URI: the client's own is passed on, in its original encoding
		t.path, t.rawPath = d.opts.upstreamPath(r.URL.Path, ""), r.URL.RawPath
		t.query, t.forceQuery = r.URL.RawQuery, r.URL.ForceQuery
		if prefix != "" {
			t.redirect = RedirectRewrite{From: origin + "/", To: "/"}
		}
		return t, nil
	case len(rest) == 0 && d.uriPath != "" && prefix != "":
		t.path, t.query = d.opts.upstreamPath(r.URL.Path, d.uriPath), r.URL.RawQuery
		if _, q, ok := strings.Cut(d.uri[0].Lit, "?"); ok {
			t.query = expandQuery(r, []vars.Segment{{Lit: q}})
		}
		t.redirect = RedirectRewrite{From: origin + d.uriPath, To: prefix}
		return t, nil
	}
	base := d.base
	if len(rest) > 0 {
		base = ""
	}
	return t, d.expandURI(r, uri, base, t)
}

// expandHost expands the authority. rest holds the segments at its end that
// belong to the URI instead.
func (d *dynamicURL) expandHost(r *http.Request) (host string, rest []vars.Segment, err error) {
	var b strings.Builder
	fixed := 0 // length of b up to the end of suffix
	for i, s := range d.authority {
		if s.Var == "" {
			b.WriteString(s.Lit)
			fixed = b.Len()
			continue
		}
		v := vars.Value(r, s.Var)
		if i >= d.tail && (strings.HasPrefix(v, "/") || v == "?" && s.Var == "is_args") {
			rest = d.authority[i:]
			break
		}
		b.WriteString(v)
		if i >= d.tail && v != "" && !d.mayFollow(i) {
			return "", nil, fmt.Errorf("invalid upstream host %q: the port must not be continued by %q", b.String(), v)
		}
	}
	host = b.String()
	if !canExtend(d.suffix, host[fixed:]) {
		return "", nil, fmt.Errorf("invalid upstream host %q: %q must not be continued by %q", host, d.suffix, host[fixed:])
	}
	return host, rest, nil
}

// mayFollow reports whether the variable at index i of authority, which is behind
// suffix, may be a part of the host although it does not begin a URI. Only a port is
// decided here, the rest by canExtend. In "http://10.0.0.1:900$1$2", $1 completes the
// port, and nothing but a URI can come after it. In "http://node$1.example.com:80$2",
// the variable of the host has made the choice already: the port is what is written,
// and a client that makes $2 "80" must not get to port 8080.
func (d *dynamicURL) mayFollow(i int) bool {
	return !d.inPort || i == d.tail && !d.fixedPort
}

// canExtend reports whether the value of variables may follow the fixed text the
// host ends with. In "https://node$1.example.com$2", $2 is meant to be a path; a
// client that makes it ".evil.com", "munity" or "-evil" must not get to
// example.com.evil.com, example.community or example.com-evil. A name that ends in a
// top-level domain is therefore complete, whatever v is. In "http://10.0.0.1$1:80",
// "http://node$1" and "http://node.a$1", however, a variable may well complete a
// number or a name.
func canExtend(suffix, v string) bool {
	if v == "" || suffix == "" {
		return true
	}
	last, _ := utf8.DecodeLastRuneInString(suffix)
	if last != ']' && !unicode.IsLetter(last) && !unicode.IsMark(last) && !unicode.IsDigit(last) {
		return true // "10.0.0." or "127.0.0.1:" leave the rest to the variable
	}
	if last == ']' || strings.ContainsAny(v, ".:") {
		return false
	}
	dot := strings.LastIndexByte(suffix, '.')
	return dot < 0 || !isTopLevelDomain(suffix[dot+1:])
}

// isTopLevelDomain reports whether a label has the form of a top-level domain: two
// letters or more, of any script, or their "xn--" form. A port behind it makes it none.
func isTopLevelDomain(label string) bool {
	if len(label) > 4 && strings.EqualFold(label[:4], "xn--") {
		return !strings.Contains(label, ":")
	}
	for _, c := range label {
		if !unicode.IsLetter(c) && !unicode.IsMark(c) {
			return false
		}
	}
	return utf8.RuneCountInString(label) >= 2
}

// checkAuthority validates "host" or "host:port" after expansion and reports
// whether it has a port. Only characters of host names and addresses are allowed,
// in particular none that end the authority of a URL.
func checkAuthority(scheme, authority string) (hasPort bool, err error) {
	bad := func(why string) (bool, error) {
		return false, fmt.Errorf("invalid upstream host %q: %s", authority, why)
	}
	host, port := authority, ""
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return bad("missing ]")
		}
		ip, err := netip.ParseAddr(authority[1:end])
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return bad("not an IPv6 address")
		}
		host, port = authority[:end+1], authority[end+1:]
		if port != "" && port[0] != ':' {
			return bad("text after ]")
		}
		hasPort, port = port != "", strings.TrimPrefix(port, ":")
	} else {
		host, port, hasPort = strings.Cut(authority, ":")
		if host == "" {
			return bad("empty name")
		}
		if host[0] == '.' || strings.Contains(host, "..") {
			return bad("empty label")
		}
		for _, c := range host {
			if !isHostRune(c) {
				return bad(fmt.Sprintf("character %q", c))
			}
		}
	}
	if hasPort {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return bad("port")
		}
	}
	u, err := url.Parse(scheme + "://" + authority)
	if err != nil {
		return false, err
	}
	if u.User != nil || u.Host != authority || u.Hostname() == "" {
		return bad("not a host")
	}
	return hasPort, nil
}

// isHostRune allows letters of other scripts for internationalized names, but no
// symbols: normalizing a name turns some of them into "." or "/".
func isHostRune(c rune) bool {
	switch {
	case c < utf8.RuneSelf:
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == '_'
	case c == utf8.RuneError:
		return false
	}
	return unicode.IsLetter(c) || unicode.IsMark(c) || unicode.IsDigit(c)
}

// expandURI sets the path and query of t from uri. Only a "?" written in the URL,
// $is_args or the one within $request_uri starts the query. In any other value it
// is part of the path and gets encoded: "/a%3Fb" arrives in $2 as "/a?b" and must
// be sent as "/a%3Fb" again. Without any reference to the request's arguments, they
// are passed on. base is the directory the path must stay in.
func (d *dynamicURL) expandURI(r *http.Request, uri []vars.Segment, base string, t *proxyTarget) error {
	var p, raw strings.Builder
	encoded := false // raw may differ from the default encoding of p
	addEncoded := func(s string) {
		dec, err := url.PathUnescape(s)
		if err != nil {
			dec = s
		}
		encoded = encoded || s != dec
		p.WriteString(dec)
		raw.WriteString(s)
	}
	addText := func(s string) {
		p.WriteString(s)
		raw.WriteString((&url.URL{Path: s}).EscapedPath())
	}
	t.query = r.URL.RawQuery
segments:
	for i, s := range uri {
		next := uri[i+1:]
		if s.Var == "" {
			lit, q, ok := strings.Cut(s.Lit, "?")
			addEncoded(lit)
			if ok {
				t.query = expandQuery(r, []vars.Segment{{Lit: q}}) + expandQuery(r, next)
				break segments
			}
			continue
		}
		v := vars.Value(r, s.Var)
		switch s.Var {
		case "is_args":
			// empty if there are no arguments, and t.query is empty then too
			if v == "?" {
				t.query = expandQuery(r, next)
				break segments
			}
		case "args", "query_string":
			t.query = "" // they are in the path now
			addText(v)
		case "request_uri":
			before, q, ok := strings.Cut(v, "?")
			addEncoded(before)
			t.query = ""
			if ok {
				t.query = q + expandQuery(r, next)
				break segments
			}
		default:
			addText(v)
		}
	}
	t.path, t.rawPath = p.String(), raw.String()
	if !strings.HasPrefix(t.path, "/") {
		t.path, t.rawPath = "/"+t.path, "/"+t.rawPath
	}
	if hasParentSegment(t.path) {
		clean := cleanPath(t.path)
		if d.opts.NormalizePath != nil {
			clean = d.opts.NormalizePath(t.path)
		}
		if !strings.HasPrefix(clean, base) {
			return fmt.Errorf("path %q leaves %q", t.path, base)
		}
		t.path, encoded = clean, false
	}
	if !encoded {
		t.rawPath = ""
	}
	return nil
}

// cleanPath resolves dot segments, keeping a trailing slash.
func cleanPath(p string) string {
	clean := path.Clean("/" + strings.ReplaceAll(p, `\`, "/"))
	if clean != "/" && namesDirectory(p) {
		clean += "/"
	}
	return clean
}

// expandQuery expands the part of the URL behind "?". Decoded text is encoded
// again, so that a client cannot add a parameter with "%26admin=1". The rest is
// passed on, except for bytes that would break the request line.
func expandQuery(r *http.Request, segs []vars.Segment) string {
	var b strings.Builder
	for _, s := range segs {
		parts := []vars.Piece{{Text: s.Lit}}
		if s.Var != "" {
			parts = vars.Pieces(r, s.Var)
		}
		for _, p := range parts {
			b.WriteString(vars.EscapeQuery(p.QueryText(), "#"))
		}
	}
	return b.String()
}

// dynamicTransport sends a request to the upstream its target names, or directly
// to the address.
type dynamicTransport struct {
	direct http.RoundTripper
	pools  map[string]http.RoundTripper
}

func (t *dynamicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	to := targetOf(req)
	if to == nil {
		return nil, errors.New("request without a proxy target")
	}
	if rt := t.pools[to.pool]; rt != nil {
		return rt.RoundTrip(req)
	}
	return t.direct.RoundTrip(req)
}

func (t *dynamicTransport) CloseIdleConnections() {
	closeIdle(t.direct)
	for _, rt := range t.pools {
		closeIdle(rt)
	}
}

func closeIdle(rt http.RoundTripper) {
	if c, ok := rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}
