package vars

import (
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Location carries what the variables that depend on the matched location need.
// It is built once per location and shared by its requests.
type Location struct {
	DocumentRoot string // the location's root or alias directory
	Index        string // fastcgi_index
	// SplitPath is fastcgi_split_path_info: group 1 is the script, group 2 the
	// path info. nil when unset.
	SplitPath *regexp.Regexp
	// FilePath maps a URI to a file under root or alias; nil without either.
	FilePath func(uri string) string
	// Normalize is the normalization locations are matched under. The script
	// name is built from its result: a ".." left in it would let a request run
	// a script outside the document root.
	Normalize func(string) string
}

// splitOrigin remembers the URI a try_files check took the script name from.
type splitOrigin struct {
	from, script string
}

// SetLocation selects the location r is being handled in.
func SetLocation(r *http.Request, loc *Location) {
	if s := slotOf(r); s != nil && s.loc != loc {
		s.loc, s.split = loc, splitOrigin{}
	}
}

// WithLocation is SetLocation for a request that may not have passed through
// WithExtras; it returns the request to use from here on.
func WithLocation(r *http.Request, loc *Location) *http.Request {
	if slotOf(r) == nil {
		r = WithExtras(r, nil)
	}
	SetLocation(r, loc)
	return r
}

// KeepPathInfo is called before try_files replaces the path of r with uri. If
// uri is just the script part of the current path, as with
// "try_files $fastcgi_script_name =404", the path info stays available. nginx
// loses it there, so its configurations save it in a variable first.
func KeepPathInfo(r *http.Request, uri string) {
	s := slotOf(r)
	if s == nil || s.loc == nil || s.loc.SplitPath == nil || uri == r.URL.Path {
		return
	}
	if script, info := s.scriptAndPathInfo(r); info != "" && script == uri {
		s.split = splitOrigin{from: r.URL.Path, script: uri}
	}
}

func (s *requestSlot) scriptAndPathInfo(r *http.Request) (script, info string) {
	uri := r.URL.Path
	if s.split.script != "" && s.split.script == uri {
		uri = s.split.from
	}
	if s.loc != nil && s.loc.Normalize != nil {
		uri = s.loc.Normalize(uri)
	}
	script = uri
	if s.loc == nil {
		return script, ""
	}
	if s.loc.SplitPath != nil {
		if m := s.loc.SplitPath.FindStringSubmatch(uri); len(m) > 2 {
			script, info = m[1], m[2]
		}
	}
	if s.loc.Index != "" && strings.HasSuffix(script, "/") {
		script += s.loc.Index
	}
	return script, info
}

func locationValue(r *http.Request, name string) string {
	s := slotOf(r)
	if s == nil {
		if name == "fastcgi_script_name" {
			return r.URL.Path
		}
		return ""
	}
	switch name {
	case "fastcgi_script_name":
		script, _ := s.scriptAndPathInfo(r)
		return script
	case "fastcgi_path_info":
		_, info := s.scriptAndPathInfo(r)
		return info
	}
	if s.loc == nil {
		return ""
	}
	switch name {
	case "document_root":
		return s.loc.DocumentRoot
	case "realpath_root":
		// resolved per request: deployments switch a "current" symlink
		if real, err := filepath.EvalSymlinks(s.loc.DocumentRoot); err == nil {
			return real
		}
		return s.loc.DocumentRoot
	case "request_filename":
		if s.loc.FilePath != nil {
			return s.loc.FilePath(r.URL.Path)
		}
	}
	return ""
}

// contentLength describes the body the handler will read. The header alone may
// be stale: an error page request is served without the original body.
func contentLength(r *http.Request) string {
	if r.ContentLength > 0 || r.ContentLength == 0 && r.Header.Get("Content-Length") != "" {
		return strconv.FormatInt(r.ContentLength, 10)
	}
	return ""
}

// localAddr returns the address and port the connection was accepted on.
func localAddr(r *http.Request) (addr, port string) {
	a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || a == nil {
		return "", ""
	}
	addr, port, _ = net.SplitHostPort(a.String())
	if i := strings.IndexByte(addr, '%'); i >= 0 {
		addr = addr[:i] // IPv6 zone
	}
	return addr, port
}
