// Package vars evaluates nginx-style $variables against a request.
package vars

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"
)

type ctxKey int

const (
	resolverKey ctxKey = iota
	slotKey
)

// requestSlot holds per-request values that are only known while the request
// is being handled.
type requestSlot struct {
	upstream string // $upstream_addr
	peer     string // connection address, once SetRealIP replaced RemoteAddr
	server   string // $server_name
	user     string // the name auth_basic has checked
	loc      *Location
	split    splitOrigin
	// redirects counts location lookups, bounding internal redirect loops.
	redirects int
	limits    Limits
	client    http.ResponseWriter // the server's own, for SetReadDeadline
	captures  captures
	maps      map[string]bool // map variables being evaluated
}

func slotOf(r *http.Request) *requestSlot {
	s, _ := r.Context().Value(slotKey).(*requestSlot)
	return s
}

// WithExtras attaches an optional per-request resolver (e.g. map variables)
// and the mutable slot for $upstream_addr and $realip_remote_* to the request.
func WithExtras(r *http.Request, resolve func(string) ([]Piece, bool)) *http.Request {
	ctx := r.Context()
	if resolve != nil {
		ctx = context.WithValue(ctx, resolverKey, resolve)
	}
	ctx = context.WithValue(ctx, slotKey, &requestSlot{})
	return r.WithContext(ctx)
}

// RecordUpstream stores the backend address a proxied request went to.
func RecordUpstream(r *http.Request, addr string) {
	if s := slotOf(r); s != nil {
		s.upstream = addr
	}
}

// UpstreamAddr returns the recorded backend address, if any.
func UpstreamAddr(r *http.Request) string {
	if s := slotOf(r); s != nil {
		return s.upstream
	}
	return ""
}

// SetRealIP replaces the client address of r, keeping the connection's own
// address for $realip_remote_addr and $realip_remote_port.
func SetRealIP(r *http.Request, addr string) {
	if s := slotOf(r); s != nil {
		s.peer = r.RemoteAddr
	}
	r.RemoteAddr = addr
}

// RealIPSet reports whether SetRealIP has replaced the client address of r.
func RealIPSet(r *http.Request) bool {
	s := slotOf(r)
	return s != nil && s.peer != ""
}

// SetServerName stores $server_name, the primary name of the selected server.
func SetServerName(r *http.Request, name string) {
	if s := slotOf(r); s != nil {
		s.server = name
	}
}

// CountRedirect counts one location lookup of r and returns the total so far.
func CountRedirect(r *http.Request) int {
	s := slotOf(r)
	if s == nil {
		return 0
	}
	s.redirects++
	return s.redirects
}

// SetUser stores the user name whose password auth_basic has checked. It stays
// valid when an internal redirect takes the request to another location.
func SetUser(r *http.Request, name string) {
	if s := slotOf(r); s != nil {
		s.user = name
	}
}

// User returns the name stored by SetUser. $remote_user, in contrast, is whatever
// the client claims to be.
func User(r *http.Request) string {
	if s := slotOf(r); s != nil {
		return s.user
	}
	return ""
}

// Limits holds the names of the limit_req and limit_conn zones the request is
// currently counted in. An internal redirect from inside a limited location must
// not count the same request in the same zone again.
type Limits struct {
	Req, Conn map[string]bool
}

// LimitsOf returns the request's limit state, ready to be written to.
func LimitsOf(r *http.Request) *Limits {
	s := slotOf(r)
	if s == nil {
		s = &requestSlot{}
	}
	if s.limits.Req == nil {
		s.limits = Limits{Req: map[string]bool{}, Conn: map[string]bool{}}
	}
	return &s.limits
}

// SetClient stores the ResponseWriter the server passed in, before anything has
// wrapped it.
func SetClient(r *http.Request, w http.ResponseWriter) {
	if s := slotOf(r); s != nil {
		s.client = w
	}
}

// SetReadDeadline limits how long reads from the client may take; the zero time
// lifts the limit. It is how a read that is already waiting can be ended.
func SetReadDeadline(r *http.Request, t time.Time) error {
	s := slotOf(r)
	if s == nil || s.client == nil {
		return http.ErrNotSupported
	}
	return http.NewResponseController(s.client).SetReadDeadline(t)
}

// EnterMap marks a map variable of r as being evaluated, until LeaveMap. It
// returns false if it already is: maps that refer to each other would recurse
// without end.
func EnterMap(r *http.Request, name string) bool {
	s := slotOf(r)
	if s == nil {
		return true // no resolver either, so nothing can recurse
	}
	if s.maps[name] {
		return false
	}
	if s.maps == nil {
		s.maps = map[string]bool{}
	}
	s.maps[name] = true
	return true
}

// LeaveMap ends what EnterMap began.
func LeaveMap(r *http.Request, name string) {
	if s := slotOf(r); s != nil {
		delete(s.maps, name)
	}
}

func peerAddr(r *http.Request) string {
	if RealIPSet(r) {
		return slotOf(r).peer
	}
	return r.RemoteAddr
}

// Value resolves one variable name (without the $) against a request.
// Unknown variables resolve to "", matching nginx's unset behavior. A named
// capture group cannot replace a map or a built-in variable of the same name: the
// client would choose what $host or $http_x_user is.
func Value(r *http.Request, name string) string {
	if groupNumber(name) == 0 {
		if pieces, ok := mapped(r, name); ok {
			v, _ := Join(pieces)
			return v
		}
		if v, ok := builtin(r, name); ok {
			return v
		}
	}
	v, _ := capture(r, name)
	return v
}

// mapped resolves a map variable.
func mapped(r *http.Request, name string) (pieces []Piece, ok bool) {
	if fn, ok := r.Context().Value(resolverKey).(func(string) ([]Piece, bool)); ok {
		return fn(name)
	}
	return nil, false
}

// builtin resolves the variables every request has. All names that begin with
// http_, arg_ or cookie_ are among them, be it with an empty value.
func builtin(r *http.Request, name string) (value string, ok bool) {
	switch {
	case strings.HasPrefix(name, "arg_"):
		return r.URL.Query().Get(name[len("arg_"):]), true
	case strings.HasPrefix(name, "cookie_"):
		if c, err := r.Cookie(name[len("cookie_"):]); err == nil {
			return c.Value, true
		}
		return "", true
	case name == "http_host":
		return r.Host, true // not in r.Header
	case strings.HasPrefix(name, "http_"):
		return r.Header.Get(strings.ReplaceAll(name[len("http_"):], "_", "-")), true
	}
	switch name {
	case "upstream_addr":
		return UpstreamAddr(r), true
	case "uri", "document_uri":
		return r.URL.Path, true
	case "request_uri":
		// server requests carry origin-form ("/x?y"); fall back for
		// client-style requests where RequestURI is an absolute URL
		if strings.HasPrefix(r.RequestURI, "/") {
			return r.RequestURI, true
		}
		uri := r.URL.Path
		if r.URL.RawQuery != "" {
			uri += "?" + r.URL.RawQuery
		}
		return uri, true
	case "args", "query_string":
		return r.URL.RawQuery, true
	case "is_args":
		if r.URL.RawQuery != "" {
			return "?", true
		}
		return "", true
	case "host":
		return strings.ToLower(hostOnly(r.Host)), true
	case "remote_addr", "binary_remote_addr":
		return hostOnly(r.RemoteAddr), true
	case "realip_remote_addr":
		return hostOnly(peerAddr(r)), true
	case "realip_remote_port":
		_, port, _ := net.SplitHostPort(peerAddr(r))
		return port, true
	case "remote_port":
		// port 0 means real_ip replaced the address and the port is unknown
		if _, port, _ := net.SplitHostPort(r.RemoteAddr); port != "0" {
			return port, true
		}
		return "", true
	case "remote_user":
		user, _, _ := r.BasicAuth()
		return user, true
	case "request_method":
		return r.Method, true
	case "content_type":
		return r.Header.Get("Content-Type"), true
	case "content_length":
		return contentLength(r), true
	case "https":
		if r.TLS != nil {
			return "on", true
		}
		return "", true
	case "server_name":
		if s := slotOf(r); s != nil {
			return s.server, true
		}
		return "", true
	case "server_addr", "server_port":
		addr, port := localAddr(r)
		if name == "server_addr" {
			return addr, true
		}
		return port, true
	case "document_root", "realpath_root", "request_filename", "fastcgi_script_name", "fastcgi_path_info":
		return locationValue(r, name), true
	case "scheme":
		if r.TLS != nil {
			return "https", true
		}
		return "http", true
	case "server_protocol":
		return r.Proto, true
	case "proxy_add_x_forwarded_for":
		ip := hostOnly(r.RemoteAddr)
		if prior := r.Header.Get("X-Forwarded-For"); prior != "" {
			return prior + ", " + ip, true
		}
		return ip, true
	}
	return "", false
}

// Request adapts a request into a resolver for Template.Expand.
func Request(r *http.Request) func(string) string {
	return func(name string) string { return Value(r, name) }
}

// Segment is one piece of a template: a variable if Var is set, else a literal.
type Segment struct {
	Lit string
	Var string
}

// Template is a string with $var / ${var} references pre-split for expansion.
type Template struct {
	segs []Segment
	raw  string
}

func Parse(s string) *Template {
	t := &Template{raw: s}
	var lit []byte
	i := 0
	for i < len(s) {
		if s[i] == '$' && i+1 < len(s) {
			name, next := scanName(s, i+1)
			if name != "" {
				if len(lit) > 0 {
					t.segs = append(t.segs, Segment{Lit: string(lit)})
					lit = nil
				}
				t.segs = append(t.segs, Segment{Var: name})
				i = next
				continue
			}
		}
		lit = append(lit, s[i])
		i++
	}
	if len(lit) > 0 {
		t.segs = append(t.segs, Segment{Lit: string(lit)})
	}
	return t
}

func scanName(s string, i int) (name string, next int) {
	if s[i] == '{' {
		j := strings.IndexByte(s[i:], '}')
		if j < 0 {
			return "", i
		}
		return s[i+1 : i+j], i + j + 1
	}
	if isGroupDigit(s[i]) {
		// $1-$9 always name a capture group, whatever follows: "$1_api"
		return s[i : i+1], i + 1
	}
	j := i
	for j < len(s) && isNameChar(s[j]) {
		j++
	}
	if j == i {
		return "", i
	}
	return s[i:j], j
}

func isNameChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

func (t *Template) Expand(resolve func(string) string) string {
	if len(t.segs) == 1 && t.segs[0].Var == "" {
		return t.segs[0].Lit
	}
	var b strings.Builder
	for _, s := range t.segs {
		if s.Var == "" {
			b.WriteString(s.Lit)
		} else {
			b.WriteString(resolve(s.Var))
		}
	}
	return b.String()
}

// Segments returns the pieces of the template, for callers that must know which
// parts of the result came from variables. They must not be modified.
func (t *Template) Segments() []Segment { return t.segs }

// SplitURL splits a URL template at the delimiters written in it, before any
// variable is expanded: a value can then not move the end of the host. uri
// includes its leading "/" or "?" and may be empty. ok is false without "://".
func SplitURL(raw string) (scheme, authority, uri string, ok bool) {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return "", "", "", false
	}
	if i := strings.IndexAny(rest, "/?"); i >= 0 {
		return scheme, rest[:i], rest[i:], true
	}
	return scheme, rest, "", true
}

func (t *Template) Raw() string { return t.raw }

func hostOnly(hp string) string {
	if h, _, err := net.SplitHostPort(hp); err == nil {
		return h
	}
	return hp
}
