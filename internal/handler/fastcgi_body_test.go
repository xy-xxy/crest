package handler

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"crest/internal/cache"
	"crest/internal/fcgitest"
	"crest/internal/upstream"
	"crest/internal/vars"
)

// watchedBody notices reads that outlast the handler. The plain counter lets the
// race detector find those that merely lack synchronization with its end.
type watchedBody struct {
	io.ReadCloser
	reads    int
	pending  atomic.Int32
	returned atomic.Bool
	late     atomic.Bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	b.pending.Add(1)
	defer b.pending.Add(-1)
	if b.returned.Load() {
		b.late.Store(true)
	}
	b.reads++
	return b.ReadCloser.Read(p)
}

// watchBody fails the test if h returns while the request body is being read, or
// reads it later, or if a request starts with a context that has been canceled by
// what an earlier one left behind on the connection.
func watchBody(t *testing.T, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.Context().Err(); err != nil {
			t.Errorf("%s %s began with a dead context: %v", r.Method, r.URL.Path, err)
		}
		r = vars.WithExtras(r, nil)
		vars.SetClient(r, w)
		b := &watchedBody{ReadCloser: r.Body}
		r.Body = b
		t.Cleanup(func() {
			if b.late.Load() {
				t.Errorf("%s %s: the body was read after the handler had returned", r.Method, r.URL.Path)
			}
		})
		h.ServeHTTP(w, r)
		b.returned.Store(true)
		if n := b.pending.Load(); n != 0 {
			t.Errorf("%s %s: the handler returned during a read of the body", r.Method, r.URL.Path)
		}
		b.reads++
	})
}

// An application may answer, or die, long before an upload is complete. The server
// reuses the body's buffers, and reads the next request from the same connection,
// as soon as the handler has returned.
func TestFastCGIBodyIsNotReadAfterHandler(t *testing.T) {
	const chunk = 4 << 10
	for _, tc := range []struct {
		name, raw string
		code      int
		body      string
	}{
		{"answer", fcgitest.OK("Status: 401\r\nContent-Type: text/plain", "log in"), 401, "log in"},
		{"redirect", fcgitest.OK("Location: /login", ""), 302, ""},
		{"bad header", fcgitest.OK("nonsense", ""), 502, "502 Bad Gateway\n"},
		{"hangup", "", 502, "502 Bad Gateway\n"},
	} {
		for _, up := range []struct {
			name             string
			size, stop       int  // the client sends stop of the size bytes it declared
			untilAnswer      bool // and no more once it sees the answer
			requests         int  // on one connection
			closeAfterAnswer bool
		}{
			// net/http skips up to 256 KiB of an unread body and keeps the connection
			{"slow", 128 << 10, 128 << 10, false, 3, false},
			{"large", 1 << 20, 1 << 20, false, 1, true},
			{"like curl", 4 << 20, 4 << 20, true, 1, true},
			{"stalled", 1 << 20, 40 << 10, false, 1, true},
		} {
			for _, keep := range []bool{false, true} {
				for _, buffering := range []bool{false, true} {
					tc, up, keep, buffering := tc, up, keep, buffering
					if up.name == "stalled" && tc.name == "answer" && !buffering {
						// Unbuffered, the header goes out with the first bytes of the
						// page, and net/http does not send it during a read of the body.
						continue
					}
					t.Run(fmt.Sprintf("%s/%s/keep_conn=%v/buffering=%v", tc.name, up.name, keep, buffering), func(t *testing.T) {
						t.Parallel()
						f := NewFastCGI(fcgitest.NewHastyServer(t, tc.raw), nil, FastCGIOptions{KeepConn: keep}, nil)
						defer f.Close()
						var h http.Handler = f
						if buffering {
							h = WrapProxyBuffering(h, BufferOptions{})
						}
						ts := httptest.NewServer(watchBody(t, h))
						defer ts.Close()
						c, err := net.Dial("tcp", ts.Listener.Addr().String())
						if err != nil {
							t.Fatal(err)
						}
						defer c.Close()
						c.SetDeadline(time.Now().Add(10 * time.Second))
						br := bufio.NewReader(c)
						for i := 0; i < up.requests; i++ {
							sent, answered := make(chan struct{}), make(chan struct{})
							go func() {
								defer close(sent)
								fmt.Fprintf(c, "POST /%d.php HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", i, up.size)
								for n := 0; n < up.stop; n += chunk {
									if up.untilAnswer {
										select {
										case <-answered:
											return
										default:
										}
									}
									if _, err := c.Write(bytes.Repeat([]byte("x"), chunk)); err != nil {
										return // the server need not take all of it
									}
									time.Sleep(3 * time.Millisecond)
								}
							}()
							resp, err := http.ReadResponse(br, nil)
							close(answered)
							if err != nil {
								t.Fatalf("request %d: no response: %v", i, err)
							}
							b, err := io.ReadAll(resp.Body)
							if resp.StatusCode != tc.code || string(b) != tc.body || err != nil {
								t.Fatalf("request %d: got %d %q (%v), want %d %q", i, resp.StatusCode, b, err, tc.code, tc.body)
							}
							if resp.Close != up.closeAfterAnswer {
								t.Fatalf("request %d: Connection: close is %v, want %v", i, resp.Close, up.closeAfterAnswer)
							}
							<-sent
						}
					})
				}
			}
		}
	}
}

// Ordinary clients, whose connections are shared by successive uploads.
func TestFastCGIEarlyAnswersOnSharedConnections(t *testing.T) {
	for _, keep := range []bool{false, true} {
		for name, raw := range map[string]string{"answer": fcgitest.OK("Status: 403", "no"), "hangup": ""} {
			keep, raw := keep, raw
			t.Run(fmt.Sprintf("%s/keep_conn=%v", name, keep), func(t *testing.T) {
				t.Parallel()
				f := NewFastCGI(fcgitest.NewHastyServer(t, raw), nil, FastCGIOptions{KeepConn: keep}, nil)
				defer f.Close()
				ts := httptest.NewServer(watchBody(t, f))
				defer ts.Close()
				want := 403
				if raw == "" {
					want = 502
				}
				for i := 0; i < 12; i++ {
					size := int64(80<<10 + i*7919)
					req, err := http.NewRequest("POST", ts.URL+"/a.php", io.LimitReader(&trickle{}, size))
					if err != nil {
						t.Fatal(err)
					}
					req.ContentLength = size
					resp, err := ts.Client().Do(req)
					if err != nil {
						t.Fatalf("upload %d: %v", i, err)
					}
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if resp.StatusCode != want {
						t.Fatalf("upload %d: status %d, want %d", i, resp.StatusCode, want)
					}
				}
			})
		}
	}
}

// trickle is an endless body that arrives in small pieces.
type trickle struct{ n int }

func (b *trickle) Read(p []byte) (int, error) {
	if b.n++; b.n%4 == 0 {
		time.Sleep(time.Millisecond)
	}
	if len(p) > 8<<10 {
		p = p[:8<<10]
	}
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

// HTTP/2 has no connection to give up, only the stream.
func TestFastCGIEarlyAnswerHTTP2(t *testing.T) {
	for _, keep := range []bool{false, true} {
		f := NewFastCGI(fcgitest.NewHastyServer(t, fcgitest.OK("Status: 401", "log in")), nil, FastCGIOptions{KeepConn: keep}, nil)
		defer f.Close()
		ts := httptest.NewUnstartedServer(watchBody(t, f))
		ts.EnableHTTP2 = true
		ts.StartTLS()
		defer ts.Close()
		for i := 0; i < 3; i++ {
			pr, pw := io.Pipe()
			go pw.Write(make([]byte, 40<<10)) // and nothing more
			req, err := http.NewRequest("POST", ts.URL+"/a.php", pr)
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = 1 << 20
			start := time.Now()
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			pw.Close()
			if resp.ProtoMajor != 2 || resp.StatusCode != 401 || string(b) != "log in" || err != nil {
				t.Errorf("got %s %d %q (%v)", resp.Proto, resp.StatusCode, b, err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("the answer took %v", d)
			}
		}
	}
}

// A spooled body is crest's own copy. It may be sent to a second backend, but only
// once the first attempt no longer moves its read position.
func TestFastCGISpooledBodyRetry(t *testing.T) {
	good := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string { return fcgitest.OK("A: b", string(r.Body)) })
	for i := 0; i < 20; i++ {
		body := bytes.Repeat([]byte(fmt.Sprintf("%04d", i)), 200<<10) // 800 KiB, in a temp file
		pool := upstream.NewRoundRobin([]*upstream.Backend{{Addr: fcgitest.NewHastyServer(t, "")}, {Addr: good.Addr}})
		h := NewFastCGI("", pool, FastCGIOptions{}, nil)
		r := httptest.NewRequest("PUT", "/a.php", bytes.NewReader(body))
		r.ContentLength = -1
		if w := do(h, r); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), body) {
			t.Fatalf("got %d with %d bytes, want the %d bytes uploaded", w.Code, w.Body.Len(), len(body))
		}
	}
}

// ---- cache ----------------------------------------------------------------

func TestWrapCacheChecksEveryCacheControl(t *testing.T) {
	for _, tc := range []struct {
		lines []string
		ttl   time.Duration
	}{
		{nil, time.Hour},
		{[]string{""}, time.Hour},
		{[]string{"public"}, time.Hour},
		{[]string{"public, max-age=60"}, time.Minute},
		{[]string{"public, max-age=60", "private, no-store"}, 0},
		{[]string{"public, max-age=60", "no-cache"}, 0},
		{[]string{"", "Private"}, 0},
		{[]string{"", "NO-STORE"}, 0},
		{[]string{"max-age=60", "public", "max-age=0"}, 0},
		{[]string{"max-age=0", "max-age=60"}, 0},
		{[]string{"max-age=60", "max-age=-1"}, 0},
		{[]string{"max-age=-1"}, 0},
		{[]string{"max-age=600", "must-revalidate, max-age=60"}, time.Minute},
		{[]string{"max-age=60, max-age=600"}, time.Minute},
		{[]string{"max-age=soon", "max-age=60"}, time.Minute},
		{[]string{"s-maxage=5"}, time.Hour},
	} {
		h := http.Header{}
		if tc.lines != nil {
			h["Cache-Control"] = tc.lines
		}
		if got := cacheTTL(200, h, []CacheValid{{Codes: map[int]bool{-1: true}, TTL: time.Hour}}); got != tc.ttl {
			t.Errorf("%q: cached for %v, want %v", tc.lines, got, tc.ttl)
		}
		c, err := cache.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		mw := WrapCache(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n++
			w.Header()["Cache-Control"] = tc.lines
			fmt.Fprint(w, n)
		}), c, []CacheValid{{Codes: map[int]bool{-1: true}, TTL: time.Hour}})
		do(mw, httptest.NewRequest("GET", "/", nil))
		if second := do(mw, httptest.NewRequest("GET", "/", nil)).Body.String(); (second == "1") != (tc.ttl > 0) {
			t.Errorf("%q: the second client got response %s", tc.lines, second)
		}
	}
}
