package handler

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"crest/internal/fcgitest"
	"crest/internal/logging"
	"crest/internal/upstream"
)

// Don't wait for the pool's watcher between the server closing its socket and
// the next request. A php-fpm worker can retire just as that request arrives.
func TestFastCGIImmediateIdleClose(t *testing.T) {
	for _, network := range []string{"tcp", "unix"} {
		t.Run(network, func(t *testing.T) {
			for _, tc := range []struct{ name, method, body string }{
				{"GET_empty", "GET", ""}, {"GET_small", "GET", "small"},
				{"POST_empty", "POST", ""}, {"POST_small", "POST", "small"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s := fcgitest.NewServer(t, network, func(r *fcgitest.Request) string {
						return fcgitest.OK("Content-Type: text/plain", r.Params["REQUEST_METHOD"]+":"+string(r.Body))
					})
					pool := upstream.NewRoundRobin([]*upstream.Backend{{Addr: s.Addr, MaxFails: 1, FailTimeout: time.Minute}})
					var log lockedBuffer
					h := NewFastCGI("", pool, FastCGIOptions{
						KeepConn: true, ReadTimeout: 3 * time.Second,
						Params: []FastCGIParam{param("REQUEST_METHOD", "$request_method")},
					}, logging.OpenErrorWriter(&log, logging.LevelError))
					defer h.Close()
					for i := 0; i < 2; i++ {
						if w := do(h, httptest.NewRequest("GET", "/warm.php", nil)); w.Code != 200 {
							t.Fatalf("warm-up status %d", w.Code)
						}
					}
					if r := s.Last(t); r.Flags != 1 || r.Conn != 1 || s.Open() != 1 {
						t.Fatal("warm-up requests did not share one persistent connection")
					}
					// Exercise several worker retirements. The watcher may
					// already have seen the EOF on any single iteration.
					for i := 0; i < 5; i++ {
						old := s.Last(t).Conn
						req := httptest.NewRequest(tc.method, "/next.php", strings.NewReader(tc.body))
						s.CloseConns()
						w := do(h, req)
						next := do(h, httptest.NewRequest("GET", "/after.php", nil))
						reqs := s.Requests()
						if w.Code != 200 || w.Body.String() != tc.method+":"+tc.body || next.Code != 200 {
							t.Fatalf("after idle close #%d: %d %q, next GET %d; %d completed requests on backend; %s", i+1, w.Code, w.Body, next.Code, len(reqs), log.String())
						}
						if len(reqs) != 4+2*i || reqs[len(reqs)-2].Conn == old || string(reqs[len(reqs)-2].Body) != tc.body {
							t.Fatalf("after idle close #%d: expected each request exactly once on a fresh connection, got %d total", i+1, len(reqs))
						}
					}
				})
			}
		})
	}
}

// Once the worker has received the POST it might have committed a change
// even if it never sends the first byte of its reply.
func TestFastCGIReusedConnectionNoReplay(t *testing.T) {
	s := fcgitest.NewServer(t, "tcp", func(r *fcgitest.Request) string {
		if r.Params["REQUEST_METHOD"] == "POST" {
			r.Flags = 0 // close immediately after reading the complete request
			return ""
		}
		return fcgitest.OK("Content-Type: text/plain", "warm")
	})
	h := NewFastCGI(s.Addr, nil, FastCGIOptions{
		KeepConn: true, ReadTimeout: 3 * time.Second,
		Params: []FastCGIParam{param("REQUEST_METHOD", "$request_method")},
	}, nil)
	defer h.Close()
	if w := do(h, httptest.NewRequest("GET", "/", nil)); w.Code != 200 {
		t.Fatalf("warm-up status %d", w.Code)
	}
	wantInternal(t, do(h, httptest.NewRequest("POST", "/write.php", nil)), 502)
	reqs := s.Requests()
	if len(reqs) != 2 || reqs[0].Conn != reqs[1].Conn || reqs[1].Params["REQUEST_METHOD"] != "POST" {
		t.Fatalf("got %d requests, want one GET and one POST on the same connection", len(reqs))
	}
}

// Each STDOUT byte, including both halves of the blank line, is followed
// by padding and a STDERR record. The stderr budget is per request.
func TestFastCGIInterleavedStreams(t *testing.T) {
	for name, eol := range map[string]string{"CRLF": "\r\n", "LF": "\n"} {
		t.Run(name, func(t *testing.T) {
			header := strings.Join([]string{"Location: /login", "Set-Cookie: a=1", "Set-Cookie: b=2", "", ""}, eol)
			var raw strings.Builder
			for i := 0; i < len(header); i++ {
				raw.WriteString(fcgitest.Frame(6, header[i:i+1]))
				raw.WriteString(fcgitest.Frame(7, strings.Repeat("!", 2048)))
			}
			chunk := strings.Repeat("\x00abc\xff", 13107) // 65535 bytes
			body := chunk + chunk + "tail"
			raw.WriteString(fcgitest.Frame(6, chunk))
			raw.WriteString(fcgitest.Frame(7, "past the limit"))
			raw.WriteString(fcgitest.Frame(7, ""))
			raw.WriteString(fcgitest.Frame(6, chunk))
			raw.WriteString(fcgitest.Frame(6, "tail"))
			raw.WriteString(fcgitest.Frame(6, "") + fcgitest.End(0))
			s := fcgitest.NewServer(t, "tcp", func(*fcgitest.Request) string { return raw.String() })
			var log lockedBuffer
			h := NewFastCGI(s.Addr, nil, FastCGIOptions{}, logging.OpenErrorWriter(&log, logging.LevelError))
			w := do(h, httptest.NewRequest("GET", "/test.php", nil))
			if w.Code != 302 || w.Header().Get("Location") != "/login" || w.Body.String() != body {
				t.Errorf("status %d, Location %q, body %d bytes; want 302 /login and %d intact bytes", w.Code, w.Header().Get("Location"), w.Body.Len(), len(body))
			}
			if got := w.Header().Values("Set-Cookie"); len(got) != 2 || got[0] != "a=1" || got[1] != "b=2" {
				t.Errorf("cookies %q", got)
			}
			msg := log.String()
			if n := strings.Count(msg, "!"); n != 64<<10 || strings.Count(msg, "further output dropped") != 1 || strings.Contains(msg, "past the limit") {
				t.Errorf("logged %d error bytes; want a single truncation after 64 KiB", n)
			}
		})
	}
}
