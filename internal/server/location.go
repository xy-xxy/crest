package server

import (
	"fmt"
	"net/http"
	"os"
	"path"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"crest/internal/handler"
	"crest/internal/vars"
)

type route struct {
	pattern  string
	modifier string // "", "=", "~", "~*", "^~"
	noRegex  bool   // ^~: skip regex phase when this prefix wins
	re       *regexp.Regexp
	handler  http.Handler
	rewrites []*rewriteRule
	tryFiles []*vars.Template
	static   *handler.Static // file mapping for try_files; nil for proxy/return
	vars     *vars.Location  // $document_root, $fastcgi_script_name, …
	fastcgi  bool            // answered by fastcgi_pass
	// restricted: has access rules, auth_basic or valid_referers of its own
	restricted bool
}

// resolveTryFiles picks the first existing candidate. The last argument is an
// internal redirect (redo=true), a "=code" response, or a @named location
// (named set), per nginx semantics.
func (rt *route) resolveTryFiles(r *http.Request) (uri string, code int, redo bool, named string) {
	last := len(rt.tryFiles) - 1
	for i, tmpl := range rt.tryFiles {
		val := tmpl.Expand(vars.Request(r))
		if i == last {
			switch {
			case strings.HasPrefix(val, "@"):
				return "", 0, false, val
			case strings.HasPrefix(val, "="):
				if c, err := strconv.Atoi(val[1:]); err == nil {
					return "", c, false, ""
				}
			}
			return val, 0, true, ""
		}
		fi, err := os.Stat(rt.static.FilePath(val))
		if err != nil {
			continue
		}
		if dir := strings.HasSuffix(val, "/"); dir == fi.IsDir() {
			if dir && len(val) > 1 && !strings.HasSuffix(r.URL.Path, "/") {
				// The slash in "$uri/" only asks for a directory. As in nginx, a
				// request for /wp-admin is then redirected to /wp-admin/;
				// otherwise relative links in its index page would break.
				val = val[:len(val)-1]
			}
			return val, 0, false, ""
		}
	}
	return "", http.StatusNotFound, false, ""
}

// tryFiles runs the try_files of a location. Like nginx's precontent phase, and
// like indexRedirect, it sits inside the policies of that location: a request must
// pass its access rules, auth_basic and limits before the redirect, and counts
// against limit_conn until the target has answered.
type tryFiles struct {
	inst    *Instance
	v       *vhost
	rt      *route
	content http.Handler // answers for a file or directory that exists
}

func (x *tryFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isErrorPage(r) {
		x.content.ServeHTTP(w, r)
		return
	}
	uri, code, redo, named := x.rt.resolveTryFiles(r)
	switch {
	case named != "":
		x.inst.serveNamed(x.v, named, w, r)
		return
	case code != 0:
		http.Error(w, fmt.Sprintf("%d %s", code, http.StatusText(code)), code)
		return
	case redo:
		// the fallback may bring its own arguments: /index.php?$query_string
		if q := strings.IndexByte(uri, '?'); q >= 0 {
			uri, r.URL.RawQuery = uri[:q], uri[q+1:]
		}
		r.URL.Path = uri
		x.inst.serveLocation(x.v, w, r)
		return
	}
	moved := uri != r.URL.Path
	vars.KeepPathInfo(r, uri)
	r.URL.Path = uri
	if moved && !x.rt.fastcgi {
		if target := x.v.locs.match(uri); target != x.rt && target.ownsFiles() {
			x.inst.serveLocation(x.v, w, r)
			return
		}
	}
	if x.v.blockActuator && blockActuator(w, r) {
		return
	}
	x.content.ServeHTTP(w, r)
}

// ownsFiles reports whether a file found by a try_files elsewhere, at a URI that
// belongs to rt, must be left to rt because sending it as it is could disclose the
// source of a script, or a file that rt only gives to some clients. nginx never
// does this. crest keeps to nginx where rt serves files to everybody as well, and
// where it is just the proxied rest of the site: "try_files $uri.webp $uri" in a
// location for images has to work next to "location / { proxy_pass ...; }".
func (rt *route) ownsFiles() bool {
	return rt != nil && (rt.fastcgi || rt.restricted || rt.static == nil && rt.pattern != "/")
}

type locationSet struct {
	exact    map[string]*route
	prefixes []*route // sorted longest-first
	regexes  []*route // config order
	named    map[string]*route
}

// caselessFS says file names differing only in case name the same file.
const caselessFS = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

func newLocationSet(routes []*route) (*locationSet, error) {
	s := &locationSet{exact: map[string]*route{}, named: map[string]*route{}}
	// With "location ~ \.php$" matched case-sensitively, such a file system
	// would open wp-config.php for "/wp-config.PHP" and send its source. nginx
	// ignores case in every regex location there; crest does in servers that
	// use fastcgi_pass, be it only in a @named location.
	caseless := false
	for _, r := range routes {
		caseless = caseless || caselessFS && r.fastcgi
	}
	for _, r := range routes {
		if strings.HasPrefix(r.pattern, "@") {
			s.named[r.pattern] = r
			continue
		}
		switch r.modifier {
		case "=":
			if _, dup := s.exact[r.pattern]; dup {
				return nil, fmt.Errorf("duplicate location = %q", r.pattern)
			}
			s.exact[r.pattern] = r
		case "~", "~*":
			re, err := vars.CompileRegexp(r.pattern, r.modifier == "~*" || caseless)
			if err != nil {
				return nil, fmt.Errorf("location %q: invalid regex: %v", r.pattern, err)
			}
			r.re = re
			s.regexes = append(s.regexes, r)
		default:
			r.noRegex = r.modifier == "^~"
			s.prefixes = append(s.prefixes, r)
		}
	}
	sort.SliceStable(s.prefixes, func(i, j int) bool {
		return len(s.prefixes[i].pattern) > len(s.prefixes[j].pattern)
	})
	return s, nil
}

// normalizeMatchPath returns the form of a decoded URL path that locations and
// the actuator check compare against, so that respelling a protected path
// ("//admin", "/%5Cadmin", "/x/../admin") cannot dodge its rules. "\" counts as
// "/" (as in Static.FilePath), repeated slashes merge and dot segments are
// resolved. A path naming a directory, by a trailing slash or a final "." or
// "..", keeps one trailing slash: "/api/" must still match location /api/.
func normalizeMatchPath(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	clean := path.Clean(p)
	if clean == "/" {
		return clean
	}
	switch p[strings.LastIndexByte(p, '/')+1:] {
	case "", ".", "..":
		return clean + "/"
	}
	return clean
}

// match implements nginx location selection: exact first, then the longest
// matching prefix (which short-circuits regexes if declared ^~), then
// regexes in config order, falling back to the best prefix. It compares the
// normalized uri and leaves the request's own path alone.
func (s *locationSet) match(uri string) *route {
	rt, _ := s.find(uri)
	return rt
}

// find is match, also returning the groups of a regex location's match. They are
// parts of the normalized uri.
func (s *locationSet) find(uri string) (rt *route, groups []string) {
	uri = normalizeMatchPath(uri)
	if r, ok := s.exact[uri]; ok {
		return r, nil
	}
	var bestPrefix *route
	for _, r := range s.prefixes {
		if strings.HasPrefix(uri, r.pattern) {
			bestPrefix = r
			break
		}
	}
	if bestPrefix != nil && bestPrefix.noRegex {
		return bestPrefix, nil
	}
	for _, r := range s.regexes {
		if groups := vars.FindGroups(r.re, uri); groups != nil {
			return r, groups
		}
	}
	return bestPrefix, nil
}
