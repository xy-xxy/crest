package handler

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"crest/internal/fcgitest"
	"crest/internal/logging"
	"crest/internal/upstream"
	"crest/internal/vars"
)

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func deadAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func param(name, tmpl string) FastCGIParam {
	t := vars.Parse(tmpl)
	return FastCGIParam{Name: name, Value: func(r *http.Request) string { return t.Expand(vars.Request(r)) }}
}

func do(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func wantInternal(t *testing.T, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code || w.Header().Get(InternalErrorHeader) == "" {
		t.Errorf("got %d (internal marker %q), want crest's own %d", w.Code, w.Header().Get(InternalErrorHeader), code)
	}
}

// ---- request encoding -----------------------------------------------------

func TestFastCGIPairLengths(t *testing.T) {
	for _, c := range []struct {
		name, value int
		want        []byte
	}{
		{0, 0, []byte{0, 0}},
		{127, 127, []byte{127, 127}},
		{1, 128, []byte{1, 0x80, 0, 0, 128}},
		{128, 1, []byte{0x80, 0, 0, 128, 1}},
		{3, 70000, []byte{3, 0x80, 0x01, 0x11, 0x70}},
	} {
		got := appendFCGIPair(nil, strings.Repeat("n", c.name), strings.Repeat("v", c.value))
		if !bytes.HasPrefix(got, c.want) || len(got) != len(c.want)+c.name+c.value {
			t.Errorf("lengths %d/%d encoded as % x…", c.name, c.value, got[:len(c.want)])
		}
	}
}

func TestFastCGIRequest(t *testing.T) {
	for _, network := range []string{"tcp", "unix"} {
		t.Run(network, func(t *testing.T) {
			s := fcgitest.NewServer(t, network, func(*fcgitest.Request) string {
				return fcgitest.OK("Content-Type: text/plain\r\nX-Powered-By: PHP", "hello")
			})
			big := strings.Repeat("0123456789abcdef", 10000) // 160000 bytes: 3 PARAMS records
			short, long := strings.Repeat("n", 127), strings.Repeat("v", 128)
			h := NewFastCGI(s.Addr, nil, FastCGIOptions{Params: []FastCGIParam{
				param("REQUEST_METHOD", "$request_method"), param("CONTENT_LENGTH", "$content_length"),
				param(short, long), param("BIG", big), param(long, short), param("EMPTY", ""),
				{Name: "SKIPPED", Value: func(*http.Request) string { return "" }, IfNotEmpty: true},
			}}, nil)
			body := strings.Repeat("B", 200000)
			w := do(h, httptest.NewRequest("POST", "/a.php", strings.NewReader(body)))
			if w.Code != 200 || w.Body.String() != "hello" || w.Header().Get("X-Powered-By") != "PHP" {
				t.Fatalf("response: %d %v %q", w.Code, w.Header(), w.Body)
			}
			req := s.Last(t)
			if req.Flags != 0 {
				t.Errorf("flags = %d, want 0: keep_conn is off by default", req.Flags)
			}
			if req.Params["BIG"] != big || req.ParamFrames != 3 {
				t.Errorf("large parameter: %d bytes in %d records", len(req.Params["BIG"]), req.ParamFrames)
			}
			if req.Params[short] != long || req.Params[long] != short {
				t.Error("127/128-byte names or values lost across the multi-record PARAMS stream")
			}
			if string(req.Body) != body || req.BodyFrames < 4 {
				t.Errorf("body: %d bytes in %d records", len(req.Body), req.BodyFrames)
			}
			if req.Params["REQUEST_METHOD"] != "POST" || req.Params["CONTENT_LENGTH"] != "200000" {
				t.Errorf("params: %q %q", req.Params["REQUEST_METHOD"], req.Params["CONTENT_LENGTH"])
			}
			if v, ok := req.Params["EMPTY"]; !ok || v != "" {
				t.Error("an empty parameter without if_not_empty must be sent")
			}
			if _, ok := req.Params["SKIPPED"]; ok {
				t.Error("if_not_empty parameter sent with an empty value")
			}
		})
	}
}

func TestFastCGIChunkedBodyGetsContentLength(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "") })
	h := NewFastCGI(s.Addr, nil, FastCGIOptions{Params: []FastCGIParam{param("CONTENT_LENGTH", "$content_length")}}, nil)
	for _, size := range []int{0, 5, maxBodyInMemory, maxBodyInMemory + 1, 3 * maxBodyInMemory} {
		body := strings.Repeat("x", size)
		r := httptest.NewRequest("POST", "/a.php", struct{ io.Reader }{strings.NewReader(body)})
		if r.ContentLength != -1 {
			t.Fatal("the test needs a body of unknown length")
		}
		if w := do(h, r); w.Code != 200 {
			t.Fatalf("size %d: status %d", size, w.Code)
		}
		req := s.Last(t)
		if string(req.Body) != body || req.Params["CONTENT_LENGTH"] != fmt.Sprint(size) && size > 0 {
			t.Errorf("size %d: got %d bytes, CONTENT_LENGTH %q", size, len(req.Body), req.Params["CONTENT_LENGTH"])
		}
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "crest-fastcgi-*")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

func TestFastCGIRequestHeaders(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "") })
	r := httptest.NewRequest("GET", "/a.php", nil)
	r.Host = "shop.example:8080"
	r.Header = http.Header{
		"X-Custom-Id": {"1", "2"}, "Cookie": {"a=1", "b=2"}, "Accept": {"*/*"},
		"Content-Type": {"text/x"}, "Content-Length": {"0"},
		"Proxy": {"http://evil:8080"}, "X_real_ip": {"6.6.6.6"}, "X-Real-Ip": {"10.0.0.1"},
		"X-Set": {"from client"},
	}
	do(NewFastCGI(s.Addr, nil, FastCGIOptions{Params: []FastCGIParam{param("HTTP_X_SET", "from config")}}, nil), r)
	got := s.Last(t).Params
	for name, want := range map[string]string{
		"HTTP_X_CUSTOM_ID": "1, 2", "HTTP_COOKIE": "a=1; b=2", "HTTP_ACCEPT": "*/*",
		"HTTP_HOST": "shop.example:8080", "HTTP_X_SET": "from config", "HTTP_X_REAL_IP": "10.0.0.1",
	} {
		if got[name] != want {
			t.Errorf("%s = %q, want %q", name, got[name], want)
		}
	}
	for _, name := range []string{"HTTP_PROXY", "HTTP_CONTENT_TYPE", "HTTP_CONTENT_LENGTH"} {
		if v, ok := got[name]; ok {
			t.Errorf("%s must not be sent, got %q", name, v)
		}
	}

	// an explicit parameter is the administrator's own choice
	do(NewFastCGI(s.Addr, nil, FastCGIOptions{Params: []FastCGIParam{param("HTTP_PROXY", "http://proxy.lan")}}, nil), r)
	if v := s.Last(t).Params["HTTP_PROXY"]; v != "http://proxy.lan" {
		t.Errorf("configured HTTP_PROXY = %q", v)
	}
	// defined but skipped as empty: the client's header still must not take over
	do(NewFastCGI(s.Addr, nil, FastCGIOptions{Params: []FastCGIParam{
		{Name: "HTTP_X_SET", Value: func(*http.Request) string { return "" }, IfNotEmpty: true},
	}}, nil), r)
	if v, ok := s.Last(t).Params["HTTP_X_SET"]; ok {
		t.Errorf("header replaced a parameter that was left out: %q", v)
	}
}

func TestFastCGIRejectsNULInPath(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "") })
	wantInternal(t, do(NewFastCGI(s.Addr, nil, FastCGIOptions{}, nil), httptest.NewRequest("GET", "/up/a.jpg%00.php", nil)), 400)
	if len(s.Requests()) != 0 {
		t.Error("the request reached the backend")
	}
}

// ---- responses ------------------------------------------------------------

func TestFastCGIResponseHeaders(t *testing.T) {
	split := func(s string) string { // one record per byte
		var b strings.Builder
		for i := range []byte(s) {
			b.WriteString(fcgitest.Frame(6, s[i:i+1]))
		}
		return b.String()
	}
	for _, c := range []struct {
		name, raw  string
		opts       FastCGIOptions
		code       int
		body       string
		header     http.Header
		absentKeys []string
	}{
		{name: "status", raw: fcgitest.OK("Status: 404 Not Found\r\nContent-Type: text/html", "gone"), code: 404, body: "gone",
			header: http.Header{"Content-Type": {"text/html"}}, absentKeys: []string{"Status"}},
		{name: "status without reason", raw: fcgitest.OK("status: 503", "x"), code: 503, body: "x"},
		{name: "bare newlines", raw: fcgitest.Frame(6, "Status: 201\nX-A: 1\n\nbody\r\n\r\nmore") + fcgitest.End(0), code: 201, body: "body\r\n\r\nmore", header: http.Header{"X-A": {"1"}}},
		{name: "one byte per record", raw: split("X-A:1\r\n\r\nab") + fcgitest.End(0), code: 200, body: "ab", header: http.Header{"X-A": {"1"}}},
		{name: "location implies 302", raw: fcgitest.OK("Location: /login", ""), code: 302, header: http.Header{"Location": {"/login"}}},
		{name: "explicit status wins over location", raw: fcgitest.OK("Location: /new\r\nStatus: 201 Created", ""), code: 201},
		{name: "repeated headers", raw: fcgitest.OK("Set-Cookie: a=1\r\nSet-Cookie: b=2; path=/", ""), code: 200, header: http.Header{"Set-Cookie": {"a=1", "b=2; path=/"}}},
		{name: "empty header", raw: fcgitest.Frame(6, "\r\nbody") + fcgitest.End(0), code: 200, body: "body"},
		{name: "forged markers", raw: fcgitest.OK("X-Crest-Internal: 1\r\nX-Crest-Pass-Error: 1\r\nStatus: 500", "x"), code: 500, body: "x",
			absentKeys: []string{InternalErrorHeader, PassErrorHeader}},
		{name: "hidden by default", raw: fcgitest.OK("X-Accel-Redirect: /x\r\nX-Accel-Expires: 1\r\nX-Accel-Buffering: no\r\nX-Powered-By: PHP/8\r\nConnection: close\r\nTransfer-Encoding: chunked", "b"),
			code: 200, body: "b", header: http.Header{"X-Powered-By": {"PHP/8"}},
			absentKeys: []string{"X-Accel-Redirect", "X-Accel-Expires", "X-Accel-Buffering", "Connection", "Transfer-Encoding"}},
		{name: "hide and pass", raw: fcgitest.OK("X-Accel-Expires: 1\r\nX-Powered-By: PHP/8", "b"), code: 200, body: "b",
			opts:   FastCGIOptions{HideHeaders: []string{"x-powered-by"}, PassHeaders: []string{"X-Accel-Expires"}},
			header: http.Header{"X-Accel-Expires": {"1"}}, absentKeys: []string{"X-Powered-By"}},
		{name: "surplus body cut at content length", raw: fcgitest.OK("Content-Length: 3", "abcdef"), code: 200, body: "abc"},
		{name: "invalid content length dropped", raw: fcgitest.OK("Content-Length: nope", "abc"), code: 200, body: "abc", absentKeys: []string{"Content-Length"}},
		{name: "closed after stdout end", raw: fcgitest.Frame(6, "A: b\r\n\r\nx") + fcgitest.Frame(6, ""), code: 200, body: "x"},
		{name: "management record ignored", raw: strings.Replace(fcgitest.Frame(11, "12345678"), "\x00\x01", "\x00\x00", 1) + fcgitest.OK("A: b", "x"), code: 200, body: "x"},
		{name: "no body with 304", raw: fcgitest.OK("Status: 304", "stray"), code: 304},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return c.raw })
			var log lockedBuffer
			w := do(NewFastCGI(s.Addr, nil, c.opts, logging.OpenErrorWriter(&log, logging.LevelInfo)), httptest.NewRequest("GET", "/a.php", nil))
			if w.Code != c.code || w.Body.String() != c.body {
				t.Errorf("got %d %q, want %d %q (log: %s)", w.Code, w.Body, c.code, c.body, log.String())
			}
			for k, want := range c.header {
				if got := w.Header()[k]; strings.Join(got, "|") != strings.Join(want, "|") {
					t.Errorf("%s = %q, want %q", k, got, want)
				}
			}
			for _, k := range c.absentKeys {
				if v, ok := w.Header()[http.CanonicalHeaderKey(k)]; ok {
					t.Errorf("%s passed on: %q", k, v)
				}
			}
			if log.String() != "" {
				t.Errorf("unexpected log output: %s", log.String())
			}
		})
	}
}

func TestFastCGIBadResponses(t *testing.T) {
	for name, raw := range map[string]string{
		"connection closed at once":   "",
		"closed inside the header":    fcgitest.Frame(6, "Status: 200 OK\r\n"),
		"ended inside the header":     fcgitest.Frame(6, "Status: 200 OK\r\n") + fcgitest.Frame(6, "") + fcgitest.End(0),
		"no output at all":            fcgitest.End(0),
		"rejected as overloaded":      fcgitest.End(2),
		"cannot multiplex":            fcgitest.Frame(6, "") + fcgitest.End(1),
		"unknown role":                fcgitest.End(3),
		"not FastCGI":                 "HTTP/1.1 400 Bad Request\r\n\r\n",
		"other request id":            strings.Replace(fcgitest.OK("A: b", "x"), "\x01\x06\x00\x01", "\x01\x06\x00\x02", 1),
		"unknown record type":         fcgitest.Frame(99, "x"),
		"truncated END_REQUEST":       fcgitest.Frame(3, "123"),
		"header line without a colon": fcgitest.OK("A: b\r\nPHP Warning", "x"),
		"invalid header name":         fcgitest.OK("A b: c", "x"),
		"invalid status":              fcgitest.OK("Status: abc", "x"),
		"informational status":        fcgitest.OK("Status: 100 Continue", "x"),
		"status out of range":         fcgitest.OK("Status: 1000", "x"),
		"oversized header":            strings.Repeat(fcgitest.Frame(6, "A: "+strings.Repeat("x", 60000)+"\r\n"), 20) + fcgitest.OK("A: b", "x"),
	} {
		t.Run(name, func(t *testing.T) {
			s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return raw })
			var log lockedBuffer
			w := do(NewFastCGI(s.Addr, nil, FastCGIOptions{}, logging.OpenErrorWriter(&log, logging.LevelError)), httptest.NewRequest("GET", "/a.php", nil))
			wantInternal(t, w, 502)
			if !strings.Contains(log.String(), "fastcgi error for GET /a.php") {
				t.Errorf("error not logged: %q", log.String())
			}
		})
	}
}

// Once the header is out the only way to report a failure is to break off the
// connection; anything else would pass a cut-off page as complete.
func TestFastCGITruncatedBodyAborts(t *testing.T) {
	for name, raw := range map[string]string{
		"closed midway":            fcgitest.Frame(6, "A: b\r\n\r\npartial"),
		"protocol error midway":    fcgitest.Frame(6, "A: b\r\n\r\npartial") + fcgitest.End(2),
		"short of content length":  fcgitest.OK("Content-Length: 100", "partial"),
		"closed inside a record":   fcgitest.Frame(6, "A: b\r\n\r\npartial")[:20],
		"closed inside the header": fcgitest.Frame(6, "A: b\r\n\r\npartial") + "\x01\x06\x00",
	} {
		t.Run(name, func(t *testing.T) {
			s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return raw })
			ts := httptest.NewServer(NewFastCGI(s.Addr, nil, FastCGIOptions{}, nil))
			defer ts.Close()
			resp, err := http.Post(ts.URL+"/a.php", "text/plain", strings.NewReader("body"))
			if err != nil {
				return // broken off before the header reached the client
			}
			defer resp.Body.Close()
			if b, err := io.ReadAll(resp.Body); err == nil {
				t.Errorf("a truncated response arrived as complete: %d %q", resp.StatusCode, b)
			}
		})
	}
}

func TestFastCGIStderr(t *testing.T) {
	const msg = "PHP message: PHP Warning:  Undefined variable $x in /srv/a.php on line 3"
	run := func(raw string) string {
		s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return raw })
		var log lockedBuffer
		w := do(NewFastCGI(s.Addr, nil, FastCGIOptions{}, logging.OpenErrorWriter(&log, logging.LevelError)), httptest.NewRequest("GET", "/a.php", nil))
		if w.Code != 200 || w.Body.String() != "body" {
			t.Errorf("got %d %q", w.Code, w.Body)
		}
		return log.String()
	}
	got := run(fcgitest.Frame(7, msg[:20]) + fcgitest.Frame(7, msg[20:]+"\n") + fcgitest.Frame(7, "") + fcgitest.Frame(6, "A: b\r\n\r\nbo") + fcgitest.Frame(7, "late") + fcgitest.Frame(6, "dy") + fcgitest.End(0))
	if !strings.Contains(got, "[error] FastCGI sent in stderr: \""+msg+"\" for GET /a.php") || !strings.Contains(got, `"late"`) {
		t.Errorf("stderr not logged: %q", got)
	}

	flood := strings.Repeat(fcgitest.Frame(7, strings.Repeat("e", 50000)), 40) // 2 MB
	got = run(flood + fcgitest.OK("A: b", "body"))
	if n := strings.Count(got, "e"); n < maxFastCGIStderr || n > maxFastCGIStderr+100 {
		t.Errorf("%d bytes of stderr logged, want about %d", n, maxFastCGIStderr)
	}
	if strings.Count(got, "further output dropped") != 1 {
		t.Error("the cut must be marked once")
	}
}

func TestFastCGIStreamsUnbuffered(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	next := make(chan string)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		fcgitest.ReadRequest(bufio.NewReader(c))
		for s := range next {
			io.WriteString(c, s)
		}
	}()
	ts := httptest.NewServer(NewFastCGI(ln.Addr().String(), nil, FastCGIOptions{}, nil))
	defer ts.Close()
	go func() { next <- fcgitest.Frame(6, "x-accel-buffering: NO\r\n\r\n") }()
	resp, err := http.Get(ts.URL + "/sse.php") // returns once the header is flushed
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 16)
	for _, ev := range []string{"event1", "event2"} {
		next <- fcgitest.Frame(6, ev)
		if n, err := resp.Body.Read(buf); err != nil || string(buf[:n]) != ev {
			t.Fatalf("got %q %v, want %q before the response ends", buf[:n], err, ev)
		}
	}
	next <- fcgitest.End(0)
	close(next)
	if b, err := io.ReadAll(resp.Body); err != nil || len(b) != 0 {
		t.Errorf("end of stream: %q %v", b, err)
	}
}

func TestFastCGIAnswersBeforeBodyIsRead(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		fcgitest.ReadRecord(bufio.NewReader(c)) // BEGIN_REQUEST only
		io.WriteString(c, fcgitest.OK("Status: 403", strings.Repeat("d", 300)))
		time.Sleep(300 * time.Millisecond) // do not reset the connection yet
	}()
	r := httptest.NewRequest("POST", "/a.php", bytes.NewReader(make([]byte, 20<<20)))
	if w := do(NewFastCGI(ln.Addr().String(), nil, FastCGIOptions{KeepConn: true}, nil), r); w.Code != 403 || w.Body.Len() != 300 {
		t.Errorf("early answer lost: %d, %d bytes", w.Code, w.Body.Len())
	}
}

// ---- errors, timeouts and failover ----------------------------------------

func TestFastCGITimeouts(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() // accepts into the backlog, never answers
	h := NewFastCGI(ln.Addr().String(), nil, FastCGIOptions{ReadTimeout: 50 * time.Millisecond}, nil)
	wantInternal(t, do(h, httptest.NewRequest("GET", "/a.php", nil)), 504)

	h = NewFastCGI(ln.Addr().String(), nil, FastCGIOptions{SendTimeout: 50 * time.Millisecond}, nil)
	wantInternal(t, do(h, httptest.NewRequest("POST", "/a.php", bytes.NewReader(make([]byte, 64<<20)))), 504)

	h = NewFastCGI("192.0.2.1:9000", nil, FastCGIOptions{ConnectTimeout: time.Second}, nil)
	h.dial = func(context.Context, string, string) (net.Conn, error) { return nil, context.DeadlineExceeded }
	wantInternal(t, do(h, httptest.NewRequest("GET", "/a.php", nil)), 504)

	wantInternal(t, do(NewFastCGI(deadAddr(t), nil, FastCGIOptions{}, nil), httptest.NewRequest("GET", "/a.php", nil)), 502)
	wantInternal(t, do(NewFastCGI("unix:/nonexistent/php.sock", nil, FastCGIOptions{}, nil), httptest.NewRequest("GET", "/a.php", nil)), 502)
}

type slowBody struct {
	chunks int
	delay  time.Duration
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.chunks == 0 {
		return 0, io.EOF
	}
	b.chunks--
	time.Sleep(b.delay)
	p[0] = 'x'
	return 1, nil
}

// The read timeout is about the backend; a slow upload is not its fault.
func TestFastCGIReadTimeoutStartsAfterUpload(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "ok") })
	r := httptest.NewRequest("POST", "/a.php", &slowBody{chunks: 6, delay: 40 * time.Millisecond})
	r.ContentLength = 6
	h := NewFastCGI(s.Addr, nil, FastCGIOptions{ReadTimeout: 120 * time.Millisecond}, nil)
	if w := do(h, r); w.Code != 200 {
		t.Errorf("slow upload answered with %d", w.Code)
	}
}

func TestFastCGIBodyTooLarge(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "ok") })
	for name, length := range map[string]int64{"streamed": 1 << 20, "chunked": -1} {
		b := &upstream.Backend{Addr: s.Addr}
		pool := upstream.NewRoundRobin([]*upstream.Backend{b})
		h := NewFastCGI("", pool, FastCGIOptions{}, nil)
		r := httptest.NewRequest("POST", "/a.php", bytes.NewReader(make([]byte, 1<<20)))
		r.ContentLength = length
		r.Body = http.MaxBytesReader(httptest.NewRecorder(), r.Body, 100000)
		wantInternal(t, do(h, r), 413)
		if _, err := pool.Next(""); err != nil {
			t.Errorf("%s: an oversized upload took the backend out of rotation", name)
		}
	}
}

func TestFastCGIFailover(t *testing.T) {
	good := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "good") })
	sock := fcgitest.NewServer(t, "unix", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "good") })
	drops := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return "" })
	pool := func(addrs ...string) upstream.Pool {
		var bs []*upstream.Backend
		for _, a := range addrs {
			bs = append(bs, &upstream.Backend{Addr: a})
		}
		return upstream.NewRoundRobin(bs)
	}
	request := func(method string, body io.Reader) *http.Request {
		return vars.WithExtras(httptest.NewRequest(method, "/a.php", body), nil)
	}
	for _, c := range []struct {
		name string
		pool upstream.Pool
		r    *http.Request
		code int
		addr string
		body string
	}{
		{"GET after refused connection", pool(deadAddr(t), good.Addr), request("GET", nil), 200, good.Addr, ""},
		{"to a unix socket", pool(deadAddr(t), sock.Addr), request("GET", nil), 200, sock.Addr, ""},
		{"from a missing unix socket", pool("unix:/nonexistent/x.sock", good.Addr), request("GET", nil), 200, good.Addr, ""},
		{"POST after refused connection", pool(deadAddr(t), good.Addr), request("POST", strings.NewReader("payload")), 200, good.Addr, "payload"},
		{"GET after dropped request", pool(drops.Addr, good.Addr), request("GET", nil), 200, good.Addr, ""},
		{"spooled PUT after dropped request", pool(drops.Addr, good.Addr), request("PUT", struct{ io.Reader }{strings.NewReader("chunked")}), 200, good.Addr, "chunked"},
		// the backend may have run these; repeating them could do harm
		{"POST after dropped request", pool(drops.Addr, good.Addr), request("POST", struct{ io.Reader }{strings.NewReader("x")}), 502, drops.Addr, ""},
		{"streamed PUT after dropped request", pool(drops.Addr, good.Addr), request("PUT", strings.NewReader("x")), 502, drops.Addr, ""},
		{"all down", pool(deadAddr(t), deadAddr(t)), request("GET", nil), 502, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := do(NewFastCGI("", c.pool, FastCGIOptions{}, nil), c.r)
			if c.code != 200 {
				wantInternal(t, w, c.code)
			} else if w.Code != 200 || w.Body.String() != "good" {
				t.Fatalf("got %d %q", w.Code, w.Body)
			}
			if got := vars.UpstreamAddr(c.r); c.addr != "" && got != c.addr {
				t.Errorf("$upstream_addr = %q, want %q", got, c.addr)
			}
			if c.addr == good.Addr && c.body != "" && string(good.Last(t).Body) != c.body {
				t.Errorf("body after failover: %q", good.Last(t).Body)
			}
		})
	}
}

func TestFastCGILeastConnReleased(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "ok") })
	a, b := &upstream.Backend{Addr: s.Addr}, &upstream.Backend{Addr: s.Addr}
	pool := upstream.NewLeastConn([]*upstream.Backend{a, b})
	h := NewFastCGI("", pool, FastCGIOptions{}, nil)
	for i := 0; i < 3; i++ {
		do(h, httptest.NewRequest("GET", "/a.php", nil))
	}
	if first, _ := pool.Next(""); first != a {
		t.Error("finished requests still count as active")
	}
}

func TestFastCGIClientGoneIsNotABackendFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	pool := upstream.NewRoundRobin([]*upstream.Backend{{Addr: ln.Addr().String()}})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	do(NewFastCGI("", pool, FastCGIOptions{}, nil), httptest.NewRequest("GET", "/a.php", nil).WithContext(ctx))
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the request outlived its client by %v", d)
	}
	if _, err := pool.Next(""); err != nil {
		t.Error("a client that went away took the backend out of rotation")
	}
}

// ---- connection reuse -----------------------------------------------------

func TestFastCGIKeepConn(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string { return fcgitest.OK("A: b", string(r.Body)) })
	h := NewFastCGI(s.Addr, nil, FastCGIOptions{KeepConn: true}, nil)
	get := func(method, body string) {
		t.Helper()
		if w := do(h, httptest.NewRequest(method, "/a.php", strings.NewReader(body))); w.Code != 200 || w.Body.String() != body && method != "HEAD" {
			t.Fatalf("got %d, %d bytes", w.Code, w.Body.Len())
		}
	}
	for i := 0; i < 5; i++ {
		get("GET", "")
		get("POST", strings.Repeat("b", 100000))
	}
	for _, r := range s.Requests() {
		if r.Conn != 1 || r.Flags != 1 {
			t.Fatalf("request on connection %d with flags %d, want one reused connection", r.Conn, r.Flags)
		}
	}

	// The backend drops idle connections, as php-fpm does with max_requests.
	s.CloseConns()
	waitUntil(t, "the closed connection to leave the pool", func() bool {
		h.idle.mu.Lock()
		defer h.idle.mu.Unlock()
		return len(h.idle.conns[s.Addr]) == 0
	})
	get("POST", "again")
	if c := s.Last(t).Conn; c != 2 {
		t.Errorf("request after the drop used connection %d", c)
	}

	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "Close to release the idle connections", func() bool { return s.Open() == 0 })
	get("GET", "") // a request that outlives the instance still works
	waitUntil(t, "a connection returned after Close to be closed", func() bool { return s.Open() == 0 })
}

func TestFastCGIIdlePoolIsBounded(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return fcgitest.OK("A: b", "ok") })
	h := NewFastCGI(s.Addr, nil, FastCGIOptions{KeepConn: true, Keepalive: 2}, nil)
	defer h.Close()
	var conns []*fcgiConn
	for i := 0; i < 5; i++ {
		nc, err := net.Dial("tcp", s.Addr)
		if err != nil {
			t.Fatal(err)
		}
		c := newFCGIConn(nc, s.Addr)
		c.opts = &h.opts
		conns = append(conns, c)
	}
	waitUntil(t, "the connections to be accepted", func() bool { return s.Open() == 5 })
	for _, c := range conns {
		h.idle.put(c)
	}
	waitUntil(t, "surplus connections to close", func() bool { return s.Open() == 2 })
	if w := do(h, httptest.NewRequest("GET", "/a.php", nil)); w.Code != 200 || s.Last(t).Conn > 5 {
		t.Errorf("status %d on connection %d, want a pooled one", w.Code, s.Last(t).Conn)
	}
}

// A php-fpm worker is bound to its connection until that is closed. With more
// clients than workers, idle connections must not keep the workers from the
// requests queuing for them, even if another location left them behind.
func TestFastCGIIdleConnectionsDoNotStarveWorkers(t *testing.T) {
	const workers, clients, each = 3, 20, 10
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for i := 0; i < workers; i++ {
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				for br := bufio.NewReader(c); ; {
					if _, err := fcgitest.ReadRequest(br); err != nil {
						break
					}
					io.WriteString(c, fcgitest.OK("A: b", "ok"))
				}
				c.Close()
			}
		}()
	}
	pool := NewFastCGIPool()
	defer pool.Close()
	var locations []*FastCGI
	for i := 0; i < 3; i++ {
		locations = append(locations, NewFastCGI(ln.Addr().String(), nil, FastCGIOptions{KeepConn: true, Idle: pool}, nil))
	}
	start := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < each; j++ {
				if w := do(locations[(i+j)%len(locations)], httptest.NewRequest("GET", "/a.php", nil)); w.Code != 200 {
					t.Errorf("status %d", w.Code)
				}
			}
		}(i)
	}
	wg.Wait()
	if d := time.Since(start); d > fastCGIIdleTimeout/4 {
		t.Errorf("%d requests took %v: they waited for idle connections to expire", clients*each, d)
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if len(pool.waiting) != 0 {
		t.Errorf("requests still counted as waiting: %v", pool.waiting)
	}
}

// A connection that dies between being picked and being used must not surface
// as an error, nor count against the backend.
func TestFastCGIStaleConnectionRetried(t *testing.T) {
	n := 0
	s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string {
		if n++; n == 2 {
			return "" // accepted on the reused connection, then closed
		}
		return fcgitest.OK("A: b", "ok")
	})
	h := NewFastCGI(s.Addr, nil, FastCGIOptions{KeepConn: true}, nil)
	defer h.Close()
	s.Respond = func(inner func(*fcgitest.Request) string) func(*fcgitest.Request) string {
		return func(r *fcgitest.Request) string {
			out := inner(r)
			if out == "" {
				r.Flags = 0 // makes the mock close
			}
			return out
		}
	}(s.Respond)
	for i := 0; i < 3; i++ {
		if w := do(h, httptest.NewRequest("GET", "/a.php", nil)); w.Code != 200 {
			t.Fatalf("request %d: %d", i, w.Code)
		}
	}
	if got := len(s.Requests()); got != 4 {
		t.Errorf("%d requests reached the backend, want 3 plus one retry", got)
	}
}

func TestFastCGIUnfinishedConnectionIsNotReused(t *testing.T) {
	for name, tc := range map[string]struct{ method, raw string }{
		"head":      {"HEAD", fcgitest.OK("A: b", strings.Repeat("x", 100))},
		"304":       {"GET", fcgitest.OK("Status: 304", "")},
		"bad reply": {"GET", fcgitest.OK("bad", "")},
	} {
		s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return tc.raw })
		h := NewFastCGI(s.Addr, nil, FastCGIOptions{KeepConn: true}, nil)
		do(h, httptest.NewRequest(tc.method, "/a.php", nil))
		do(h, httptest.NewRequest(tc.method, "/a.php", nil))
		for i, r := range s.Requests() {
			if r.Conn != i+1 {
				t.Errorf("%s: a connection with unread data was reused", name)
			}
		}
		h.Close()
	}
}

func TestFastCGIConcurrent(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string { return fcgitest.OK("A: b", r.Params["ID"]+":"+string(r.Body)) })
	h := NewFastCGI(s.Addr, nil, FastCGIOptions{KeepConn: true, Params: []FastCGIParam{param("ID", "$arg_id")}}, nil)
	ts := httptest.NewServer(WrapProxyBuffering(h, BufferOptions{}))
	defer ts.Close()
	defer h.Close()
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := strings.Repeat(fmt.Sprint(i%10), 1000*i)
			resp, err := http.Post(fmt.Sprintf("%s/a.php?id=%d", ts.URL, i), "text/plain", strings.NewReader(body))
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			if b, err := io.ReadAll(resp.Body); err != nil || string(b) != fmt.Sprintf("%d:%s", i, body) {
				t.Errorf("request %d got a wrong answer (%d bytes, %v)", i, len(b), err)
			}
		}(i)
	}
	wg.Wait()
}

func TestStaticIndexURI(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"docs", "empty", "dir/index.php"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"index.php", "docs/index.html", "dir/index.html", "secret.php"} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(f)), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st := &Static{Root: root, Prefix: "/", Index: []string{"index.php", "index.html"}}
	for in, want := range map[string]string{
		"/": "/index.php", "//": "/index.php", "/docs/": "/docs/index.html", "/x/..//docs/": "/docs/index.html",
		"/dir/": "/dir/index.html", // index.php is a directory there
		"/docs": "", "/empty/": "", "/missing/": "", "/secret.php/": "",
	} {
		if got, ok := st.IndexURI(in); got != want || ok != (want != "") {
			t.Errorf("IndexURI(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
	st.Index = []string{"none.html", "/index.php"}
	if got, _ := st.IndexURI("/empty/"); got != "/index.php" {
		t.Errorf("absolute index: %q", got)
	}
	alias := &Static{Alias: filepath.Join(root, "docs"), Prefix: "/d/", Index: []string{"index.html"}}
	if got, _ := alias.IndexURI("/d/"); got != "/d/index.html" {
		t.Errorf("index under an alias: %q", got)
	}
	// a file is not a directory, however the request spells it
	for _, target := range []string{"/secret.php/", "/secret.php/.", "/secret.php/x/..", "/secret.php%5C", "/secret.php/x"} {
		if w := do(st, httptest.NewRequest("GET", target, nil)); w.Code != 404 {
			t.Errorf("%s: %d %q", target, w.Code, w.Body)
		}
	}
}

func TestWindowsAlias(t *testing.T) {
	for p, want := range map[string]bool{
		"/index.php": false, "/a.b/c": false, "/": false, "/.well-known/x": false,
		"/index.php.": true, "/index.php ": true, "/index.php::$DATA": true, "/dir./x": true, "/a:b": true,
	} {
		if got := windowsAlias(p); got != want {
			t.Errorf("windowsAlias(%q) = %v", p, got)
		}
	}
}

func TestFastCGIErrorKinds(t *testing.T) {
	if isTimeout(errors.New("x")) || !isTimeout(&fcgiError{err: fmt.Errorf("w: %w", os.ErrDeadlineExceeded)}) {
		t.Error("timeouts are recognized through wrapping")
	}
}
