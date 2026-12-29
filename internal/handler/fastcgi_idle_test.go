package handler

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"crest/internal/cache"
	"crest/internal/fcgitest"
	"crest/internal/upstream"
)

func tcpPair(t *testing.T) (client *fcgiConn, server net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	nc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server, err = ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close(); server.Close() })
	client = newFCGIConn(nc, ln.Addr().String())
	client.opts = &FastCGIOptions{SendTimeout: time.Second, ReadTimeout: time.Second}
	return client, server
}

func TestFastCGIConnQuiet(t *testing.T) {
	c, s := tcpPair(t)
	if !c.quiet() || !c.quiet() {
		t.Fatal("an open, idle connection is not usable")
	}
	io.WriteString(s, "x")
	waitUntil(t, "unasked data to be noticed", func() bool { return !c.quiet() })

	c, s = tcpPair(t)
	s.Close()
	waitUntil(t, "the close to be noticed", func() bool { return !c.quiet() })
	if c.quiet() {
		t.Error("a closed connection came back to life")
	}

	c, s = tcpPair(t)
	s.(*net.TCPConn).SetLinger(0)
	s.Close()
	waitUntil(t, "the reset to be noticed", func() bool { return !c.quiet() })
}

// A POST is only sent again if the backend's system never took any of it.
func TestFastCGIUndelivered(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("not known on this system")
	}
	request := make([]byte, 300)
	for name, tc := range map[string]struct {
		read   int // bytes the backend reads before it closes; -1: it closes first
		writes int
		want   bool
	}{
		"closed first":             {-1, 1, true},
		"closed first, two writes": {-1, 2, true},
		"read":                     {300, 1, false},
		"read in part":             {100, 1, false},
		"second write unread":      {300, 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, s := tcpPair(t)
			// an earlier request on the same connection must not count
			c.Write(request[:50])
			io.ReadFull(s, make([]byte, 50))
			c.wrote.Store(0)
			if tc.read < 0 {
				s.Close()
				waitUntil(t, "the close", func() bool { return !c.quiet() })
			}
			c.Write(request)
			if tc.read > 0 {
				io.ReadFull(s, make([]byte, tc.read))
				s.Close()
				waitUntil(t, "the close", func() bool { return !c.quiet() })
			}
			for i := 1; i < tc.writes; i++ {
				c.Write(request) // may fail
			}
			for i := 0; i < 3; i++ { // before and after the reset arrives
				if got := c.undelivered(); got != tc.want {
					t.Fatalf("undelivered = %v, want %v", got, tc.want)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

// A backend may close an idle connection at any time. Losing a request to that is
// no reason to take it out of rotation; dropping one on a new connection is.
func TestFastCGIStaleConnectionDoesNotCountAsFailure(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		if r.Params["REQUEST_METHOD"] == "POST" {
			r.Flags = 0
			return ""
		}
		return fcgitest.OK("A: b", "ok")
	})
	pool := upstream.NewRoundRobin([]*upstream.Backend{{Addr: s.Addr, MaxFails: 1, FailTimeout: time.Minute}})
	h := NewFastCGI("", pool, FastCGIOptions{KeepConn: true, Params: []FastCGIParam{param("REQUEST_METHOD", "$request_method")}}, nil)
	defer h.Close()
	send := func(method string) *httptest.ResponseRecorder {
		return do(h, httptest.NewRequest(method, "/a.php", strings.NewReader("body")))
	}
	if w := send("GET"); w.Code != 200 {
		t.Fatalf("warm-up: %d", w.Code)
	}
	wantInternal(t, send("POST"), 502) // read by the backend, so not repeated
	if w := send("GET"); w.Code != 200 {
		t.Errorf("the backend was taken out of rotation: %d", w.Code)
	}
	if n := len(s.Requests()); n != 3 {
		t.Errorf("the backend got %d requests, want 3", n)
	}
	h.idle.Close() // from here on every connection is new
	wantInternal(t, send("POST"), 502)
	if _, err := pool.Next(""); err == nil {
		t.Error("a request dropped on a new connection must count as a failure")
	}
}

func TestFastCGIShortBody(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string { return fcgitest.OK("A: b", string(r.Body)) })
	h := NewFastCGI(s.Addr, nil, FastCGIOptions{}, nil)
	for _, n := range []int{1, 7, 8, maxInlineBody - 1, maxInlineBody, maxInlineBody + 1} {
		body := strings.Repeat("b", n)
		if w := do(h, httptest.NewRequest("POST", "/a.php", strings.NewReader(body))); w.Code != 200 || w.Body.String() != body {
			t.Errorf("%d bytes: status %d, %d bytes echoed", n, w.Code, w.Body.Len())
		}
	}
	// the client breaks off: nothing may reach the backend, nor may it be blamed
	before := len(s.Requests())
	r := httptest.NewRequest("POST", "/a.php", strings.NewReader("abc"))
	r.ContentLength = 10
	wantInternal(t, do(h, r), 400)
	r = httptest.NewRequest("POST", "/a.php", strings.NewReader("0123456789"))
	r.Body = http.MaxBytesReader(httptest.NewRecorder(), r.Body, 5)
	wantInternal(t, do(h, r), 413)
	if n := len(s.Requests()); n != before {
		t.Errorf("%d incomplete requests reached the backend", n-before)
	}
}

func TestWrapCacheChecksEverySetCookie(t *testing.T) {
	c, err := cache.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	h := WrapCache(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n++
		w.Header()["Set-Cookie"] = []string{"", "session=1"}
	}), c, []CacheValid{{Codes: map[int]bool{-1: true}, TTL: time.Minute}})
	for i := 0; i < 2; i++ {
		if w := do(h, httptest.NewRequest("GET", "/", nil)); w.Header().Get("X-Cache-Status") == "HIT" {
			t.Error("one client's cookie was served to another")
		}
	}
	if n != 2 {
		t.Errorf("the backend got %d requests, want 2", n)
	}
}
