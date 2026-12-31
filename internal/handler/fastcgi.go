package handler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"crest/internal/logging"
	"crest/internal/upstream"
	"crest/internal/vars"
)

// FastCGIParam is one CGI parameter sent with every request.
type FastCGIParam struct {
	Name       string
	Value      func(*http.Request) string
	IfNotEmpty bool // leave the parameter out when the value is ""
}

// FastCGIOptions carries per-location fastcgi settings.
type FastCGIOptions struct {
	Params         []FastCGIParam // each name once
	Location       *vars.Location // feeds $document_root, $fastcgi_script_name, …
	HideHeaders    []string       // fastcgi_hide_header, on top of the defaults
	PassHeaders    []string       // fastcgi_pass_header, re-enables defaults
	ConnectTimeout time.Duration  // 0 → 60s
	SendTimeout    time.Duration  // 0 → 60s
	ReadTimeout    time.Duration  // 0 → 60s
	KeepConn       bool           // fastcgi_keep_conn: reuse connections
	Keepalive      int            // idle connections kept per backend; 0 → default
	Idle           *FastCGIPool   // where KeepConn keeps them; nil → a pool of its own
	// PlainBody withholds the client's Accept-Encoding, so that the application
	// does not compress what sub_filter is to search.
	PlainBody bool
}

const (
	defaultFastCGITimeout = 60 * time.Second
	// An idle connection occupies one php-fpm worker, and a pool often has only
	// a handful, so keep far fewer than the HTTP proxy does.
	defaultFastCGIIdle = 8
	fastCGIIdleTimeout = 60 * time.Second
	// How long an idle connection is watched before a request that cannot be
	// repeated goes out on it. A php-fpm worker that has reached pm.max_requests
	// exits right after its last answer, so the close may still be on its way.
	fastCGISettle = time.Millisecond
	// How long a client that is still uploading a body nobody wants any more gets
	// to send its next bytes. A read that is cut off costs it the connection.
	fastCGIBodyGrace = 500 * time.Millisecond
	maxFastCGIHeader = 1 << 20
	maxFastCGIStderr = 64 << 10 // logged per request
	maxBodyInMemory  = 256 << 10
	maxInlineBody    = 16 << 10 // nginx's client_body_buffer_size
)

// defaultHiddenFastCGIHeaders mirrors ngx_http_fastcgi_hide_headers.
var defaultHiddenFastCGIHeaders = []string{
	"Status", "X-Accel-Expires", "X-Accel-Redirect",
	"X-Accel-Limit-Rate", "X-Accel-Buffering", "X-Accel-Charset",
}

// FastCGI is the handler behind fastcgi_pass: a FastCGI responder client.
type FastCGI struct {
	opts     FastCGIOptions
	addr     string        // the only backend when pool is nil
	pool     upstream.Pool // nil without an upstream
	hidden   []string
	explicit map[string]bool // configured parameters, which replace a request header's
	dial     func(context.Context, string, string) (net.Conn, error)
	idle     *FastCGIPool // nil without KeepConn
	errlog   *logging.ErrorLog
}

// NewFastCGI builds the handler behind fastcgi_pass. addr is "host:port" or
// "unix:/path"; a non-nil pool is used instead of it.
func NewFastCGI(addr string, pool upstream.Pool, opts FastCGIOptions, errlog *logging.ErrorLog) *FastCGI {
	for _, t := range []*time.Duration{&opts.ConnectTimeout, &opts.SendTimeout, &opts.ReadTimeout} {
		if *t <= 0 {
			*t = defaultFastCGITimeout
		}
	}
	if opts.Location == nil {
		opts.Location = &vars.Location{}
	}
	f := &FastCGI{opts: opts, addr: addr, pool: pool, explicit: map[string]bool{}, errlog: errlog}
	for _, p := range opts.Params {
		f.explicit[p.Name] = true
	}
	hidden := map[string]bool{}
	for _, h := range append(append([]string(nil), defaultHiddenFastCGIHeaders...), opts.HideHeaders...) {
		hidden[http.CanonicalHeaderKey(h)] = true
	}
	for _, h := range opts.PassHeaders {
		delete(hidden, http.CanonicalHeaderKey(h))
	}
	for h := range hidden {
		f.hidden = append(f.hidden, h)
	}
	dialer := &net.Dialer{Timeout: opts.ConnectTimeout, KeepAlive: 30 * time.Second}
	f.dial = limitDials(dialer.DialContext, 16, opts.ConnectTimeout)
	if opts.KeepConn {
		if f.opts.Keepalive <= 0 {
			f.opts.Keepalive = defaultFastCGIIdle
		}
		if f.idle = opts.Idle; f.idle == nil {
			f.idle = NewFastCGIPool()
		}
	}
	return f
}

// Close closes the idle connections of f's pool.
func (f *FastCGI) Close() error {
	if f.idle != nil {
		return f.idle.Close()
	}
	return nil
}

// fcgiError is why a request got no usable response.
type fcgiError struct {
	err error
	// sent says the backend may have started working on the request.
	sent bool
	// client says the client caused it, so no backend is blamed.
	client bool
	// stale says a reused connection was closed before any answer. The backend
	// is entitled to close an idle connection, so it is not blamed either.
	stale bool
	code  int // response status; 0 = derived from err
}

func (e *fcgiError) Error() string { return e.err.Error() }
func (e *fcgiError) Unwrap() error { return e.err }

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func (f *FastCGI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = vars.WithLocation(r, f.opts.Location)
	if strings.IndexByte(r.URL.Path, 0) >= 0 {
		// C code behind the socket would see the path end here, and run
		// "/upload/a.jpg" for a request that matched as "/upload/a.jpg\x00.php"
		f.fail(w, r, &fcgiError{err: errors.New("NUL in the request path"), client: true, code: http.StatusBadRequest})
		return
	}
	body, err := newFCGIBody(r)
	if err != nil {
		f.fail(w, r, err)
		return
	}
	defer body.close()
	if r.ContentLength < 0 {
		// a chunked upload is spooled first: PHP reads CONTENT_LENGTH bytes and
		// takes a missing length for an empty body
		r = r.WithContext(r.Context())
		r.ContentLength = body.size
	}
	ex, err := f.roundTrip(r, body)
	if err != nil {
		f.fail(w, r, err)
		return
	}
	defer ex.close()
	f.respond(w, r, ex)
}

// fail answers a request that got no response header from a backend.
func (f *FastCGI) fail(w http.ResponseWriter, r *http.Request, err error) {
	code := http.StatusBadGateway
	var fe *fcgiError
	isClient := errors.As(err, &fe) && fe.client
	switch {
	case bodyTooLarge(err):
		code = http.StatusRequestEntityTooLarge
	case fe != nil && fe.code != 0:
		code = fe.code
	case isTimeout(err):
		code = http.StatusGatewayTimeout
	}
	level := logging.LevelError
	if isClient && r.Context().Err() != nil {
		level = logging.LevelInfo // the client went away
	}
	f.errlog.Logf(level, "fastcgi error for %s %s: %v", r.Method, r.URL.Path, err)
	// marks the error as crest-generated so error_page may intercept it
	w.Header().Set(InternalErrorHeader, "1")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	fmt.Fprintf(w, "%d %s\n", code, http.StatusText(code))
}

// roundTrip sends the request to a backend and reads the response header,
// moving on to the next backend of an upstream when that is safe.
func (f *FastCGI) roundTrip(r *http.Request, body *fcgiBody) (*fcgiExchange, error) {
	head := f.encodeHead(r, body)
	if f.pool == nil {
		vars.RecordUpstream(r, f.addr)
		return f.try(r, f.addr, head, body)
	}
	tries := len(f.pool.Backends())
	if tries < 1 {
		tries = 1
	}
	key := clientIP(r.RemoteAddr) // feeds ip_hash
	var lastErr error
	for i := 0; i < tries; i++ {
		b, err := f.pool.Next(key)
		if err != nil {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, err
		}
		vars.RecordUpstream(r, b.Addr)
		ex, err := f.try(r, b.Addr, head, body)
		if err == nil {
			f.pool.MarkUp(b)
			ex.release = func() { f.pool.Release(b) }
			return ex, nil
		}
		f.pool.Release(b)
		var fe *fcgiError
		if errors.As(err, &fe) && fe.client {
			return nil, err
		}
		lastErr = err
		if fe == nil || !fe.stale {
			f.pool.MarkDown(b)
		}
		f.errlog.Logf(logging.LevelWarn, "upstream %s failed: %v", b.Addr, err)
		if !canResend(r, body, err) {
			break
		}
	}
	return nil, lastErr
}

// canResend reports whether a failed request may be sent again. A request the
// backend may have run is only repeated if repeating it is harmless (nginx's
// non_idempotent rule) and its body can be read from the start.
func canResend(r *http.Request, body *fcgiBody, err error) bool {
	var fe *fcgiError
	sent := !errors.As(err, &fe) || fe.sent
	return (!sent || repeatable(r, body)) && body.rewind()
}

// repeatable reports whether the request may be sent again although a backend
// may have run it. One with a body of known length may not, whether the body is
// short enough to be kept or not.
func repeatable(r *http.Request, body *fcgiBody) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPatch, "LOCK":
		return false
	}
	return body.size == 0 || body.spool != nil
}

// try runs the request on one backend.
func (f *FastCGI) try(r *http.Request, addr string, head []byte, body *fcgiBody) (*fcgiExchange, error) {
	settle := fastCGISettle
	if repeatable(r, body) {
		settle = 0
	}
	for {
		c, queued := f.idle.get(addr, settle)
		reused := c != nil
		if !reused {
			network, address := "tcp", addr
			if p := strings.TrimPrefix(addr, "unix:"); p != addr {
				network, address = "unix", p
			}
			nc, err := f.dial(r.Context(), network, address)
			if err != nil {
				queued()
				return nil, &fcgiError{err: err, client: r.Context().Err() != nil}
			}
			c = newFCGIConn(nc, addr)
		}
		c.opts = &f.opts
		ex := &fcgiExchange{f: f, r: r, c: c, queued: queued}
		err := ex.start(head, body)
		if err == nil {
			return ex, nil
		}
		ex.close()
		var fe *fcgiError
		if reused && !ex.answered && !isTimeout(err) && errors.As(err, &fe) && !fe.client {
			// the backend dropped the idle connection just as it was picked
			if canResend(r, body, err) {
				continue
			}
			fe.stale = true
		}
		return nil, err
	}
}

// respond passes the response on. Once the header is out, a failure can only be
// signalled by breaking off the connection.
func (f *FastCGI) respond(w http.ResponseWriter, r *http.Request, ex *fcgiExchange) {
	h := w.Header()
	for k, vv := range ex.header {
		h[k] = append(h[k], vv...)
	}
	w.WriteHeader(ex.status)
	if r.Method == http.MethodHead || ex.status == http.StatusNoContent || ex.status == http.StatusNotModified {
		return // like nginx, without waiting for a body nobody gets
	}
	flush := func() {}
	if fl, ok := w.(http.Flusher); ok {
		flush = fl.Flush
	}
	if ex.unbuffered {
		flush()
	}
	bp := fcgiBuffers.Get().(*[]byte)
	defer fcgiBuffers.Put(bp)
	buf := *bp
	written := int64(0)
	for {
		n, err := ex.out.Read(buf)
		if ex.length >= 0 && int64(n) > ex.length-written {
			n = int(ex.length - written) // more than the declared Content-Length
		}
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				f.breakOff(r, ex)
				return
			}
			written += int64(n)
			if ex.out.Buffered() == 0 {
				flush() // PHP's own flush() must reach the client
			}
		}
		if err == io.EOF {
			if ex.length < 0 || written == ex.length {
				return
			}
			err = fmt.Errorf("response ended after %d of %d bytes", written, ex.length)
		}
		if err != nil {
			f.errlog.Logf(logging.LevelError, "fastcgi response for %s %s broke off: %v", r.Method, r.URL.Path, ex.cause(err))
			f.breakOff(r, ex)
			return
		}
	}
}

// breakOff aborts a partly delivered response, so that neither the client nor
// proxy_cache takes it for a complete one.
func (f *FastCGI) breakOff(r *http.Request, ex *fcgiExchange) {
	ex.breakConn() // close does the rest, after a panic as well
	if r.Context().Value(http.ServerContextKey) != nil {
		panic(http.ErrAbortHandler)
	}
}

// ---- request encoding -----------------------------------------------------

// FastCGI record types and constants (FastCGI Specification 1.0, section 8).
const (
	fcgiVersion         = 1
	fcgiBeginRequest    = 1
	fcgiEndRequest      = 3
	fcgiParams          = 4
	fcgiStdin           = 5
	fcgiStdout          = 6
	fcgiStderr          = 7
	fcgiGetValuesResult = 10
	fcgiUnknownType     = 11

	fcgiResponder       = 1
	fcgiKeepConn        = 1
	fcgiRequestComplete = 0

	fcgiRequestID = 1 // connections are not multiplexed
	fcgiHeaderLen = 8
	fcgiMaxChunk  = 65535
	fcgiBodyChunk = 32 << 10
)

// fcgiBuffers holds buffers for one body record: header, content and padding.
var fcgiBuffers = sync.Pool{New: func() any {
	b := make([]byte, fcgiHeaderLen+fcgiBodyChunk+8)
	return &b
}}

func putFCGIHeader(b []byte, typ byte, length int) (padding int) {
	padding = -length & 7
	b[0], b[1] = fcgiVersion, typ
	binary.BigEndian.PutUint16(b[2:], fcgiRequestID)
	binary.BigEndian.PutUint16(b[4:], uint16(length))
	b[6], b[7] = byte(padding), 0
	return padding
}

// appendFCGIStream appends content as a stream of records of one type,
// including the empty record that ends it.
func appendFCGIStream(b []byte, typ byte, content []byte) []byte {
	var hdr, zero [fcgiHeaderLen]byte
	for {
		n := len(content)
		if n > fcgiMaxChunk {
			n = fcgiMaxChunk
		}
		padding := putFCGIHeader(hdr[:], typ, n)
		b = append(b, hdr[:]...)
		b = append(b, content[:n]...)
		b = append(b, zero[:padding]...)
		if n == 0 {
			return b
		}
		content = content[n:]
	}
}

func appendFCGIPair(b []byte, name, value string) []byte {
	for _, n := range [2]int{len(name), len(value)} {
		if n < 128 {
			b = append(b, byte(n))
		} else {
			b = append(b, byte(n>>24)|0x80, byte(n>>16), byte(n>>8), byte(n))
		}
	}
	return append(append(b, name...), value...)
}

// encodeHead returns everything that precedes a streamed request body, and
// otherwise the whole request.
func (f *FastCGI) encodeHead(r *http.Request, body *fcgiBody) []byte {
	begin := [fcgiHeaderLen]byte{1: fcgiResponder}
	if f.opts.KeepConn {
		begin[2] = fcgiKeepConn
	}
	params := f.encodeParams(r)
	b := make([]byte, 2*fcgiHeaderLen, len(params)+len(body.inline)+(len(params)/fcgiMaxChunk+8)*fcgiHeaderLen)
	putFCGIHeader(b, fcgiBeginRequest, len(begin))
	copy(b[fcgiHeaderLen:], begin[:])
	b = appendFCGIStream(b, fcgiParams, params)
	if body.r == nil {
		b = appendFCGIStream(b, fcgiStdin, body.inline)
	}
	return b
}

func (f *FastCGI) encodeParams(r *http.Request) []byte {
	b := make([]byte, 0, 2048)
	for _, p := range f.opts.Params {
		if v := p.Value(r); v != "" || !p.IfNotEmpty {
			b = appendFCGIPair(b, p.Name, v)
		}
	}
	for k, vv := range r.Header {
		name := cgiHeaderName(k)
		if name == "" || f.explicit[name] || f.opts.PlainBody && name == "HTTP_ACCEPT_ENCODING" {
			continue
		}
		sep := ", "
		if name == "HTTP_COOKIE" {
			sep = "; "
		}
		b = appendFCGIPair(b, name, strings.Join(vv, sep))
	}
	if r.Host != "" && !f.explicit["HTTP_HOST"] {
		b = appendFCGIPair(b, "HTTP_HOST", r.Host)
	}
	return b
}

// cgiHeaderName returns the HTTP_* parameter for a request header, or "" for a
// header that must not be passed on that way:
//
//   - Proxy would become HTTP_PROXY, which HTTP clients in the application take
//     for their outgoing proxy (httpoxy, CVE-2016-5385);
//   - a name with "_" would be indistinguishable from the one with "-", letting
//     a client smuggle in a header the proxy in front sets or removes. nginx
//     ignores these, and other characters outside a-z 0-9 -, as well;
//   - Content-Type and Content-Length have parameters of their own, and the
//     host is taken from the request.
func cgiHeaderName(header string) string {
	b := make([]byte, 0, len("HTTP_")+len(header))
	b = append(b, "HTTP_"...)
	for i := 0; i < len(header); i++ {
		c := header[i]
		switch {
		case c == '-':
			c = '_'
		case c >= 'a' && c <= 'z':
			c -= 'a' - 'A'
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		default:
			return ""
		}
		b = append(b, c)
	}
	switch name := string(b); name {
	case "HTTP_", "HTTP_PROXY", "HTTP_CONTENT_TYPE", "HTTP_CONTENT_LENGTH", "HTTP_HOST":
		return ""
	default:
		return name
	}
}

// fcgiBody is the request body. A short one is read first and sent along with
// the parameters, a longer one is streamed from the client. A chunked body is
// read completely before anything is sent, into memory or a temp file.
type fcgiBody struct {
	inline []byte        // a short body of known length
	r      io.Reader     // any other body; nil without one
	spool  io.ReadSeeker // set when r can be rewound
	file   *os.File
	size   int64
	opened bool // streaming has begun
}

func newFCGIBody(r *http.Request) (*fcgiBody, error) {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return &fcgiBody{}, nil
	}
	if r.ContentLength > maxInlineBody {
		return &fcgiBody{r: r.Body, size: r.ContentLength}, nil
	}
	b := &fcgiBody{}
	if r.ContentLength > 0 {
		b.inline, b.size = make([]byte, r.ContentLength), r.ContentLength
		if _, err := io.ReadFull(r.Body, b.inline); err != nil {
			return nil, &fcgiError{err: fmt.Errorf("reading the request body: %w", err), client: true, code: http.StatusBadRequest}
		}
		return b, nil
	}
	var mem bytes.Buffer
	bp := fcgiBuffers.Get().(*[]byte)
	defer fcgiBuffers.Put(bp)
	for {
		n, rerr := r.Body.Read(*bp)
		var werr error
		if b.file == nil && mem.Len()+n > maxBodyInMemory {
			if b.file, werr = os.CreateTemp("", "crest-fastcgi-*"); werr == nil {
				_, werr = b.file.Write(mem.Bytes())
			}
		}
		if werr == nil && b.file != nil {
			_, werr = b.file.Write((*bp)[:n])
		} else if werr == nil {
			mem.Write((*bp)[:n])
		}
		if werr != nil {
			b.close()
			return nil, &fcgiError{err: fmt.Errorf("spooling the request body: %w", werr), client: true, code: http.StatusInternalServerError}
		}
		b.size += int64(n)
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			b.close()
			return nil, &fcgiError{err: fmt.Errorf("reading the request body: %w", rerr), client: true, code: http.StatusBadRequest}
		}
	}
	switch {
	case b.file != nil:
		b.spool = b.file
	case mem.Len() > 0:
		b.spool = bytes.NewReader(mem.Bytes())
	default:
		return b, nil
	}
	b.r = b.spool
	if !b.rewind() {
		b.close()
		return nil, &fcgiError{err: errors.New("cannot rewind the spooled request body"), client: true, code: http.StatusInternalServerError}
	}
	return b, nil
}

// rewind prepares the body to be sent again and reports whether that is
// possible.
func (b *fcgiBody) rewind() bool {
	if b.r == nil || b.spool == nil && !b.opened {
		return true
	}
	if b.spool == nil {
		return false
	}
	_, err := b.spool.Seek(0, io.SeekStart)
	return err == nil
}

func (b *fcgiBody) close() {
	if b.file != nil {
		b.file.Close()
		os.Remove(b.file.Name())
	}
}

// ---- connections ----------------------------------------------------------

type fcgiConn struct {
	net.Conn
	addr string
	br   *bufio.Reader
	opts *FastCGIOptions
	// wrote counts the bytes of the current request, never too few.
	wrote atomic.Int64

	mu      sync.Mutex
	reading bool       // the request is sent, so the read timeout applies
	woken   chan error // result of the idle watch, while pooled
}

func newFCGIConn(nc net.Conn, addr string) *fcgiConn {
	c := &fcgiConn{Conn: nc, addr: addr}
	c.br = bufio.NewReaderSize(c, 16<<10)
	return c
}

// expectResponse starts the read timeout. While the request is still being
// sent a silent backend is only waiting for a slow client.
func (c *fcgiConn) expectResponse() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reading = true
	c.Conn.SetReadDeadline(time.Now().Add(c.opts.ReadTimeout))
}

func (c *fcgiConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	if c.reading {
		c.Conn.SetReadDeadline(time.Now().Add(c.opts.ReadTimeout))
	}
	c.mu.Unlock()
	return c.Conn.Read(p)
}

// quiet reports whether the idle c is still open and has nothing to read, as it
// must be before a request. The end of the watch does not tell: an expired
// deadline hides an EOF that arrived before the watcher got to run.
func (c *fcgiConn) quiet() bool {
	sc, ok := c.Conn.(syscall.Conn)
	if !ok {
		return false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return false
	}
	readable := true
	err = rc.Read(func(fd uintptr) bool {
		readable = socketReadable(fd)
		return true // do not wait
	})
	return err == nil && !readable
}

// undelivered reports whether it is certain that nothing of the current request
// reached the backend, after a read has returned io.EOF. The FIN acknowledges
// everything the backend's system had received when the connection was closed, so
// bytes still unacknowledged came too late to be read. A reset proves nothing.
func (c *fcgiConn) undelivered() bool {
	tc, ok := c.Conn.(*net.TCPConn)
	if !ok {
		return false
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		return false
	}
	unacked := -1
	err = rc.Control(func(fd uintptr) { unacked = unackedBytes(fd) })
	return err == nil && unacked > 0 && int64(unacked) >= c.wrote.Load()
}

func (c *fcgiConn) Write(p []byte) (int, error) {
	c.Conn.SetWriteDeadline(time.Now().Add(c.opts.SendTimeout))
	c.wrote.Add(int64(len(p)))
	n, err := c.Conn.Write(p)
	c.wrote.Add(int64(n - len(p)))
	return n, err
}

// FastCGIPool keeps connections between requests. Each idle one is watched by a
// goroutine blocked in a read, which notices at once when the backend closes it,
// so a dead connection is neither handed out nor kept open.
//
// A php-fpm worker serves one connection until it is closed, so an idle
// connection holds a worker (5 in a default php-fpm) that new connections are
// queuing for. The pool therefore keeps none while a request is waiting for its
// backend to take it on. This only works if every handler that uses a backend
// shares the pool.
type FastCGIPool struct {
	mu      sync.Mutex
	conns   map[string][]*fcgiConn // by backend, most recently used last
	waiting map[string]int         // requests on new connections, not yet answered
	closed  bool
}

func NewFastCGIPool() *FastCGIPool {
	return &FastCGIPool{conns: map[string][]*fcgiConn{}, waiting: map[string]int{}}
}

// get returns an idle connection to addr that has stayed open for another settle.
// Without one, c is nil and the request counts as waiting for a new connection to
// be served, until queued is called: once the backend has answered or the request
// has failed. Repeated calls of queued do nothing.
func (p *FastCGIPool) get(addr string, settle time.Duration) (c *fcgiConn, queued func()) {
	if p == nil {
		return nil, func() {}
	}
	for {
		p.mu.Lock()
		list := p.conns[addr]
		if len(list) == 0 {
			p.waiting[addr]++
			p.mu.Unlock()
			var once sync.Once
			return nil, func() { once.Do(func() { p.served(addr) }) }
		}
		c := list[len(list)-1]
		p.conns[addr] = list[:len(list)-1]
		p.mu.Unlock()

		c.Conn.SetReadDeadline(time.Unix(1, 0)) // end the watch
		if err := <-c.woken; isTimeout(err) {
			c.Conn.SetDeadline(time.Time{})
			alive := c.quiet()
			if alive && settle > 0 {
				time.Sleep(settle)
				alive = c.quiet()
			}
			if alive {
				return c, func() {}
			}
		}
		c.Close()
	}
}

func (p *FastCGIPool) served(addr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waiting[addr]--; p.waiting[addr] == 0 {
		delete(p.waiting, addr)
	}
}

func (p *FastCGIPool) put(c *fcgiConn) {
	c.mu.Lock()
	c.reading = false
	c.mu.Unlock()
	c.Conn.SetDeadline(time.Now().Add(fastCGIIdleTimeout))
	c.woken = make(chan error, 1)
	p.mu.Lock()
	if p.closed || p.waiting[c.addr] > 0 || len(p.conns[c.addr]) >= c.opts.Keepalive {
		p.mu.Unlock()
		c.Close()
		return
	}
	p.conns[c.addr] = append(p.conns[c.addr], c)
	p.mu.Unlock()
	go func() {
		_, err := c.br.Peek(1)
		if p.remove(c) {
			c.Close() // expired, closed by the backend, or it sent something unasked
			return
		}
		c.woken <- err
	}()
}

func (p *FastCGIPool) remove(c *fcgiConn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := p.conns[c.addr]
	for i := range list {
		if list[i] == c {
			p.conns[c.addr] = append(list[:i:i], list[i+1:]...)
			return true
		}
	}
	return false
}

// Close closes the idle connections. Requests still running keep theirs, which
// are closed instead of pooled when they finish.
func (p *FastCGIPool) Close() error {
	p.mu.Lock()
	p.closed = true
	all := p.conns
	p.conns = map[string][]*fcgiConn{}
	p.mu.Unlock()
	for _, list := range all {
		for _, c := range list {
			c.Close()
		}
	}
	return nil
}

// ---- one request on one connection ----------------------------------------

type fcgiExchange struct {
	f *FastCGI
	r *http.Request
	c *fcgiConn

	// the response
	header     http.Header
	status     int
	length     int64         // declared Content-Length, or -1
	unbuffered bool          // X-Accel-Buffering: no
	out        *bufio.Reader // the STDOUT stream, after the header once start returned

	body *fcgiBody

	// record parsing
	answered     bool // the backend has sent something
	remain       int  // unread STDOUT content of the current record
	padding      int
	stdoutClosed bool
	ended        bool // END_REQUEST received
	broken       bool // the connection was closed early
	stderr       []byte
	stderrSeen   int

	queued  func()        // from FastCGIPool.get
	sent    chan struct{} // closed when the body goroutine is done; nil without one
	unwatch func()
	release func()

	mu      sync.Mutex
	bodyErr error // reading the client's body failed
	sendErr error // writing it to the backend failed
}

// start sends the request and reads the response header. Its errors are all
// *fcgiError.
func (ex *fcgiExchange) start(head []byte, body *fcgiBody) error {
	ex.watchClient()
	ex.c.wrote.Store(0)
	if n, err := ex.c.Write(head); err != nil {
		return ex.failure(err, n > 0) // the parameters are enough to start a script
	}
	if body.r == nil {
		ex.c.expectResponse()
	} else {
		body.opened = true
		ex.body, ex.sent = body, make(chan struct{})
		go ex.sendBody(body.r)
	}
	ex.out = bufio.NewReaderSize(ex, 4<<10)
	if err := ex.readHeader(); err != nil {
		lost := !ex.answered && errors.Is(err, errFCGIClosed) && ex.c.undelivered()
		err = ex.failure(err, !lost)
		ex.breakConn()
		return err
	}
	return nil
}

// watchClient closes the connection when the client goes away, which unblocks
// every pending read and write.
func (ex *fcgiExchange) watchClient() {
	ex.unwatch = func() {}
	done := ex.r.Context().Done()
	if done == nil {
		return
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-done:
			ex.c.Close()
		case <-stop:
		}
	}()
	ex.unwatch = func() {
		close(stop)
		<-stopped
	}
}

// sendBody runs concurrently with reading the response: the application may
// answer before it has read everything.
func (ex *fcgiExchange) sendBody(body io.Reader) {
	defer close(ex.sent)
	bp := fcgiBuffers.Get().(*[]byte)
	defer fcgiBuffers.Put(bp)
	buf := *bp
	for {
		n, rerr := body.Read(buf[fcgiHeaderLen : fcgiHeaderLen+fcgiBodyChunk])
		if rerr != nil && rerr != io.EOF {
			ex.mu.Lock()
			ex.bodyErr = rerr
			ex.mu.Unlock()
			ex.c.Close() // unblocks the reader, which reports it
			return
		}
		var werr error
		if n > 0 {
			end := fcgiHeaderLen + n
			padding := putFCGIHeader(buf, fcgiStdin, n)
			for i := 0; i < padding; i++ {
				buf[end+i] = 0
			}
			_, werr = ex.c.Write(buf[:end+padding])
		}
		if werr == nil && rerr == io.EOF {
			putFCGIHeader(buf, fcgiStdin, 0)
			_, werr = ex.c.Write(buf[:fcgiHeaderLen])
		}
		if werr != nil {
			ex.mu.Lock()
			ex.sendErr = werr
			ex.mu.Unlock()
			if isTimeout(werr) {
				ex.c.Close()
				return
			}
			// the backend stopped reading; it may have answered all the same
		}
		if werr != nil || rerr == io.EOF {
			ex.c.expectResponse()
			return
		}
	}
}

// failure classifies err, the first one seen while talking to the backend.
func (ex *fcgiExchange) failure(err error, sent bool) *fcgiError {
	fe := &fcgiError{err: ex.cause(err), sent: sent}
	ex.mu.Lock()
	defer ex.mu.Unlock()
	if ex.bodyErr != nil {
		fe.client, fe.code = true, http.StatusBadRequest
	} else if ex.r.Context().Err() != nil {
		fe.client = true
	}
	return fe
}

// cause finds what is behind a read error on a connection crest may itself
// have closed.
func (ex *fcgiExchange) cause(err error) error {
	ex.mu.Lock()
	defer ex.mu.Unlock()
	switch {
	case ex.bodyErr != nil:
		return fmt.Errorf("reading the request body: %w", ex.bodyErr)
	case ex.r.Context().Err() != nil:
		return ex.r.Context().Err()
	case ex.sendErr != nil:
		return fmt.Errorf("sending the request body: %w", ex.sendErr)
	}
	return err
}

// stopReading makes sure nothing reads the request body any more: the server
// takes the client's back when the handler returns, and a spooled one may be sent
// again. The connection to the backend must be closed already, so that sendBody
// ends with its current read.
//
// That read may be waiting for a client that has seen the answer and stopped its
// upload, as curl does, and that now waits for the end of the response. Closing an
// HTTP/1 body waits for the read as well, so only a deadline gets out of this.
func (ex *fcgiExchange) stopReading() {
	if ex.sent == nil {
		return
	}
	select {
	case <-ex.sent:
		return
	default:
	}
	if ex.body.spool != nil {
		<-ex.sent
		return
	}
	if ex.r.ProtoMajor == 1 && vars.SetReadDeadline(ex.r, time.Now().Add(fastCGIBodyGrace)) == nil {
		<-ex.sent
		ex.mu.Lock()
		intact := ex.bodyErr == nil
		ex.mu.Unlock()
		if intact {
			// the server skips the rest of the body, if it is short, and keeps
			// the connection
			vars.SetReadDeadline(ex.r, time.Time{})
			return
		}
		// The deadline stays: after a failed read the server has given up the
		// connection, and must not wait for this client again.
	}
	ex.r.Body.Close()
	<-ex.sent
}

func (ex *fcgiExchange) breakConn() {
	ex.broken = true
	ex.c.Close()
}

// close ends the exchange and pools the connection if it is in a clean state.
// Nothing reads the request body any more when it returns.
func (ex *fcgiExchange) close() {
	ex.logStderr()
	reuse := ex.f.idle != nil && ex.ended && !ex.broken && ex.r.Context().Err() == nil
	if reuse && ex.sent != nil {
		// the last write may still be returning; a body cut short is not reusable
		select {
		case <-ex.sent:
			ex.mu.Lock()
			reuse = ex.bodyErr == nil && ex.sendErr == nil
			ex.mu.Unlock()
		case <-time.After(50 * time.Millisecond):
			reuse = false
		}
	}
	ex.unwatch()
	ex.queued()
	if reuse && ex.r.Context().Err() == nil && ex.c.br.Buffered() == 0 {
		ex.f.idle.put(ex.c)
	} else {
		ex.c.Close()
	}
	if ex.release != nil {
		ex.release()
	}
	ex.stopReading() // last: the backend need not wait for the client
}

// Read returns the content of the STDOUT stream, and io.EOF only at its
// regular end.
func (ex *fcgiExchange) Read(p []byte) (int, error) {
	for ex.remain == 0 {
		if ex.ended {
			return 0, io.EOF
		}
		if err := ex.nextRecord(); err != nil {
			return 0, err
		}
	}
	if len(p) > ex.remain {
		p = p[:ex.remain]
	}
	n, err := ex.c.br.Read(p)
	ex.remain -= n
	return n, noEOF(err)
}

// nextRecord consumes records up to and including the header of the next
// STDOUT record with content, or END_REQUEST.
func (ex *fcgiExchange) nextRecord() error {
	br := ex.c.br
	if _, err := br.Discard(ex.padding); err != nil {
		return noEOF(err)
	}
	ex.padding = 0
	var hdr [fcgiHeaderLen]byte
	n, err := io.ReadFull(br, hdr[:])
	if n > 0 {
		ex.answered = true
		ex.queued() // a worker is on it
	}
	if err != nil {
		if n == 0 && err == io.EOF && ex.stdoutClosed {
			return io.EOF // some servers close the connection instead of END_REQUEST
		}
		return noEOF(err)
	}
	typ, id := hdr[1], binary.BigEndian.Uint16(hdr[2:])
	length := int(binary.BigEndian.Uint16(hdr[4:]))
	ex.padding = int(hdr[6])
	if hdr[0] != fcgiVersion {
		return fmt.Errorf("unsupported FastCGI version %d", hdr[0])
	}
	if typ == fcgiGetValuesResult || typ == fcgiUnknownType {
		_, err := br.Discard(length) // management records, not about this request
		return noEOF(err)
	}
	if id != fcgiRequestID {
		return fmt.Errorf("unexpected FastCGI request id %d", id)
	}
	switch typ {
	case fcgiStdout:
		ex.logStderr()
		ex.remain = length
		ex.stdoutClosed = ex.stdoutClosed || length == 0
		return nil
	case fcgiStderr:
		return ex.readStderr(length)
	case fcgiEndRequest:
		var end [8]byte
		if length < len(end) {
			return fmt.Errorf("FastCGI END_REQUEST record of %d bytes", length)
		}
		if _, err := io.ReadFull(br, end[:]); err != nil {
			return noEOF(err)
		}
		if _, err := br.Discard(length - len(end) + ex.padding); err != nil {
			return noEOF(err)
		}
		ex.padding = 0
		if status := end[4]; status != fcgiRequestComplete {
			return fmt.Errorf("FastCGI request rejected: protocol status %d (%s)", status, fcgiStatusText(status))
		}
		ex.ended = true
		return nil
	}
	return fmt.Errorf("unexpected FastCGI record type %d", typ)
}

var errFCGIClosed = errors.New("the backend closed the connection before completing the response")

func noEOF(err error) error {
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return errFCGIClosed
	}
	return err
}

func fcgiStatusText(status byte) string {
	switch status {
	case 1:
		return "cannot multiplex connections"
	case 2:
		return "overloaded"
	case 3:
		return "unknown role"
	}
	return "unknown"
}

// readStderr collects an error message. What exceeds the limit is dropped: a
// runaway backend must neither exhaust memory nor flood the log.
func (ex *fcgiExchange) readStderr(length int) error {
	keep := maxFastCGIStderr - ex.stderrSeen
	if keep > length {
		keep = length
	}
	if keep > 0 {
		ex.stderrSeen += keep
		at := len(ex.stderr)
		ex.stderr = append(ex.stderr, make([]byte, keep)...)
		n, err := io.ReadFull(ex.c.br, ex.stderr[at:])
		ex.stderr = ex.stderr[:at+n]
		if err != nil {
			return noEOF(err)
		}
	}
	if keep < 0 {
		keep = 0
	}
	if keep < length {
		if ex.stderrSeen == maxFastCGIStderr {
			ex.stderrSeen++ // once
			ex.stderr = append(ex.stderr, " [further output dropped]"...)
		}
		if _, err := ex.c.br.Discard(length - keep); err != nil {
			return noEOF(err)
		}
	}
	return nil
}

func (ex *fcgiExchange) logStderr() {
	msg := bytes.TrimRight(ex.stderr, "\r\n")
	ex.stderr = ex.stderr[:0]
	if len(msg) > 0 {
		ex.f.errlog.Logf(logging.LevelError, "FastCGI sent in stderr: \"%s\" for %s %s, upstream %s",
			msg, ex.r.Method, ex.r.URL.Path, ex.c.addr)
	}
}

// fcgiConnectionHeaders describe the connection between the application and its
// web server, or would let it steer crest's own.
var fcgiConnectionHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// readHeader parses the CGI response header (RFC 3875, 6.3) and derives the
// HTTP status from it.
func (ex *fcgiExchange) readHeader() error {
	h := http.Header{}
	budget := maxFastCGIHeader
	for {
		line, err := readCGILine(ex.out, &budget)
		if err == io.EOF {
			return errors.New("the response ended before its header was complete")
		}
		if err != nil {
			return err
		}
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		name = strings.TrimRight(name, " \t")
		if !ok || !isHeaderName(name) {
			return fmt.Errorf("invalid response header line %.100q", line)
		}
		h.Add(name, strings.Trim(value, " \t"))
	}
	ex.status = http.StatusOK
	if s := h.Get("Status"); s != "" {
		code, _, _ := strings.Cut(s, " ")
		n, err := strconv.Atoi(code)
		if err != nil || n < 200 || n > 999 {
			return fmt.Errorf("invalid response status %.100q", s)
		}
		ex.status = n
	} else if h.Get("Location") != "" {
		ex.status = http.StatusFound
	}
	ex.length = -1
	if s := h.Get("Content-Length"); s != "" {
		h.Del("Content-Length")
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n >= 0 {
			ex.length = n
			h.Set("Content-Length", strconv.FormatInt(n, 10))
		}
	}
	ex.unbuffered = strings.EqualFold(h.Get("X-Accel-Buffering"), "no")
	DelMarkers(h)
	for _, k := range fcgiConnectionHeaders {
		h.Del(k)
	}
	for _, k := range ex.f.hidden {
		h.Del(k)
	}
	ex.header = h
	return nil
}

// readCGILine returns the next line without its "\n" or "\r\n".
func readCGILine(br *bufio.Reader, budget *int) (string, error) {
	var line []byte
	for {
		frag, err := br.ReadSlice('\n')
		if *budget -= len(frag); *budget < 0 {
			return "", fmt.Errorf("response header exceeds %d bytes", maxFastCGIHeader)
		}
		line = append(line, frag...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return "", err
		}
		return strings.TrimSuffix(string(line[:len(line)-1]), "\r"), nil
	}
}

// isHeaderName reports whether s is an RFC 9110 token.
func isHeaderName(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0) {
			return false
		}
	}
	return s != ""
}
