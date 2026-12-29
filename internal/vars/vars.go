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
}

func slotOf(r *http.Request) *requestSlot {
	s, _ := r.Context().Value(slotKey).(*requestSlot)
	return s
}

// WithExtras attaches an optional per-request resolver (e.g. map variables)
// and the mutable slot for $upstream_addr and $realip_remote_* to the request.
func WithExtras(r *http.Request, resolve func(string) (string, bool)) *http.Request {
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

func peerAddr(r *http.Request) string {
	if RealIPSet(r) {
		return slotOf(r).peer
	}
	return r.RemoteAddr
}

// Value resolves one variable name (without the $) against a request.
// Unknown variables resolve to "", matching nginx's unset behavior.
func Value(r *http.Request, name string) string {
	if fn, ok := r.Context().Value(resolverKey).(func(string) (string, bool)); ok {
		if v, hit := fn(name); hit {
			return v
		}
	}
	switch name {
	case "upstream_addr":
		return UpstreamAddr(r)
	case "uri", "document_uri":
		return r.URL.Path
	case "request_uri":
		// server requests carry origin-form ("/x?y"); fall back for
		// client-style requests where RequestURI is an absolute URL
		if strings.HasPrefix(r.RequestURI, "/") {
			return r.RequestURI
		}
		uri := r.URL.Path
		if r.URL.RawQuery != "" {
			uri += "?" + r.URL.RawQuery
		}
		return uri
	case "args", "query_string":
		return r.URL.RawQuery
	case "is_args":
		if r.URL.RawQuery != "" {
			return "?"
		}
		return ""
	case "host":
		return strings.ToLower(hostOnly(r.Host))
	case "http_host":
		return r.Host
	case "remote_addr", "binary_remote_addr":
		return hostOnly(r.RemoteAddr)
	case "realip_remote_addr":
		return hostOnly(peerAddr(r))
	case "realip_remote_port":
		_, port, _ := net.SplitHostPort(peerAddr(r))
		return port
	case "remote_port":
		// port 0 means real_ip replaced the address and the port is unknown
		if _, port, _ := net.SplitHostPort(r.RemoteAddr); port != "0" {
			return port
		}
		return ""
	case "remote_user":
		user, _, _ := r.BasicAuth()
		return user
	case "request_method":
		return r.Method
	case "content_type":
		return r.Header.Get("Content-Type")
	case "content_length":
		return contentLength(r)
	case "https":
		if r.TLS != nil {
			return "on"
		}
		return ""
	case "server_name":
		if s := slotOf(r); s != nil {
			return s.server
		}
		return ""
	case "server_addr", "server_port":
		addr, port := localAddr(r)
		if name == "server_addr" {
			return addr
		}
		return port
	case "document_root", "realpath_root", "request_filename", "fastcgi_script_name", "fastcgi_path_info":
		return locationValue(r, name)
	case "scheme":
		if r.TLS != nil {
			return "https"
		}
		return "http"
	case "server_protocol":
		return r.Proto
	case "proxy_add_x_forwarded_for":
		ip := hostOnly(r.RemoteAddr)
		if prior := r.Header.Get("X-Forwarded-For"); prior != "" {
			return prior + ", " + ip
		}
		return ip
	}
	switch {
	case strings.HasPrefix(name, "http_"):
		return r.Header.Get(strings.ReplaceAll(name[len("http_"):], "_", "-"))
	case strings.HasPrefix(name, "arg_"):
		return r.URL.Query().Get(name[len("arg_"):])
	case strings.HasPrefix(name, "cookie_"):
		if c, err := r.Cookie(name[len("cookie_"):]); err == nil {
			return c.Value
		}
	}
	return ""
}

// Request adapts a request into a resolver for Template.Expand.
func Request(r *http.Request) func(string) string {
	return func(name string) string { return Value(r, name) }
}

type seg struct {
	lit string
	v   string
}

// Template is a string with $var / ${var} references pre-split for expansion.
type Template struct {
	segs []seg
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
					t.segs = append(t.segs, seg{lit: string(lit)})
					lit = nil
				}
				t.segs = append(t.segs, seg{v: name})
				i = next
				continue
			}
		}
		lit = append(lit, s[i])
		i++
	}
	if len(lit) > 0 {
		t.segs = append(t.segs, seg{lit: string(lit)})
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
	var b strings.Builder
	for _, s := range t.segs {
		if s.v == "" {
			b.WriteString(s.lit)
		} else {
			b.WriteString(resolve(s.v))
		}
	}
	return b.String()
}

func (t *Template) Raw() string { return t.raw }

func hostOnly(hp string) string {
	if h, _, err := net.SplitHostPort(hp); err == nil {
		return h
	}
	return hp
}
