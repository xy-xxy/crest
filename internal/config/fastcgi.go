package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// FastCGI holds one scope's ngx_http_fastcgi_module directives that are valid
// at http, server and location level. The location-only ones (fastcgi_pass,
// fastcgi_split_path_info) are fields of Location.
type FastCGI struct {
	Index           string         // fastcgi_index; "" = inherit
	Params          []FastCGIParam // fastcgi_param, in order
	ConnectTimeout  *time.Duration
	SendTimeout     *time.Duration
	ReadTimeout     *time.Duration
	Buffering       *bool    // nil = inherit, default on
	BufferMem       *int64   // fastcgi_buffers count*size: bytes held in memory
	MaxTempFile     *int64   // fastcgi_max_temp_file_size; 0 disables the spill
	InterceptErrors *bool    // nil = inherit, default off
	HideHeaders     []string // nil = inherit
	PassHeaders     []string // nil = inherit
	KeepConn        *bool    // nil = inherit, default off
	Cache           string   // "" = inherit, "off" = disabled
	CacheValids     []CacheValid
}

// FastCGIParam is one fastcgi_param directive.
type FastCGIParam struct {
	Name       string
	Value      string // variable template
	IfNotEmpty bool   // skip the parameter when the value expands to ""
}

// Inherit fills what f leaves unset from the enclosing scope. Everything
// follows "nearest scope wins" except the parameters, which merge by name:
// nginx drops all outer fastcgi_param lines as soon as a scope has one of its
// own, crest keeps those the inner scope does not redefine.
func (f FastCGI) Inherit(outer FastCGI) FastCGI {
	if f.Index == "" {
		f.Index = outer.Index
	}
	f.Params = mergeFastCGIParams(outer.Params, f.Params)
	if f.ConnectTimeout == nil {
		f.ConnectTimeout = outer.ConnectTimeout
	}
	if f.SendTimeout == nil {
		f.SendTimeout = outer.SendTimeout
	}
	if f.ReadTimeout == nil {
		f.ReadTimeout = outer.ReadTimeout
	}
	if f.Buffering == nil {
		f.Buffering = outer.Buffering
	}
	if f.BufferMem == nil {
		f.BufferMem = outer.BufferMem
	}
	if f.MaxTempFile == nil {
		f.MaxTempFile = outer.MaxTempFile
	}
	if f.InterceptErrors == nil {
		f.InterceptErrors = outer.InterceptErrors
	}
	if len(f.HideHeaders) == 0 {
		f.HideHeaders = outer.HideHeaders
	}
	if len(f.PassHeaders) == 0 {
		f.PassHeaders = outer.PassHeaders
	}
	if f.KeepConn == nil {
		f.KeepConn = outer.KeepConn
	}
	if f.Cache == "" {
		f.Cache = outer.Cache
	}
	if len(f.CacheValids) == 0 {
		f.CacheValids = outer.CacheValids
	}
	return f
}

// mergeFastCGIParams returns every parameter once: a later definition of a name
// replaces the earlier one in place, inner ones coming after outer ones.
func mergeFastCGIParams(outer, inner []FastCGIParam) []FastCGIParam {
	if len(outer)+len(inner) == 0 {
		return nil
	}
	out := make([]FastCGIParam, 0, len(outer)+len(inner))
	at := make(map[string]int, len(outer)+len(inner))
	for _, list := range [][]FastCGIParam{outer, inner} {
		for _, p := range list {
			if i, ok := at[p.Name]; ok {
				out[i] = p
				continue
			}
			at[p.Name] = len(out)
			out = append(out, p)
		}
	}
	return out
}

// DefaultFastCGIParams are the CGI/PHP parameters every fastcgi_pass sends
// unless the configuration redefines them, so that a root and a fastcgi_pass
// are enough to run PHP. The server adds the ones whose value is not a plain
// template: SERVER_SOFTWARE (follows server_tokens) and PATH_TRANSLATED (only
// with a path info).
var DefaultFastCGIParams = []FastCGIParam{
	{Name: "SCRIPT_FILENAME", Value: "$document_root$fastcgi_script_name"},
	{Name: "QUERY_STRING", Value: "$query_string"},
	{Name: "REQUEST_METHOD", Value: "$request_method"},
	{Name: "CONTENT_TYPE", Value: "$content_type"},
	{Name: "CONTENT_LENGTH", Value: "$content_length"},
	{Name: "SCRIPT_NAME", Value: "$fastcgi_script_name"},
	{Name: "PATH_INFO", Value: "$fastcgi_path_info", IfNotEmpty: true},
	{Name: "REQUEST_URI", Value: "$request_uri"},
	{Name: "DOCUMENT_URI", Value: "$document_uri"},
	{Name: "DOCUMENT_ROOT", Value: "$document_root"},
	{Name: "SERVER_PROTOCOL", Value: "$server_protocol"},
	{Name: "REQUEST_SCHEME", Value: "$scheme"},
	{Name: "HTTPS", Value: "$https", IfNotEmpty: true},
	{Name: "GATEWAY_INTERFACE", Value: "CGI/1.1"},
	{Name: "REMOTE_ADDR", Value: "$remote_addr"},
	{Name: "REMOTE_PORT", Value: "$remote_port"},
	{Name: "REMOTE_USER", Value: "$remote_user"},
	{Name: "SERVER_ADDR", Value: "$server_addr"},
	{Name: "SERVER_PORT", Value: "$server_port"},
	{Name: "SERVER_NAME", Value: "$server_name"},
	{Name: "REDIRECT_STATUS", Value: "200"},
}

// builtinFastCGIParams is the fastcgi_params file nginx ships. It leaves out
// SERVER_SOFTWARE, which would claim to be nginx: crest's own default for it
// is sent anyway.
const builtinFastCGIParams = `
fastcgi_param  QUERY_STRING       $query_string;
fastcgi_param  REQUEST_METHOD     $request_method;
fastcgi_param  CONTENT_TYPE       $content_type;
fastcgi_param  CONTENT_LENGTH     $content_length;

fastcgi_param  SCRIPT_NAME        $fastcgi_script_name;
fastcgi_param  REQUEST_URI        $request_uri;
fastcgi_param  DOCUMENT_URI       $document_uri;
fastcgi_param  DOCUMENT_ROOT      $document_root;
fastcgi_param  SERVER_PROTOCOL    $server_protocol;
fastcgi_param  REQUEST_SCHEME     $scheme;
fastcgi_param  HTTPS              $https if_not_empty;

fastcgi_param  GATEWAY_INTERFACE  CGI/1.1;

fastcgi_param  REMOTE_ADDR        $remote_addr;
fastcgi_param  REMOTE_PORT        $remote_port;
fastcgi_param  SERVER_ADDR        $server_addr;
fastcgi_param  SERVER_PORT        $server_port;
fastcgi_param  SERVER_NAME        $server_name;

fastcgi_param  REDIRECT_STATUS    200;
`

// builtinFastCGIConf is nginx's fastcgi.conf: the same plus SCRIPT_FILENAME.
const builtinFastCGIConf = "fastcgi_param  SCRIPT_FILENAME    $document_root$fastcgi_script_name;" + builtinFastCGIParams

// builtinInclude returns the directives nginx ships as one of its stock FastCGI
// parameter files. PHP configurations include these by name, but only an nginx
// installation has them on disk. It is consulted only once a literal include
// turned out not to exist; ok is false for every other file.
func builtinInclude(file string, readErr error) (ds []Directive, ok bool, err error) {
	if !errors.Is(readErr, fs.ErrNotExist) {
		return nil, false, nil
	}
	var src string
	switch filepath.Base(file) {
	case "fastcgi_params", "fastcgi_params.default":
		src = builtinFastCGIParams
	case "fastcgi.conf", "fastcgi.conf.default":
		src = builtinFastCGIConf
	default:
		return nil, false, nil
	}
	ds, err = Parse(src)
	stampFile(ds, file+" (built-in)")
	return ds, true, err
}

// unixPrefix marks a unix domain socket in fastcgi_pass and upstream servers.
const unixPrefix = "unix:"

// ParseFastCGIPass splits a fastcgi_pass target into a dialable address:
// "host:port", or "unix:/path". A bare name has no port and refers to an
// upstream; upstream is then true. An optional fastcgi:// prefix is dropped.
func ParseFastCGIPass(target string) (addr string, upstream bool, err error) {
	t := strings.TrimPrefix(target, "fastcgi://")
	switch {
	case t == "":
		return "", false, fmt.Errorf("invalid fastcgi_pass %q: no address", target)
	case strings.Contains(t, "$"):
		return "", false, fmt.Errorf("invalid fastcgi_pass %q: variables are not supported here", target)
	case strings.ContainsAny(t, " \t\r\n"):
		return "", false, fmt.Errorf("invalid fastcgi_pass %q: contains whitespace", target)
	case strings.HasPrefix(t, unixPrefix):
		if t == unixPrefix {
			return "", false, fmt.Errorf("invalid fastcgi_pass %q: no socket path", target)
		}
		return t, false, nil
	case strings.Contains(t, "://"), strings.Contains(t, "/"):
		return "", false, fmt.Errorf("invalid fastcgi_pass %q: need host:port, unix:/path or an upstream name", target)
	case !strings.Contains(t, ":"):
		return t, true, nil
	}
	host, port, err := net.SplitHostPort(t)
	if err != nil || host == "" || port == "" {
		return "", false, fmt.Errorf("invalid fastcgi_pass %q: need host:port, unix:/path or an upstream name", target)
	}
	return t, false, nil
}

// absUnixAddr anchors the path of a relative "unix:" address with abs; every
// other address is returned as it is.
func absUnixAddr(addr string, abs func(string) string) string {
	prefix, rest := "", addr
	if t := strings.TrimPrefix(addr, "fastcgi://"); t != addr {
		prefix, rest = "fastcgi://", t
	}
	if p := strings.TrimPrefix(rest, unixPrefix); p != rest {
		return prefix + unixPrefix + abs(p)
	}
	return addr
}

// checkOneBackend rejects a location with two competing content handlers.
func (l *Location) checkOneBackend() error {
	if l.ProxyPass != "" && l.FastCGIPass != "" {
		return fmt.Errorf("location %q has both proxy_pass and fastcgi_pass: use one of them", l.Pattern)
	}
	return nil
}

// parseFastCGI applies one fastcgi_* directive to a scope.
func parseFastCGI(f *FastCGI, d *Directive) error {
	var err error
	switch d.Name {
	case "fastcgi_param":
		if len(d.Args) < 2 || len(d.Args) > 3 {
			return errDirective(d, "needs a name and a value")
		}
		p := FastCGIParam{Name: d.Args[0], Value: d.Args[1]}
		if len(d.Args) == 3 {
			if d.Args[2] != "if_not_empty" {
				return errDirective(d, fmt.Sprintf("unknown parameter %q", d.Args[2]))
			}
			p.IfNotEmpty = true
		}
		if p.Name == "" {
			return errDirective(d, "needs a name and a value")
		}
		f.Params = append(f.Params, p)
	case "fastcgi_buffering":
		f.Buffering, err = parseOnOff(d)
	case "fastcgi_intercept_errors":
		f.InterceptErrors, err = parseOnOff(d)
	case "fastcgi_keep_conn":
		f.KeepConn, err = parseOnOff(d)
	case "fastcgi_connect_timeout":
		f.ConnectTimeout, err = parseDirectiveTime(d)
	case "fastcgi_send_timeout":
		f.SendTimeout, err = parseDirectiveTime(d)
	case "fastcgi_read_timeout":
		f.ReadTimeout, err = parseDirectiveTime(d)
	case "fastcgi_buffers":
		var n int64
		if n, err = parseProxyBuffers(d); err == nil {
			f.BufferMem = &n
		}
	case "fastcgi_max_temp_file_size":
		var n int64
		if n, err = parseBodySize(d); err == nil {
			f.MaxTempFile = &n
		}
	case "fastcgi_cache_valid":
		var v CacheValid
		if v, err = parseCacheValid(d); err == nil {
			f.CacheValids = append(f.CacheValids, v)
		}
	default: // the ones that take a single string
		if len(d.Args) != 1 {
			return errDirective(d, "needs exactly one argument")
		}
		switch d.Name {
		case "fastcgi_index":
			f.Index = d.Args[0]
		case "fastcgi_cache":
			f.Cache = d.Args[0]
		case "fastcgi_hide_header":
			f.HideHeaders = append(f.HideHeaders, d.Args[0])
		case "fastcgi_pass_header":
			f.PassHeaders = append(f.PassHeaders, d.Args[0])
		}
	}
	return err
}

// ---- YAML -----------------------------------------------------------------

// yamlFastCGI is the FastCGI part of yamlCommon.
type yamlFastCGI struct {
	Index           string            `yaml:"fastcgi_index"`
	Params          yamlFastCGIParams `yaml:"fastcgi_params"`
	ConnectTimeout  string            `yaml:"fastcgi_connect_timeout"`
	SendTimeout     string            `yaml:"fastcgi_send_timeout"`
	ReadTimeout     string            `yaml:"fastcgi_read_timeout"`
	Buffering       *bool             `yaml:"fastcgi_buffering"`
	Buffers         *yamlBuffers      `yaml:"fastcgi_buffers"`
	MaxTempFile     string            `yaml:"fastcgi_max_temp_file_size"`
	InterceptErrors *bool             `yaml:"fastcgi_intercept_errors"`
	HideHeaders     []*string         `yaml:"fastcgi_hide_header"`
	PassHeaders     []*string         `yaml:"fastcgi_pass_header"`
	KeepConn        *bool             `yaml:"fastcgi_keep_conn"`
	Cache           string            `yaml:"fastcgi_cache"`
	CacheValid      []*yamlCacheValid `yaml:"fastcgi_cache_valid"`
}

// yamlFastCGIParams accepts a mapping, whose values are the parameter's value
// or {value, if_not_empty}, and a list of {name, value, if_not_empty}.
type yamlFastCGIParams []FastCGIParam

func (ps *yamlFastCGIParams) UnmarshalYAML(node *yaml.Node) error {
	*ps = nil
	switch node.Kind {
	case yaml.MappingNode:
		// Decoding into a map resolves merge keys and rejects duplicates.
		byName := map[string]yaml.Node{}
		if err := node.Decode(&byName); err != nil {
			return err
		}
		for _, name := range sortedKeys(byName) {
			v := byName[name]
			p, err := fastCGIParamFromYAML(&v, fmt.Sprintf("fastcgi_params %q", name), false)
			if err == nil && name == "" {
				err = errors.New("fastcgi_params: a parameter needs a name")
			}
			if err != nil {
				return fmt.Errorf("line %d: %w", v.Line, err)
			}
			p.Name = name
			*ps = append(*ps, p)
		}
	case yaml.SequenceNode:
		for i, n := range node.Content {
			entry := fmt.Sprintf("fastcgi_params[%d]", i)
			p, err := fastCGIParamFromYAML(n, entry, true)
			if err == nil && p.Name == "" {
				err = fmt.Errorf("%s needs a name", entry)
			}
			if err != nil {
				return fmt.Errorf("line %d: %w", n.Line, err)
			}
			*ps = append(*ps, p)
		}
	default:
		return fmt.Errorf("line %d: fastcgi_params must be a mapping or a list", node.Line)
	}
	return nil
}

// fastCGIParamFromYAML reads one entry; entry names it in errors. A custom
// unmarshaler is outside the decoder's KnownFields check, so unknown keys are
// rejected here.
func fastCGIParamFromYAML(n *yaml.Node, entry string, named bool) (FastCGIParam, error) {
	var p FastCGIParam
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n.ShortTag() == "!!null" {
		return p, nullEntryError(entry)
	}
	if n.Kind == yaml.ScalarNode && !named {
		p.Value = n.Value
		return p, nil
	}
	if n.Kind != yaml.MappingNode {
		want := "a value or {value, if_not_empty}"
		if named {
			want = "{name, value, if_not_empty}"
		}
		return p, fmt.Errorf("%s must be %s", entry, want)
	}
	fields := map[string]yaml.Node{}
	if err := n.Decode(&fields); err != nil {
		return p, fmt.Errorf("%s: %w", entry, err)
	}
	hasValue := false
	for _, key := range sortedKeys(fields) {
		v := fields[key]
		var err error
		switch {
		case v.ShortTag() == "!!null":
			err = nullEntryError(key)
		case key == "name" && named:
			err = v.Decode(&p.Name)
		case key == "value":
			hasValue = true
			err = v.Decode(&p.Value)
		case key == "if_not_empty":
			err = v.Decode(&p.IfNotEmpty)
		default:
			err = fmt.Errorf("unknown field %q", key)
		}
		if err != nil {
			return p, fmt.Errorf("%s: %w", entry, err)
		}
	}
	if !hasValue {
		return p, fmt.Errorf("%s needs a value", entry)
	}
	return p, nil
}

// convert maps the YAML fields to the scope's settings.
func (y *yamlFastCGI) convert() (FastCGI, error) {
	f := FastCGI{
		Index: y.Index, Params: y.Params, Buffering: y.Buffering,
		InterceptErrors: y.InterceptErrors, KeepConn: y.KeepConn, Cache: y.Cache,
	}
	for _, t := range []struct {
		name, val string
		dst       **time.Duration
	}{
		{"fastcgi_connect_timeout", y.ConnectTimeout, &f.ConnectTimeout},
		{"fastcgi_send_timeout", y.SendTimeout, &f.SendTimeout},
		{"fastcgi_read_timeout", y.ReadTimeout, &f.ReadTimeout},
	} {
		if t.val == "" {
			continue
		}
		d, err := parseNginxTime(t.val)
		if err != nil {
			return f, fmt.Errorf("%s: %w", t.name, err)
		}
		*t.dst = &d
	}
	var err error
	if f.BufferMem, err = y.Buffers.total("fastcgi_buffers"); err != nil {
		return f, err
	}
	if y.MaxTempFile != "" {
		n, err := parseSizeStr(y.MaxTempFile)
		if err != nil {
			return f, fmt.Errorf("fastcgi_max_temp_file_size: %w", err)
		}
		f.MaxTempFile = &n
	}
	if f.HideHeaders, err = headerNames("fastcgi_hide_header", y.HideHeaders); err != nil {
		return f, err
	}
	if f.PassHeaders, err = headerNames("fastcgi_pass_header", y.PassHeaders); err != nil {
		return f, err
	}
	for i, cv := range y.CacheValid {
		if cv == nil {
			return f, nullEntryError(fmt.Sprintf("fastcgi_cache_valid[%d]", i))
		}
		if cv.Time == "" {
			return f, fmt.Errorf("fastcgi_cache_valid[%d] needs a time", i)
		}
		v, err := cv.convert()
		if err != nil {
			return f, fmt.Errorf("fastcgi_cache_valid[%d]: %w", i, err)
		}
		f.CacheValids = append(f.CacheValids, v)
	}
	return f, nil
}

func sortedKeys(m map[string]yaml.Node) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func headerNames(field string, list []*string) ([]string, error) {
	var out []string
	for i, s := range list {
		if s == nil || *s == "" {
			return nil, nullEntryError(fmt.Sprintf("%s[%d]", field, i))
		}
		out = append(out, *s)
	}
	return out, nil
}
