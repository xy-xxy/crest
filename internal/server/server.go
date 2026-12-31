package server

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"crest/internal/cache"
	"crest/internal/config"
	"crest/internal/handler"
	"crest/internal/limiter"
	"crest/internal/logging"
	"crest/internal/stream"
	"crest/internal/upstream"
	"crest/internal/vars"
)

// Version is stamped by main; it feeds the Server header (server_tokens)
// and status displays.
var Version = "dev"

// Instance is a fully wired crest server: one AddrServer per listen address.
type Instance struct {
	Addrs []*AddrServer

	cfg           *config.Config
	opts          Options
	logRotate     logging.RotateOptions
	dryRun        bool
	errLog        *logging.ErrorLog
	defaultAccess logging.AccessLogger
	accessLogs    map[string]*logging.AccessLog
	reqLimiters   map[string]*limiter.ReqLimiter
	reqZoneKeys   map[string]*vars.Template
	connLimiters  map[string]*limiter.ConnLimiter
	connZoneKeys  map[string]*vars.Template
	caches        map[string]*cache.Cache
	streams       []*stream.Server
	maps          []compiledMap
	proxies       []http.Handler       // from handler.NewProxy; idle upstream conns closed on Shutdown
	fcgiIdle      *handler.FastCGIPool // fastcgi_keep_conn; nil when nothing uses it
	closers       []io.Closer          // closed as Shutdown begins

	// handoffMu guards what a reload moves between instances: sockets, and
	// which caches this instance owns (and so closes on Shutdown).
	handoffMu      sync.Mutex
	sockets        map[socketKey]*boundSocket // bound sockets this instance still owns
	prev           *Instance                  // set by NewReplacing until StartReplacing
	borrowedCaches map[string]bool            // zones reused from prev; owned once started

	started time.Time
	ready   atomic.Bool
	closed  atomic.Bool
}

func (i *Instance) Ready() bool { return i.ready.Load() && !i.closed.Load() }

// Stats is a snapshot of request counters since this instance started.
type Stats struct {
	Started time.Time
	Total   int64
	C2xx    int64 // includes 1xx
	C3xx    int64
	C4xx    int64
	C5xx    int64
}

// AddrStats is one listen address's counters, for per-port filtering.
type AddrStats struct {
	Addr  string
	Total int64
	C2xx  int64
	C3xx  int64
	C4xx  int64
	C5xx  int64
}

// Stats aggregates counters across all listen addresses.
func (i *Instance) Stats() Stats {
	s := Stats{Started: i.started}
	for _, a := range i.Addrs {
		s.Total += a.stTotal.Load()
		s.C2xx += a.st2xx.Load()
		s.C3xx += a.st3xx.Load()
		s.C4xx += a.st4xx.Load()
		s.C5xx += a.st5xx.Load()
	}
	return s
}

// StatsByAddr returns per-listen-address counters in listener order.
func (i *Instance) StatsByAddr() []AddrStats {
	out := make([]AddrStats, 0, len(i.Addrs))
	for _, a := range i.Addrs {
		out = append(out, AddrStats{
			Addr:  a.Addr,
			Total: a.stTotal.Load(),
			C2xx:  a.st2xx.Load(),
			C3xx:  a.st3xx.Load(),
			C4xx:  a.st4xx.Load(),
			C5xx:  a.st5xx.Load(),
		})
	}
	return out
}

// StreamAddrs lists the L4 listener addresses for status display.
func (i *Instance) StreamAddrs() []string {
	out := make([]string, 0, len(i.streams))
	for _, s := range i.streams {
		out = append(out, s.Addr())
	}
	return out
}

// Includes returns the sorted list of files pulled in via nginx include
// directives for this instance's configuration, if any.
func (i *Instance) Includes() []string {
	if i == nil || i.cfg == nil || len(i.cfg.Includes) == 0 {
		return nil
	}
	out := make([]string, len(i.cfg.Includes))
	copy(out, i.cfg.Includes)
	return out
}

// AddrServer dispatches requests on one listen address to its virtual hosts.
type AddrServer struct {
	Addr       string
	plainGroup *hostGroup
	sslGroup   *hostGroup
	inst       *Instance
	http       *http.Server
	view       *listenerView      // what http accepts from; closing it keeps the socket
	dual       *dualProtoListener // non-nil on mixed HTTP+HTTPS ports
	tlsConf    *tls.Config

	stTotal, st2xx, st3xx, st4xx, st5xx atomic.Int64 // atomic request counters
}

// Options configures runtime log routing. When set and the config does not
// specify its own paths, crest splits access records into success/fail logs
// and writes process/error messages to Console.
type Options struct {
	// LogDir is the directory for the default success.log / error.log split.
	// Empty disables the split (access logs go to stdout as before).
	LogDir string
	// Console receives process messages and the error log (typically a tee of
	// stderr and console.log). Nil keeps the error log on stderr.
	Console io.Writer
	// LogRotate optionally overrides cfg.LogRotate for file logs.
	LogRotate *logging.RotateOptions

	// dial replaces the dialer of proxy_pass in tests, which have no DNS names
	// of their own.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// ResolveLogRotate merges cfg's log_rotate settings with built-in defaults.
func ResolveLogRotate(lr *config.LogRotate) logging.RotateOptions {
	opts := logging.DefaultRotateOptions()
	if lr == nil {
		return opts
	}
	if lr.Off {
		return logging.RotateOptions{}
	}
	if lr.MaxSize != nil {
		opts.MaxSize = *lr.MaxSize
	}
	if lr.MaxBackups != nil {
		opts.MaxBackups = *lr.MaxBackups
	}
	if lr.MaxAge != nil {
		opts.MaxAge = *lr.MaxAge
	}
	return opts
}

func New(cfg *config.Config) (*Instance, error) {
	return NewWithOptions(cfg, Options{})
}

func NewWithOptions(cfg *config.Config, opts Options) (*Instance, error) {
	return NewReplacing(cfg, opts, nil)
}

// Validate runs a full build-level dry-run of cfg without creating any files
// or directories, opening log/cache handles, or binding sockets. It catches
// errors that syntax parsing cannot: invalid regexes, unknown zones or
// log_formats, bad allow/deny CIDRs, unreadable or mismatched SSL certs and
// htpasswd files, missing SSL certificates, and duplicate listen addresses.
func Validate(cfg *config.Config) error {
	inst, err := newInstance(cfg, Options{}, nil, true)
	if err != nil {
		return err
	}
	if _, err := inst.socketNeeds(); err != nil {
		return err
	}
	return nil
}

// NewReplacing builds an instance to start with StartReplacing(prev). Zones
// whose definition is unchanged keep prev's live state, as nginx keeps shared
// memory zones across a reload: the proxy_cache index and files, limit_req
// buckets, and limit_conn counts, which include requests prev is still
// draining. prev keeps owning its caches until StartReplacing succeeds, so a
// rejected reload leaves them intact. prev must not be shut down meanwhile.
func NewReplacing(cfg *config.Config, opts Options, prev *Instance) (*Instance, error) {
	return newInstance(cfg, opts, prev, false)
}

func newInstance(cfg *config.Config, opts Options, prev *Instance, dryRun bool) (*Instance, error) {
	h := cfg.HTTP
	errPath, errLevel := "", "error"
	if h != nil {
		errPath, errLevel = h.ErrorLog, h.ErrorLevel
	}
	level, ok := logging.ParseLevel(errLevel)
	if !ok {
		level = logging.LevelError
	}
	rot := ResolveLogRotate(cfg.LogRotate)
	if opts.LogRotate != nil {
		rot = *opts.LogRotate
	}
	var errLog *logging.ErrorLog
	var err error
	if dryRun {
		if err := checkLogFilePath("error_log", errPath); err != nil {
			return nil, err
		}
		errLog = logging.OpenErrorWriter(io.Discard, level)
	} else if isStderrPath(errPath) && opts.Console != nil {
		// Console is a tee of stderr and log/console.log, so an unset error_log
		// and an explicit "stderr" both belong there: writing to the bare stderr
		// of a detached process (a Windows service, a double-clicked exe) throws
		// the diagnostics away, and console.log is documented as the home for
		// runtime errors.
		errLog = logging.OpenErrorWriter(opts.Console, level)
	} else if errLog, err = logging.OpenErrorWithRotate(errPath, level, rot); err != nil {
		return nil, err
	}
	inst := &Instance{cfg: cfg, opts: opts, logRotate: rot, dryRun: dryRun, errLog: errLog, accessLogs: map[string]*logging.AccessLog{}, started: time.Now(), prev: prev}
	committed := false
	if !dryRun {
		defer func() {
			if !committed {
				inst.closeOwnedResources()
			}
		}()
	}
	if h != nil {
		if _, err := inst.setupHTTP(h); err != nil {
			return nil, err
		}
	}
	if cfg.Stream != nil {
		if err := inst.setupStream(cfg.Stream); err != nil {
			return nil, err
		}
	}
	committed = true
	return inst, nil
}

// isSpecialLogPath reports pseudo-paths that do not map to filesystem files.
func isSpecialLogPath(p string) bool {
	switch p {
	case "", "off", "-", "stdout", "stderr", "/dev/stdout", "/dev/stderr":
		return true
	}
	return false
}

// checkLogFilePath performs a read-only sanity check used during dry-run
// validation without creating files or directories.
func checkLogFilePath(kind, p string) error {
	if isSpecialLogPath(p) {
		return nil
	}
	if fi, err := os.Stat(p); err == nil && fi.IsDir() {
		return fmt.Errorf("%s %q is a directory", kind, p)
	}
	return nil
}

// closeOwnedResources releases log and cache handles opened during a failed
// newInstance call without touching caches borrowed from prev.
func (i *Instance) closeOwnedResources() {
	for _, al := range i.accessLogs {
		al.Close()
	}
	for name, c := range i.caches {
		if !i.borrowedCaches[name] {
			c.Close()
		}
	}
	if i.defaultAccess != nil {
		i.defaultAccess.Close()
	}
	i.errLog.Close()
}

// isStderrPath reports the error_log destinations that the console tee
// already covers.
func isStderrPath(p string) bool {
	switch p {
	case "", "stderr", "/dev/stderr":
		return true
	}
	return false
}

func (inst *Instance) setupHTTP(h *config.HTTP) (*Instance, error) {
	var err error
	inst.maps, err = compileMaps(h.Maps)
	if err != nil {
		return nil, err
	}
	if h.AccessLog != "off" {
		if inst.dryRun {
			if _, ok := inst.cfg.HTTP.LogFormats[h.AccessLogFormat]; !ok {
				return nil, fmt.Errorf("unknown log_format %q", h.AccessLogFormat)
			}
			if err := checkLogFilePath("access_log", h.AccessLog); err != nil {
				return nil, err
			}
		} else if h.AccessLog == "" && inst.opts.LogDir != "" {
			// no explicit access_log: split into success.log / error.log
			format, ok := inst.cfg.HTTP.LogFormats[h.AccessLogFormat]
			if !ok {
				return nil, fmt.Errorf("unknown log_format %q", h.AccessLogFormat)
			}
			sal, alErr := logging.OpenSplitWithRotate(
				filepath.Join(inst.opts.LogDir, "success.log"),
				filepath.Join(inst.opts.LogDir, "error.log"),
				format, inst.logRotate)
			if alErr != nil {
				return nil, alErr
			}
			inst.defaultAccess = sal
		} else {
			al, alErr := inst.openAccessLog(h.AccessLog, h.AccessLogFormat)
			if alErr != nil {
				return nil, alErr
			}
			inst.defaultAccess = al
		}
	}

	// Reported even if every server or location has rules of its own.
	if _, err := inst.newSubFilter(h.SubFilter); err != nil {
		return nil, err
	}

	pools := buildPools(h.Upstreams)

	inst.reqLimiters = map[string]*limiter.ReqLimiter{}
	inst.reqZoneKeys = map[string]*vars.Template{}
	for name, z := range h.LimitReqZones {
		l := inst.prev.keptReqZone(name, z)
		if l == nil {
			l = limiter.NewReq(z.Rate)
		}
		inst.reqLimiters[name] = l
		inst.reqZoneKeys[name] = vars.Parse(z.Key)
	}
	inst.connLimiters = map[string]*limiter.ConnLimiter{}
	inst.connZoneKeys = map[string]*vars.Template{}
	for name, z := range h.LimitConnZones {
		l := inst.prev.keptConnZone(name, z)
		if l == nil {
			l = limiter.NewConn()
		}
		inst.connLimiters[name] = l
		inst.connZoneKeys[name] = vars.Parse(z.Key)
	}
	inst.caches = map[string]*cache.Cache{}
	for name, dir := range h.CachePaths {
		if inst.dryRun {
			if fi, err := os.Stat(dir); err == nil && !fi.IsDir() {
				return nil, fmt.Errorf("proxy_cache_path %q: exists and is not a directory", dir)
			}
			// Register a sentinel so proxy_cache zone references validate
			// without creating the directory on disk.
			inst.caches[name] = &cache.Cache{}
			continue
		}
		if c := inst.prev.keptCache(name, dir); c != nil {
			inst.caches[name] = c
			if inst.borrowedCaches == nil {
				inst.borrowedCaches = map[string]bool{}
			}
			inst.borrowedCaches[name] = true
			continue
		}
		c, err := cache.Open(dir)
		if err != nil {
			return nil, fmt.Errorf("proxy_cache_path %q: %w", dir, err)
		}
		inst.caches[name] = c
	}
	type addrGroup struct {
		addr       string
		plainGroup *hostGroup
		sslGroup   *hostGroup
	}
	groups := map[socketKey]*addrGroup{}
	for _, sv := range h.Servers {
		v, err := inst.buildVHost(sv, pools)
		if err != nil {
			return nil, fmt.Errorf("server (line %d): %w", sv.Line, err)
		}
		for _, ln := range sv.Listens {
			key := addrKey(listenNetwork(ln.Addr), ln.Addr)
			ag := groups[key]
			if ag == nil {
				ag = &addrGroup{addr: ln.Addr}
				groups[key] = ag
			}
			var g *hostGroup
			if ln.SSL {
				if ag.sslGroup == nil {
					ag.sslGroup = &hostGroup{}
				}
				g = ag.sslGroup
			} else {
				if ag.plainGroup == nil {
					ag.plainGroup = &hostGroup{}
				}
				g = ag.plainGroup
			}
			addVHostToGroup(g, v, ln.Default)
		}
	}
	ordered := make([]*addrGroup, 0, len(groups))
	for _, ag := range groups {
		ordered = append(ordered, ag)
	}
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].addr < ordered[j].addr
	})
	for _, ag := range ordered {
		if ag.plainGroup != nil && ag.plainGroup.def == nil {
			ag.plainGroup.def = ag.plainGroup.vhosts[0]
		}
		if ag.sslGroup != nil && ag.sslGroup.def == nil {
			ag.sslGroup.def = ag.sslGroup.vhosts[0]
		}
		a := &AddrServer{
			Addr:       ag.addr,
			plainGroup: ag.plainGroup,
			sslGroup:   ag.sslGroup,
			inst:       inst,
		}
		if ag.sslGroup != nil {
			sslGroup := ag.sslGroup
			for _, v := range sslGroup.vhosts {
				if v.cert == nil {
					return nil, fmt.Errorf("listen %s: server (line %d) has no ssl_certificate", ag.addr, v.cfg.Line)
				}
			}
			// ssl_protocols：默认 server 优先，其次 http 层；未配置则 1.2+
			minV, maxV := uint16(tls.VersionTLS12), uint16(0)
			prots := sslGroup.def.cfg.SSLProtocols
			if len(prots) == 0 {
				prots = h.SSLProtocols
			}
			if len(prots) > 0 {
				minV, maxV = 0xffff, 0
				for _, p := range prots {
					v := config.SSLProtocolVersions[p]
					if v < minV {
						minV = v
					}
					if v > maxV {
						maxV = v
					}
				}
			}
			a.tlsConf = &tls.Config{
				// TLS 1.0/1.1 已被 RFC 8996 弃用；默认最低 1.2
				MinVersion: minV,
				MaxVersion: maxV,
				NextProtos: []string{"h2", "http/1.1"},
				GetCertificate: func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
					if v := sslGroup.match(chi.ServerName); v != nil && v.cert != nil {
						return v.cert, nil
					}
					return sslGroup.def.cert, nil
				},
			}
		}
		inst.Addrs = append(inst.Addrs, a)
	}
	return inst, nil
}

func addVHostToGroup(g *hostGroup, v *vhost, isDefault bool) {
	exists := false
	for _, existing := range g.vhosts {
		if existing == v {
			exists = true
			break
		}
	}
	if !exists {
		g.vhosts = append(g.vhosts, v)
	}
	if isDefault && g.def == nil {
		g.def = v
	}
}

func (i *Instance) buildVHost(sv *config.Server, pools map[string]upstream.Pool) (*vhost, error) {
	h := i.cfg.HTTP
	root := sv.Root
	if root == "" {
		root = h.Root
	}
	index := sv.Index
	if len(index) == 0 {
		index = h.Index
	}
	if len(index) == 0 {
		index = []string{"index.html"}
	}

	sub, err := i.newSubFilter(sv.SubFilter.Inherit(h.SubFilter))
	if err != nil {
		return nil, err
	}

	v := &vhost{cfg: sv, serverName: primaryServerName(sv)}
	var routes []*route
	hasPlainRoot := false
	for _, loc := range sv.Locations {
		rt, err := i.buildRoute(v, loc, pools, root, index)
		if err != nil {
			return nil, err
		}
		if loc.Modifier == "" && loc.Pattern == "/" {
			hasPlainRoot = true
		}
		routes = append(routes, rt)
	}
	if !hasPlainRoot {
		// nginx serves unmatched requests from the server context
		st := &handler.Static{Root: root, Prefix: "/", Index: index, Autoindex: boolOr(sv.Autoindex, i.cfg.HTTP.Autoindex), GzipStatic: boolOr(sv.GzipStatic, i.cfg.HTTP.GzipStatic), ErrLog: i.errLog}
		hd := wrapErrorOrigin(st, false, false)
		hd = handler.WrapSubFilter(hd, sub)
		hd = handler.WrapGzip(hd, resolveGzip(i.cfg.HTTP.Gzip, sv.Gzip, config.GzipSettings{}))
		hd = wrapAddHeaders(hd, pickHeaders(i.cfg.HTTP.AddHeaders, sv.AddHeaders, nil))
		hd = wrapExpires(hd, resolveExpires(i.cfg.HTTP.Expires, sv.Expires, nil))
		if rate, after := resolveRate(i.cfg.HTTP, sv, nil); rate > 0 {
			hd = handler.WrapLimitRate(hd, rate, after)
		}
		lv, err := newLocationVars(nil, st, "")
		if err != nil {
			return nil, err
		}
		rt := &route{pattern: "/", static: st, vars: lv}
		hd = &indexRedirect{inst: i, v: v, rt: rt, content: hd}
		hd, err = i.wrapLimits(hd, sv, nil, nil)
		if err != nil {
			return nil, err
		}
		if n := resolveMaxBody(i.cfg.HTTP, sv, nil); n > 0 {
			hd = wrapBodyLimit(hd, n)
		}
		if len(sv.ValidReferers) > 0 {
			if hd, err = i.wrapValidReferers(hd, sv.ValidReferers, sv.ServerNames); err != nil {
				return nil, err
			}
		}
		if hd, err = i.applyPolicies(hd, sv, nil); err != nil {
			return nil, err
		}
		rt.handler = hd
		routes = append(routes, rt)
	}
	locs, err := newLocationSet(routes)
	if err != nil {
		return nil, err
	}
	names, err := buildNameMatchers(sv.ServerNames)
	if err != nil {
		return nil, err
	}
	v.locs, v.names = locs, names
	v.serverHeader = serverHeaderValue(h.ServerTokens, sv.ServerTokens)
	v.blockActuator = resolveBlockActuator(h.BlockActuator, sv.BlockActuator)
	v.realIP = resolveRealIP(sv.RealIP, h.RealIP)
	v.rewrites, err = compileRewrites(sv.Rewrites)
	if err != nil {
		return nil, err
	}
	if len(sv.ErrorPages) > 0 {
		v.errorPages = map[int]string{}
		for _, ep := range sv.ErrorPages {
			for _, c := range ep.Codes {
				v.errorPages[c] = ep.URI
			}
		}
	}
	if sv.SSLCert != "" || sv.SSLKey != "" {
		if sv.SSLCert == "" || sv.SSLKey == "" {
			return nil, fmt.Errorf("both ssl_certificate and ssl_certificate_key are required")
		}
		cert, err := tls.LoadX509KeyPair(sv.SSLCert, sv.SSLKey)
		if err != nil {
			return nil, fmt.Errorf("loading ssl certificate: %w", err)
		}
		v.cert = &cert
	}
	switch sv.AccessLog {
	case "":
	case "off":
		v.accessSet = true
	default:
		format := sv.AccessLogFormat
		if format == "" {
			format = h.AccessLogFormat
		}
		al, err := i.openAccessLog(sv.AccessLog, format)
		if err != nil {
			return nil, err
		}
		v.accessSet = true
		v.accessLog = al
	}
	return v, nil
}

// buildRoute assembles the full middleware chain of one of v's locations.
func (i *Instance) buildRoute(v *vhost, loc *config.Location, pools map[string]upstream.Pool, root string, index []string) (*route, error) {
	sv := v.cfg
	fc := loc.FastCGI.Inherit(sv.FastCGI).Inherit(i.cfg.HTTP.FastCGI)
	files := i.newStatic(loc, sv, root, index)
	lv, err := newLocationVars(loc, files, fc.Index)
	if err != nil {
		return nil, fmt.Errorf("location %q (line %d): %w", loc.Pattern, loc.Line, err)
	}
	sub, err := i.newSubFilter(loc.SubFilter.Inherit(sv.SubFilter).Inherit(i.cfg.HTTP.SubFilter))
	if err != nil {
		return nil, fmt.Errorf("location %q (line %d): %w", loc.Pattern, loc.Line, err)
	}
	hd, st, err := i.buildHandler(loc, sv, fc, pools, files, lv, sub != nil)
	if err != nil {
		return nil, fmt.Errorf("location %q (line %d): %w", loc.Pattern, loc.Line, err)
	}
	proxy := hd // without what is wrapped around it below
	// return wins over both in buildHandler
	proxied := loc.ProxyPass != "" && loc.ReturnCode == 0
	fastcgi := loc.FastCGIPass != "" && loc.ReturnCode == 0
	rt := &route{pattern: loc.Pattern, modifier: loc.Modifier, static: st, vars: lv, fastcgi: fastcgi}
	rt.restricted = len(loc.Access) > 0 || len(loc.ValidReferers) > 0 ||
		loc.Auth != nil && loc.Auth.Realm != "" && loc.Auth.Realm != "off"
	rt.rewrites, err = compileRewrites(loc.Rewrites)
	if err != nil {
		return nil, fmt.Errorf("location %q: %w", loc.Pattern, err)
	}
	if len(loc.TryFiles) > 0 {
		if st == nil {
			i.errLog.Logf(logging.LevelWarn,
				"location %q (line %d): try_files needs a static context, ignored", loc.Pattern, loc.Line)
		} else {
			for _, tf := range loc.TryFiles {
				rt.tryFiles = append(rt.tryFiles, vars.Parse(tf))
			}
		}
	}
	if loc.ProxyPass != "" {
		// Innermost wrapper around the proxy: the upstream body is drained at
		// full speed into the buffer, so the backend connection is released
		// without waiting for a slow client. Everything outside (cache, gzip,
		// add_header) then acts on the drained stream.
		h := i.cfg.HTTP
		if bo, on := i.bufferOptions(
			[]*bool{loc.ProxyBuffering, sv.ProxyBuffering, h.ProxyBuffering},
			[]*int64{loc.ProxyBufferMem, sv.ProxyBufferMem, h.ProxyBufferMem},
			[]*int64{loc.ProxyMaxTempFile, sv.ProxyMaxTempFile, h.ProxyMaxTempFile}); on {
			hd = handler.WrapProxyBuffering(hd, bo)
		}
		name := loc.ProxyCache
		if name == "" {
			name = sv.ProxyCache
		}
		if name != "" && name != "off" {
			c := i.caches[name]
			if c == nil {
				return nil, fmt.Errorf("location %q: unknown proxy_cache zone %q", loc.Pattern, name)
			}
			valids := loc.CacheValids
			if len(valids) == 0 {
				valids = sv.CacheValids
			}
			hd = handler.WrapProxyCache(hd, c, convertValids(valids), proxy)
		}
	}
	intercept := boolOr(loc.ProxyInterceptErrors, sv.ProxyInterceptErrors, i.cfg.HTTP.ProxyInterceptErrors)
	if fastcgi {
		if bo, on := i.bufferOptions([]*bool{fc.Buffering}, []*int64{fc.BufferMem}, []*int64{fc.MaxTempFile}); on {
			hd = handler.WrapProxyBuffering(hd, bo)
		}
		if fc.Cache != "" && fc.Cache != "off" {
			c := i.caches[fc.Cache]
			if c == nil {
				return nil, fmt.Errorf("location %q: unknown fastcgi_cache zone %q", loc.Pattern, fc.Cache)
			}
			hd = handler.WrapFastCGICache(hd, c, convertValids(fc.CacheValids))
		}
		intercept = boolOr(fc.InterceptErrors)
	}
	hd = wrapErrorOrigin(hd, proxied || fastcgi, intercept)
	hd = handler.WrapSubFilter(hd, sub)
	hd = handler.WrapGzip(hd, resolveGzip(i.cfg.HTTP.Gzip, sv.Gzip, loc.Gzip))
	hd = wrapAddHeaders(hd, pickHeaders(i.cfg.HTTP.AddHeaders, sv.AddHeaders, loc.AddHeaders))
	hd = wrapExpires(hd, resolveExpires(i.cfg.HTTP.Expires, sv.Expires, loc.Expires))
	if rate, after := resolveRate(i.cfg.HTTP, sv, loc); rate > 0 {
		hd = handler.WrapLimitRate(hd, rate, after)
	}
	if st != nil && !fastcgi {
		hd = &indexRedirect{inst: i, v: v, rt: rt, content: hd}
	}
	if len(rt.tryFiles) > 0 {
		hd = &tryFiles{inst: i, v: v, rt: rt, content: hd}
	}
	hd, err = i.wrapLimits(hd, sv, loc.LimitReq, loc.LimitConn)
	if err != nil {
		return nil, fmt.Errorf("location %q: %w", loc.Pattern, err)
	}
	if n := resolveMaxBody(i.cfg.HTTP, sv, loc); n > 0 {
		hd = wrapBodyLimit(hd, n)
	}
	if refs := firstReferers(loc.ValidReferers, sv.ValidReferers); len(refs) > 0 {
		if hd, err = i.wrapValidReferers(hd, refs, sv.ServerNames); err != nil {
			return nil, fmt.Errorf("location %q: %w", loc.Pattern, err)
		}
	}
	if hd, err = i.applyPolicies(hd, sv, loc); err != nil {
		return nil, fmt.Errorf("location %q: %w", loc.Pattern, err)
	}
	if !loc.RealIP.IsZero() {
		// outermost, so that every policy of the location sees the new address
		hd = wrapRealIP(hd, resolveRealIP(loc.RealIP, sv.RealIP, i.cfg.HTTP.RealIP))
	}
	rt.handler = hd
	return rt, nil
}

// bufferOptions resolves proxy_buffering or fastcgi_buffering and its sizes,
// each given innermost scope first. nginx defaults it on, and so does crest: the
// drain forwards data as soon as it arrives, so buffering costs incremental
// responses nothing.
func (i *Instance) bufferOptions(buffering []*bool, mem, maxTemp []*int64) (handler.BufferOptions, bool) {
	for _, v := range buffering {
		if v != nil {
			if !*v {
				return handler.BufferOptions{}, false
			}
			break
		}
	}
	opts := handler.BufferOptions{ErrLog: i.errLog}
	for _, v := range mem {
		if v != nil {
			opts.MemLimit = *v
			break
		}
	}
	for _, v := range maxTemp {
		if v != nil {
			// a maximum of 0 disables the spill; the option uses a negative
			// value for that so 0 can mean "unset"
			if *v == 0 {
				opts.MaxTempFile = -1
			} else {
				opts.MaxTempFile = *v
			}
			break
		}
	}
	return opts, true
}

// resolveRate returns the nearest limit_rate / limit_rate_after (bytes/sec).
func resolveRate(h *config.HTTP, sv *config.Server, loc *config.Location) (rate, after int64) {
	pick := func(vals ...*int64) int64 {
		var out int64
		for _, v := range vals {
			if v != nil {
				out = *v
			}
		}
		return out
	}
	if loc != nil {
		return pick(h.LimitRate, sv.LimitRate, loc.LimitRate),
			pick(h.LimitRateAfter, sv.LimitRateAfter, loc.LimitRateAfter)
	}
	return pick(h.LimitRate, sv.LimitRate), pick(h.LimitRateAfter, sv.LimitRateAfter)
}

// firstReferers returns the location list if set, else the server list
// (valid_referers does not merge across scopes in nginx).
func firstReferers(loc, sv []string) []string {
	if len(loc) > 0 {
		return loc
	}
	return sv
}

// applyPolicies applies auth_basic and allow/deny, resolving location-over-
// server inheritance. These run outermost so denied requests skip the body.
func (i *Instance) applyPolicies(h http.Handler, sv *config.Server, loc *config.Location) (http.Handler, error) {
	auth := sv.Auth
	access := sv.Access
	if loc != nil {
		if loc.Auth != nil {
			auth = loc.Auth
		}
		if len(loc.Access) > 0 {
			access = loc.Access
		}
	}
	var err error
	if h, err = i.wrapAuth(h, auth); err != nil {
		return nil, err
	}
	if h, err = i.wrapAccess(h, access); err != nil {
		return nil, err
	}
	return h, nil
}

// buildHandler returns the terminal handler of a location, and its file mapping
// if it has one: files itself, or nil for return and proxy_pass. plainBody keeps
// the backend from compressing its response.
func (i *Instance) buildHandler(loc *config.Location, sv *config.Server, fc config.FastCGI, pools map[string]upstream.Pool, files *handler.Static, lv *vars.Location, plainBody bool) (http.Handler, *handler.Static, error) {
	if loc.ReturnCode != 0 {
		var arg *vars.Template
		if loc.ReturnArg != "" {
			arg = vars.Parse(loc.ReturnArg)
		}
		return &returnHandler{code: loc.ReturnCode, arg: arg}, nil, nil
	}
	if loc.ProxyPass != "" {
		prefix := ""
		if loc.Modifier == "" || loc.Modifier == "^~" || loc.Modifier == "=" {
			prefix = loc.Pattern
		}
		headers := make([]handler.HeaderPair, 0, len(loc.ProxyHeaders))
		for _, ph := range loc.ProxyHeaders {
			headers = append(headers, handler.HeaderPair{Name: ph.Name, Value: vars.Parse(ph.Value)})
		}
		cookies := make([]handler.CookieRewrite, 0, len(loc.CookiePaths))
		for _, cp := range loc.CookiePaths {
			cookies = append(cookies, handler.CookieRewrite{From: cp.From, To: cp.To})
		}
		redirects := make([]handler.RedirectRewrite, 0, len(loc.ProxyRedirects))
		for _, pr := range loc.ProxyRedirects {
			redirects = append(redirects, handler.RedirectRewrite{From: pr.From, To: pr.To})
		}
		opts := handler.ProxyOptions{
			Prefix: prefix, Headers: headers, Cookies: cookies,
			Redirects: redirects, HideHeaders: loc.HideHeaders, PassHeaders: loc.PassHeaders,
			NormalizePath: normalizeMatchPath, Dial: i.opts.dial, PlainBody: plainBody,
		}
		// upstream keepalive → backend idle-connection pool size
		if strings.Contains(loc.ProxyPass, "$") {
			opts.PoolKeepalive = map[string]int{}
			for name, up := range i.cfg.HTTP.Upstreams {
				opts.PoolKeepalive[name] = up.Keepalive
			}
		} else if u, err := url.Parse(loc.ProxyPass); err == nil && u.Port() == "" {
			if up := i.cfg.HTTP.Upstreams[u.Hostname()]; up != nil {
				opts.Keepalive = up.Keepalive
			}
		}
		if t := durOr(loc.ProxyConnectTimeout, sv.ProxyConnectTimeout, i.cfg.HTTP.ProxyConnectTimeout); t > 0 {
			opts.ConnectTimeout = t
		}
		if t := durOr(loc.ProxyReadTimeout, sv.ProxyReadTimeout, i.cfg.HTTP.ProxyReadTimeout); t > 0 {
			opts.ReadTimeout = t
		}
		if t := durOr(loc.ProxySendTimeout, sv.ProxySendTimeout, i.cfg.HTTP.ProxySendTimeout); t > 0 {
			opts.SendTimeout = t
		}
		// proxy_ssl_verify: default off (like nginx); nearest scope wins
		opts.SSLVerify = boolOr(loc.ProxySSLVerify, sv.ProxySSLVerify, i.cfg.HTTP.ProxySSLVerify)
		h, err := handler.NewProxy(loc.ProxyPass, opts, pools, i.errLog)
		if err == nil {
			i.proxies = append(i.proxies, h)
		}
		return h, nil, err
	}
	if loc.FastCGIPass != "" {
		h, err := i.newFastCGI(loc, sv, fc, pools, files, lv, plainBody)
		if files.Root == "" && files.Alias == "" {
			files = nil // nothing try_files could check
		}
		return h, files, err
	}
	return files, files, nil
}

// newStatic resolves the location's file mapping and static settings.
func (i *Instance) newStatic(loc *config.Location, sv *config.Server, root string, index []string) *handler.Static {
	r := loc.Root
	if r == "" {
		r = root
	}
	idx := loc.Index
	if len(idx) == 0 {
		idx = index
	}
	ai := boolOr(loc.Autoindex, sv.Autoindex, i.cfg.HTTP.Autoindex)
	gzs := boolOr(loc.GzipStatic, sv.GzipStatic, i.cfg.HTTP.GzipStatic)
	return &handler.Static{Root: r, Alias: loc.Alias, Prefix: loc.Pattern, Index: idx, Autoindex: ai, GzipStatic: gzs, ErrLog: i.errLog}
}

func boolOr(vals ...*bool) bool {
	for _, v := range vals {
		if v != nil {
			return *v
		}
	}
	return false
}

func durOr(vals ...*time.Duration) time.Duration {
	for _, v := range vals {
		if v != nil {
			return *v
		}
	}
	return 0
}

// resolveExpires picks the nearest expires setting (http < server < location).
func resolveExpires(levels ...*config.Expires) *config.Expires {
	var out *config.Expires
	for _, e := range levels {
		if e != nil {
			out = e
		}
	}
	return out
}

// serverHeaderValue resolves server_tokens: on (default) exposes the version.
func serverHeaderValue(levels ...*bool) string {
	tokens := true
	for _, b := range levels {
		if b != nil {
			tokens = *b
		}
	}
	if tokens {
		return "crest/" + Version
	}
	return "crest"
}

func resolveMaxBody(h *config.HTTP, sv *config.Server, loc *config.Location) int64 {
	v := h.ClientMaxBody
	if sv.ClientMaxBody != nil {
		v = sv.ClientMaxBody
	}
	if loc != nil && loc.ClientMaxBody != nil {
		v = loc.ClientMaxBody
	}
	if v == nil {
		return 0 // 0 = unlimited, like nginx
	}
	return *v
}

func wrapBodyLimit(h http.Handler, max int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > max {
			http.Error(w, "413 Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		// chunked bodies have no Content-Length; enforce while reading
		r.Body = &limitedBody{http.MaxBytesReader(w, r.Body, max), r.Body}
		h.ServeHTTP(w, r)
	})
}

// limitedBody is a request body under a location's client_max_body_size.
type limitedBody struct {
	io.ReadCloser
	whole io.ReadCloser
}

// liftBodyLimit is called when a request leaves its location: as in nginx, what is
// read from then on is only subject to the limit of the location that reads it.
func liftBodyLimit(r *http.Request) {
	if b, ok := r.Body.(*limitedBody); ok {
		r.Body = b.whole
	}
}

func buildPools(ups map[string]*config.Upstream) map[string]upstream.Pool {
	pools := map[string]upstream.Pool{}
	for name, up := range ups {
		bs := make([]*upstream.Backend, 0, len(up.Servers))
		for _, s := range up.Servers {
			bs = append(bs, &upstream.Backend{
				Addr: s.Addr, Weight: s.Weight, MaxFails: s.MaxFails,
				FailTimeout: s.FailTimeout, Backup: s.Backup, Down: s.Down,
			})
		}
		switch up.Balancer {
		case "least_conn":
			pools[name] = upstream.NewLeastConn(bs)
		case "ip_hash":
			pools[name] = upstream.NewIPHash(bs)
		default:
			pools[name] = upstream.NewRoundRobin(bs)
		}
	}
	return pools
}

func (inst *Instance) setupStream(st *config.Stream) error {
	pools := buildPools(st.Upstreams)
	for _, ss := range st.Servers {
		srv, err := stream.NewServer(ss, pools, inst.errLog)
		if err != nil {
			return err
		}
		inst.streams = append(inst.streams, srv)
	}
	return nil
}

// wrapLimits applies limit_req and limit_conn, letting a location override
// its server's setting like nginx directive inheritance.
func (i *Instance) wrapLimits(h http.Handler, sv *config.Server, lr *config.LimitReqUse, lc *config.LimitConnUse) (http.Handler, error) {
	if lr == nil {
		lr = sv.LimitReq
	}
	if lc == nil {
		lc = sv.LimitConn
	}
	var err error
	if lr != nil {
		if h, err = i.wrapLimitReq(h, lr); err != nil {
			return nil, err
		}
	}
	if lc != nil {
		if h, err = i.wrapLimitConn(h, lc); err != nil {
			return nil, err
		}
	}
	return h, nil
}

func convertValids(vs []config.CacheValid) []handler.CacheValid {
	out := make([]handler.CacheValid, 0, len(vs))
	for _, v := range vs {
		codes := map[int]bool{}
		for _, c := range v.Codes {
			codes[c] = true
		}
		out = append(out, handler.CacheValid{Codes: codes, TTL: v.TTL})
	}
	return out
}

// resolveGzip merges http < server < location settings; nil means disabled.
func resolveGzip(h, s, l config.GzipSettings) *handler.GzipConfig {
	on := false
	for _, g := range []config.GzipSettings{h, s, l} {
		if g.On != nil {
			on = *g.On
		}
	}
	if !on {
		return nil
	}
	cfg := &handler.GzipConfig{MinLength: 20, Level: gzip.DefaultCompression, Types: map[string]bool{}}
	types := h.Types
	if len(s.Types) > 0 {
		types = s.Types
	}
	if len(l.Types) > 0 {
		types = l.Types
	}
	for _, t := range types {
		cfg.Types[t] = true
	}
	for _, g := range []config.GzipSettings{h, s, l} {
		if g.MinLength != nil {
			cfg.MinLength = *g.MinLength
		}
		if g.Level != nil {
			cfg.Level = *g.Level
		}
	}
	return cfg
}

// newSubFilter compiles the replacements of a scope; nil without any.
func (i *Instance) newSubFilter(sf config.SubFilter) (*handler.SubFilterConfig, error) {
	if len(sf.Rules) == 0 {
		return nil, nil
	}
	cfg := &handler.SubFilterConfig{LastModified: boolOr(sf.LastModified), Types: map[string]bool{}, ErrLog: i.errLog}
	for _, t := range sf.Types {
		cfg.Types[strings.ToLower(t)] = true
	}
	for _, r := range sf.Rules {
		once := sf.Once == nil || *sf.Once
		if r.Once != nil {
			once = *r.Once
		}
		rule, err := handler.NewSubRule(r.From, r.To, r.Regex, r.IgnoreCase, once)
		if err != nil {
			return nil, fmt.Errorf("sub_filter (line %d): %w", r.Line, err)
		}
		cfg.Rules = append(cfg.Rules, rule)
	}
	return cfg, nil
}

func (i *Instance) openAccessLog(path, formatName string) (*logging.AccessLog, error) {
	format, ok := i.cfg.HTTP.LogFormats[formatName]
	if !ok {
		return nil, fmt.Errorf("unknown log_format %q", formatName)
	}
	if i.dryRun {
		if err := checkLogFilePath("access_log", path); err != nil {
			return nil, err
		}
		return nil, nil
	}
	key := path + "\x00" + formatName
	if al, ok := i.accessLogs[key]; ok {
		return al, nil
	}
	al, err := logging.OpenAccessWithRotate(path, format, i.logRotate)
	if err != nil {
		return nil, err
	}
	i.accessLogs[key] = al
	return al, nil
}

func (a *AddrServer) selectGroup(r *http.Request) *hostGroup {
	if r.TLS != nil {
		if a.sslGroup != nil {
			return a.sslGroup
		}
		return a.plainGroup
	}
	if a.plainGroup != nil {
		return a.plainGroup
	}
	return a.sslGroup
}

func (a *AddrServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rw := &respWriter{ResponseWriter: w}
	if len(a.inst.maps) > 0 {
		r = vars.WithExtras(r, func(name string) ([]vars.Piece, bool) { return a.inst.lookupMap(name, r) })
	} else {
		r = vars.WithExtras(r, nil)
	}
	vars.SetClient(r, w)
	var v *vhost
	if g := a.selectGroup(r); g != nil {
		var re *regexp.Regexp
		var groups []string
		v, re, groups = g.find(r.Host)
		vars.SetCaptures(r, re, groups)
	}
	var protectActuator bool
	var realip *realIP
	if v != nil {
		vars.SetServerName(r, v.serverName)
		rw.serverHeader = v.serverHeader
		protectActuator = v.blockActuator
		realip = v.realIP
	} else {
		rw.serverHeader = serverHeaderValue(a.inst.cfg.HTTP.ServerTokens)
		protectActuator = resolveBlockActuator(a.inst.cfg.HTTP.BlockActuator, nil)
		realip = resolveRealIP(a.inst.cfg.HTTP.RealIP)
	}
	realip.apply(r) // before anything reads the client address
	switch {
	case protectActuator && blockActuator(rw, r):
		// Keep denied requests in the normal statistics and access-log path.
	case v == nil:
		writeErrorPage(rw, r, http.StatusNotFound, rw.serverHeader)
	default:
		ew := &errorPageWriter{ResponseWriter: rw, pages: v.errorPages}
		a.dispatch(v, ew, r)
		if code := ew.intercepted; code != 0 {
			a.serveErrorPage(v, rw, r, code)
		}
	}

	status := rw.status
	if status == 0 {
		status = http.StatusOK
	}
	a.stTotal.Add(1)
	switch {
	case status < 300:
		a.st2xx.Add(1)
	case status < 400:
		a.st3xx.Add(1)
	case status < 500:
		a.st4xx.Add(1)
	default:
		a.st5xx.Add(1)
	}
	al := a.inst.defaultAccess
	if v != nil && v.accessSet {
		al = v.accessLog
	}
	if al == nil {
		return // access logging disabled at this scope
	}
	user := ""
	if u, _, ok := r.BasicAuth(); ok {
		user = u
	}
	al.Log(logging.AccessRecord{
		RemoteAddr:   hostOnly(r.RemoteAddr),
		User:         user,
		Time:         time.Now(),
		Request:      r.Method + " " + r.RequestURI + " " + r.Proto,
		Status:       status,
		BodyBytes:    rw.bytes,
		Referer:      r.Referer(),
		UserAgent:    r.UserAgent(),
		Host:         hostOnly(r.Host),
		Duration:     time.Since(start),
		UpstreamAddr: vars.UpstreamAddr(r),
		Extra: func(name string) (string, bool) {
			// request-side vars (map targets, $arg_*, $http_*, $uri, …)
			return vars.Value(r, name), true
		},
	})
}

// dispatch runs the nginx request phases: server rewrites, then the location
// loop of serveLocation.
func (a *AddrServer) dispatch(v *vhost, w http.ResponseWriter, r *http.Request) {
	if applyRewrites(v.rewrites, w, r) == rwDone {
		return
	}
	a.inst.serveLocation(v, w, r)
}

// maxLocationCycles bounds the location lookups of one request.
const maxLocationCycles = 10

// serveLocation runs a bounded loop of location match → location rewrites →
// handler, where "last" rewrites re-enter location matching. tryFiles and
// indexRedirect call it again from inside a handler; the bound covers all of a
// request's lookups.
func (i *Instance) serveLocation(v *vhost, w http.ResponseWriter, r *http.Request) {
	liftBodyLimit(r)
	for vars.CountRedirect(r) <= maxLocationCycles {
		if v.blockActuator && blockActuator(w, r) {
			return
		}
		rt, groups := v.locs.find(r.URL.Path)
		if rt == nil {
			http.NotFound(w, r)
			return
		}
		vars.SetLocation(r, rt.vars)
		vars.SetLocationCaptures(r, rt.re, groups)
		switch applyRewrites(rt.rewrites, w, r) {
		case rwDone:
			return
		case rwChanged:
			continue
		}
		if v.blockActuator && blockActuator(w, r) {
			return
		}
		rt.handler.ServeHTTP(w, r)
		return
	}
	i.redirectCycle(w, r)
}

// serveNamed continues a request in the named location a try_files refers to,
// with the captures of the location it comes from.
func (i *Instance) serveNamed(v *vhost, name string, w http.ResponseWriter, r *http.Request) {
	rt := v.locs.named[name]
	if rt == nil {
		i.errLog.Logf(logging.LevelError, "try_files references unknown named location %q", name)
		http.Error(w, "500 Internal Server Error", http.StatusInternalServerError)
		return
	}
	if vars.CountRedirect(r) > maxLocationCycles {
		i.redirectCycle(w, r)
		return
	}
	liftBodyLimit(r)
	vars.SetLocation(r, rt.vars)
	// "location @app { rewrite ^ /index.php last; }"
	switch applyRewrites(rt.rewrites, w, r) {
	case rwDone:
		return
	case rwChanged:
		i.serveLocation(v, w, r)
		return
	}
	if v.blockActuator && blockActuator(w, r) {
		return
	}
	rt.handler.ServeHTTP(w, r)
}

func (i *Instance) redirectCycle(w http.ResponseWriter, r *http.Request) {
	i.errLog.Logf(logging.LevelError, "rewrite or internal redirection cycle for %q", r.RequestURI)
	http.Error(w, "500 Internal Server Error", http.StatusInternalServerError)
}

type errorPageKey struct{}

// isErrorPage reports whether r asks for an error_page. Such a request must not
// go through try_files: a missing page is replaced by the built-in one, not by the
// front controller of the application that may just have failed.
func isErrorPage(r *http.Request) bool { return r.Context().Value(errorPageKey{}) != nil }

// serveErrorPage answers an intercepted error: with its error_page if one is
// configured and can be served, otherwise with the built-in page. The status
// stays the original one either way.
func (a *AddrServer) serveErrorPage(v *vhost, w http.ResponseWriter, r *http.Request, code int) {
	uri := v.errorPages[code]
	if uri == "" {
		writeErrorPage(w, r, code, v.serverHeader)
		return
	}
	// nginx builds the error page as a fresh response: the replaced one's
	// Content-Type would make an HTML page render as source.
	h := w.Header()
	staged := h.Clone()
	clearForErrorPage(h, code)

	r2 := r.Clone(context.WithValue(r.Context(), errorPageKey{}, true))
	r2.URL.Path = uri
	r2.URL.RawQuery = ""
	r2.RequestURI = uri
	if r2.Method != http.MethodHead {
		// like nginx; a failed POST would otherwise get a 405 from a static page
		r2.Method = http.MethodGet
		r2.Body, r2.ContentLength, r2.TransferEncoding = http.NoBody, 0, nil
	}
	// These were about the original URI. Applied to the page they would turn it
	// into a bodyless 304 or a fragment.
	for _, k := range []string{"If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range", "Range"} {
		r2.Header.Del(k)
	}
	if v.blockActuator && blockActuator(w, r2) {
		return
	}
	if rt, groups := v.locs.find(uri); rt != nil {
		ew := &errorPageWriter{ResponseWriter: &statusOverrideWriter{ResponseWriter: w, code: code}}
		vars.SetLocation(r2, nil) // forget what the original URI was split into
		vars.SetLocation(r2, rt.vars)
		vars.SetLocationCaptures(r2, rt.re, groups)
		rt.handler.ServeHTTP(ew, r2)
		if ew.intercepted == 0 {
			return
		}
	}
	// The page is missing or failed itself. Answer as if none were configured,
	// without trying its status's error_page: that could loop.
	for k := range h {
		delete(h, k)
	}
	for k, vv := range staged {
		h[k] = vv
	}
	writeErrorPage(w, r, code, v.serverHeader)
}

// Start binds all listeners and serves. A bind failure leaves nothing bound
// and is delivered on the channel immediately; later fatal serve errors
// arrive on it too.
func (i *Instance) Start() <-chan error {
	errc, err := i.StartReplacing(nil)
	if err != nil {
		failed := make(chan error, 1)
		failed <- err
		return failed
	}
	return errc
}

// StartReplacing starts i in place of old, the running instance (nil at
// startup). Sockets on addresses both configs listen on move from old to i
// while they stay bound, so a reload never refuses connections on them.
// Addresses only i listens on are bound first: if any bind fails, everything
// i bound is closed, old is left untouched and still serving, and the error
// is returned. On success old has stopped accepting and the caller drains it
// with old.Shutdown, which also closes the sockets i did not take over.
func (i *Instance) StartReplacing(old *Instance) (<-chan error, error) {
	if i.prev != nil && i.prev != old {
		return nil, errors.New("server: instance was built by NewReplacing for a different predecessor")
	}
	needs, err := i.socketNeeds()
	if err != nil {
		return nil, err
	}
	if old != nil {
		old.handoffMu.Lock()
		defer old.handoffMu.Unlock()
	}
	inherited := func(k socketKey) *boundSocket {
		if old == nil {
			return nil
		}
		return old.sockets[k]
	}
	fresh := make(map[socketKey]*boundSocket, len(needs))
	for _, n := range needs {
		if inherited(n.key) != nil {
			continue
		}
		b, err := bindSocket(n.key)
		if err != nil {
			for _, f := range fresh {
				f.close()
			}
			return nil, n.errorf("%w", err)
		}
		fresh[n.key] = b
	}

	// Nothing below can fail. Stop old first so every connection accepted
	// from here on is served with the new configuration.
	if old != nil {
		old.stopAcceptingLocked()
	}
	i.handoffMu.Lock()
	defer i.handoffMu.Unlock()
	if old != nil {
		for name := range i.borrowedCaches {
			delete(old.caches, name) // now i's to close; old's routes keep using it while draining
		}
	}
	i.borrowedCaches = nil
	i.prev = nil // do not keep the whole chain of replaced instances alive
	i.sockets = make(map[socketKey]*boundSocket, len(needs))
	for _, n := range needs {
		b := fresh[n.key]
		if b == nil {
			b = old.sockets[n.key]
			delete(old.sockets, n.key)
		}
		i.sockets[n.key] = b
	}

	errc := make(chan error, len(needs))
	for _, st := range i.streams {
		b := i.sockets[streamKey(st)]
		if b.pc != nil {
			st.ServePacket(b.pc)
		} else {
			st.Serve(b.ln.view())
		}
	}
	for _, a := range i.Addrs {
		a.http = &http.Server{Addr: a.Addr, Handler: a, TLSConfig: a.tlsConf, ErrorLog: i.errLog.StdLogger(logging.LevelError)}
		a.view = i.sockets[httpKey(a)].ln.view()
		if a.plainGroup != nil && a.sslGroup != nil {
			a.dual = newDualProtoListener(a.view, a.tlsConf)
		}
		go func(a *AddrServer, ln net.Listener, dual *dualProtoListener) {
			var err error
			switch {
			case dual != nil:
				i.errLog.Logf(logging.LevelInfo, "listening on %s (http+ssl)", a.Addr)
				err = a.http.Serve(dual)
			case a.sslGroup != nil:
				i.errLog.Logf(logging.LevelInfo, "listening on %s (ssl)", a.Addr)
				err = a.http.ServeTLS(ln, "", "")
			default:
				i.errLog.Logf(logging.LevelInfo, "listening on %s", a.Addr)
				err = a.http.Serve(ln)
			}
			// After a handoff or Shutdown the view reports ErrClosed; only a
			// failure of a live instance is fatal.
			if err != nil && err != http.ErrServerClosed && !i.closed.Load() {
				errc <- fmt.Errorf("listen %s: %w", a.Addr, err)
			}
		}(a, a.view, a.dual)
	}
	if len(needs) > 0 {
		i.ready.Store(true)
	}
	return errc, nil
}

// listenNetwork chooses the socket family for a listen address. A bare port
// (":80"), an unspecified host, or an IPv4 literal binds IPv4-only, matching
// nginx's default; an explicit IPv6 literal binds IPv6.
func listenNetwork(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return "tcp4"
	}
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		return "tcp6"
	}
	return "tcp4"
}

// Reopen reopens all log files for rotation, like nginx's reopen signal.
func (i *Instance) Reopen() error {
	var first error
	set := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	set(i.errLog.Reopen())
	if i.defaultAccess != nil {
		set(i.defaultAccess.Reopen())
	}
	for _, al := range i.accessLogs {
		set(al.Reopen())
	}
	return first
}

// Shutdown stops accepting, closes the sockets i still owns (none that a
// successor took over), then waits up to ctx for in-flight requests.
func (i *Instance) Shutdown(ctx context.Context) error {
	i.handoffMu.Lock()
	i.stopAcceptingLocked()
	sockets := i.sockets
	i.sockets = nil
	var caches []*cache.Cache // owned ones: not handed to a successor, not still borrowed
	for name, c := range i.caches {
		if !i.borrowedCaches[name] {
			caches = append(caches, c)
		}
	}
	i.caches = nil
	i.handoffMu.Unlock()
	for _, b := range sockets {
		b.close()
	}
	// Before the drain: an idle connection holds a php-fpm worker, which a
	// successor instance may be waiting for.
	for _, c := range i.closers {
		c.Close()
	}
	var first error
	for _, a := range i.Addrs {
		if a.http == nil {
			continue
		}
		if err := a.http.Shutdown(ctx); err != nil && first == nil {
			first = err
		}
		if a.dual != nil {
			_ = a.dual.Close()
		}
	}
	// After the drain, so in-flight requests keep their connections. Any that
	// finish after a drain timeout return to the pool and expire normally.
	for _, p := range i.proxies {
		handler.CloseIdleConnections(p)
	}
	for _, al := range i.accessLogs {
		al.Close()
	}
	for _, c := range caches {
		c.Close()
	}
	if i.defaultAccess != nil {
		// the split log is not in accessLogs; closing a cached single log
		// twice is harmless
		i.defaultAccess.Close()
	}
	i.errLog.Close()
	return first
}
