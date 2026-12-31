package server

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"crest/internal/config"
	"crest/internal/handler"
	"crest/internal/upstream"
	"crest/internal/vars"
)

// newLocationVars builds the location-dependent variables of loc. files maps
// its URIs; it has neither root nor alias when the scope has none.
func newLocationVars(loc *config.Location, files *handler.Static, index string) (*vars.Location, error) {
	lv := &vars.Location{Index: index, Normalize: normalizeMatchPath, DocumentRoot: files.Alias}
	if lv.DocumentRoot == "" {
		lv.DocumentRoot = files.Root
	}
	if lv.DocumentRoot != "" {
		lv.DocumentRoot = filepath.Clean(lv.DocumentRoot)
		lv.FilePath = files.FilePath
	}
	if loc != nil && loc.FastCGISplitPath != "" {
		re, err := vars.CompileRegexp(loc.FastCGISplitPath, false)
		if err != nil {
			return nil, fmt.Errorf("fastcgi_split_path_info: invalid regex: %v", err)
		}
		if re.NumSubexp() < 2 {
			return nil, fmt.Errorf("fastcgi_split_path_info %q needs two captures: the script and the path info", loc.FastCGISplitPath)
		}
		lv.SplitPath = re
	}
	return lv, nil
}

// newFastCGI builds the handler behind fastcgi_pass. fc is resolved over all
// scopes; plainBody is as in buildHandler.
func (i *Instance) newFastCGI(loc *config.Location, sv *config.Server, fc config.FastCGI, pools map[string]upstream.Pool, files *handler.Static, lv *vars.Location, plainBody bool) (http.Handler, error) {
	addr, isName, err := config.ParseFastCGIPass(loc.FastCGIPass)
	if err != nil {
		return nil, err
	}
	pool := pools[addr]
	if pool == nil && isName {
		return nil, fmt.Errorf("fastcgi_pass %q: no port given and no upstream of that name", loc.FastCGIPass)
	}
	opts := handler.FastCGIOptions{
		Params: i.fastCGIParams(sv, fc.Params, files), Location: lv,
		HideHeaders: fc.HideHeaders, PassHeaders: fc.PassHeaders,
		ConnectTimeout: durOr(fc.ConnectTimeout), SendTimeout: durOr(fc.SendTimeout), ReadTimeout: durOr(fc.ReadTimeout),
		KeepConn: boolOr(fc.KeepConn), PlainBody: plainBody,
	}
	if up := i.cfg.HTTP.Upstreams[addr]; up != nil {
		opts.Keepalive = up.Keepalive
	}
	if opts.KeepConn {
		if i.fcgiIdle == nil {
			i.fcgiIdle = handler.NewFastCGIPool()
			i.closers = append(i.closers, i.fcgiIdle)
		}
		opts.Idle = i.fcgiIdle
	}
	return handler.NewFastCGI(addr, pool, opts, i.errLog), nil
}

// fastCGIParams returns the parameters to send: crest's defaults, each replaced
// by a fastcgi_param of the same name, plus the other configured ones.
func (i *Instance) fastCGIParams(sv *config.Server, configured []config.FastCGIParam, files *handler.Static) []handler.FastCGIParam {
	template := func(p config.FastCGIParam) handler.FastCGIParam {
		t := vars.Parse(p.Value)
		return handler.FastCGIParam{Name: p.Name, IfNotEmpty: p.IfNotEmpty, Value: func(r *http.Request) string {
			return t.Expand(vars.Request(r))
		}}
	}
	constant := func(name, value string) handler.FastCGIParam {
		return handler.FastCGIParam{Name: name, Value: func(*http.Request) string { return value }}
	}
	redefined := map[string]bool{}
	for _, p := range configured {
		redefined[p.Name] = true
	}
	var out []handler.FastCGIParam
	add := func(p handler.FastCGIParam) {
		if !redefined[p.Name] {
			out = append(out, p)
		}
	}
	for _, d := range config.DefaultFastCGIParams {
		switch {
		case d.Name == "SCRIPT_FILENAME" && files.Alias != "":
			// alias replaces the location prefix, so appending the whole script
			// name to it would name a file that does not exist
			add(handler.FastCGIParam{Name: d.Name, Value: func(r *http.Request) string {
				return files.FilePath(vars.Value(r, "fastcgi_script_name"))
			}})
		case d.Name == "REMOTE_USER":
			// Applications take REMOTE_USER for an authenticated user, so it is
			// not $remote_user, which nobody may have checked. The check may have
			// happened in the location that index or try_files redirected from.
			add(handler.FastCGIParam{Name: d.Name, Value: vars.User})
		default:
			add(template(d))
		}
	}
	add(constant("SERVER_SOFTWARE", serverHeaderValue(i.cfg.HTTP.ServerTokens, sv.ServerTokens)))
	add(handler.FastCGIParam{Name: "PATH_TRANSLATED", IfNotEmpty: true, Value: func(r *http.Request) string {
		info := vars.Value(r, "fastcgi_path_info")
		if info == "" {
			return ""
		}
		return vars.Value(r, "document_root") + info
	}})
	for _, p := range configured {
		out = append(out, template(p))
	}
	return out
}

// indexRedirect answers a request for a directory by an internal redirect to
// its index file, like ngx_http_index_module, so that index.php is run by the
// location for .php files instead of being sent as a file. It sits inside the
// policies of the directory's own location: the access rules, auth_basic and
// limits there apply before the redirect.
type indexRedirect struct {
	inst    *Instance
	v       *vhost
	rt      *route
	content http.Handler // serves the files of rt
}

func (x *indexRedirect) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost:
	default:
		x.content.ServeHTTP(w, r)
		return
	}
	uri, ok := x.rt.static.IndexURI(r.URL.Path)
	if !ok {
		x.content.ServeHTTP(w, r)
		return
	}
	r.URL.Path = uri
	if x.v.blockActuator && blockActuator(w, r) {
		return
	}
	if x.v.locs.match(uri) == x.rt {
		// the policies have been applied and the rewrites have run already
		x.content.ServeHTTP(w, r)
		return
	}
	x.inst.serveLocation(x.v, w, r)
}

// primaryServerName is the value of $server_name: the first name as configured,
// without the dot of ".example.com".
func primaryServerName(sv *config.Server) string {
	if len(sv.ServerNames) == 0 {
		return ""
	}
	return strings.TrimPrefix(sv.ServerNames[0], ".")
}
