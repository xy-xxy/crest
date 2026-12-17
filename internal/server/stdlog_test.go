package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureStdLog redirects the log package's default logger, which is where
// net/http and httputil write (to os.Stderr) when their ErrorLog is nil.
func captureStdLog(t *testing.T) *syncBuffer {
	t.Helper()
	out := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(prev) })
	return out
}

func waitForLog(t *testing.T, path string, re *regexp.Regexp, want int) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		n := len(re.FindAllString(string(b), -1))
		if n == want {
			return string(b)
		}
		if n > want || time.Now().After(deadline) {
			t.Fatalf("%s has %d matches of %s, want %d:\n%s", filepath.Base(path), n, re, want, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func sendRaw(t *testing.T, addr, data string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, data); err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, c) // until the server has given up on the handshake
}

// abortingUpstream sends a response header and part of a chunked body, then
// resets the connection once gate is closed.
func abortingUpstream(t *testing.T, gate <-chan struct{}) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n")
		select {
		case <-gate:
		case <-time.After(10 * time.Second):
		}
		io.WriteString(c, "ff\r\npartial")
		c.(*net.TCPConn).SetLinger(0)
	}))
	t.Cleanup(up.Close)
	return up
}

// Hold a response open after the client has seen the first chunk. Only
// ReverseProxy.ErrorLog reports the upstream failure once headers are out.
func startEventStream(t *testing.T, addr string, gate chan struct{}) func() {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Get("http://" + addr + "/events")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	head := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, head); err != nil || resp.StatusCode != 200 || string(head) != "hello" {
		t.Fatalf("stream start = %d %q, %v", resp.StatusCode, head, err)
	}
	return func() {
		t.Helper()
		close(gate)
		if rest, err := io.ReadAll(resp.Body); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected an aborted stream, got %q, %v", rest, err)
		}
	}
}

// 回归：http.Server 与 httputil.ReverseProxy 的 ErrorLog 未设置时，TLS 握手失败
// 和响应头发出之后的上游断流都直写裸 stderr，配置的 error_log 里没有任何记录。
func TestStdlibErrorsGoToConfiguredErrorLog(t *testing.T) {
	for _, tc := range []struct {
		level     string
		wantLines int
	}{
		{"error", 1},
		{"crit", 0},
	} {
		t.Run(tc.level, func(t *testing.T) {
			std := captureStdLog(t)
			dir := t.TempDir()
			crt, key := selfSigned(t, dir, "s", "localhost")
			errPath := filepath.Join(dir, "logs", "custom_err.log")
			gate := make(chan struct{})
			up := abortingUpstream(t, gate)
			sslAddr, dualAddr, plainAddr := freeAddr(t), freeAddr(t), freeAddr(t)
			cert := fmt.Sprintf(`ssl_certificate "%s"; ssl_certificate_key "%s";`, filepath.ToSlash(crt), filepath.ToSlash(key))
			inst := buildInstance(t, fmt.Sprintf(`http {
    access_log off;
    error_log "%s" %s;
    server { listen %s ssl; %s location / { return 200 "tls"; } }
    server { listen %s; listen %s ssl; %s location / { return 200 "dual"; } }
    server { listen %s; location / { proxy_pass %s; } }
}`, filepath.ToSlash(errPath), tc.level, sslAddr, cert, dualAddr, dualAddr, cert, plainAddr, up.URL))
			// Inject the failure before serving, leaving net/http's recovery and
			// the real TLS listeners in place.
			var panics atomic.Int32
			for _, a := range inst.Addrs {
				if a.sslGroup != nil {
					a.sslGroup.def.locs.match("/").handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						panics.Add(1)
						panic("handler failed at 50%: %s")
					})
				}
			}
			errc := startInstance(t, inst)
			t.Cleanup(func() { shutdownWithin(inst, 5*time.Second) })

			// one bad handshake through ServeTLS, one through the dual-protocol
			// listener (0x16 is sniffed as TLS, the rest is not a valid record)
			sendRaw(t, sslAddr, "not a TLS handshake")
			sendRaw(t, dualAddr, "\x16not a TLS handshake")

			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			}}
			for _, addr := range []string{sslAddr, dualAddr} {
				if resp, err := client.Get("https://" + addr + "/"); err == nil {
					resp.Body.Close()
					t.Fatalf("panic handler on %s returned %s", addr, resp.Status)
				}
			}
			if n := panics.Load(); n != 2 {
				t.Fatalf("TLS handlers panicked %d times, want 2", n)
			}
			abort := startEventStream(t, plainAddr, gate)
			abort()

			line := `(?m)^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} \[error\] `
			if tc.wantLines == 0 {
				// nothing to wait for; give a stray line time to appear
				time.Sleep(200 * time.Millisecond)
			}
			waitForLog(t, errPath, regexp.MustCompile(line+`http: TLS handshake error from `), 2*tc.wantLines)
			waitForLog(t, errPath, regexp.MustCompile(line+`http: panic serving .*: handler failed at 50%: %s\ngoroutine `), 2*tc.wantLines)
			got := waitForLog(t, errPath, regexp.MustCompile(line+`httputil: ReverseProxy read error during body copy: `), tc.wantLines)
			if tc.wantLines == 0 && got != "" {
				t.Fatalf("error_log crit is not empty:\n%s", got)
			}
			if s := std.String(); strings.TrimSpace(s) != "" {
				t.Fatalf("stdlib errors bypassed error_log:\n%s", s)
			}
			assertNoServeError(t, errc)
		})
	}
}

// Keep the old stream alive across a socket handoff. Errors on new connections
// must use the new instance's file and threshold even before the old one drains.
func TestStdlibErrorsFollowStartReplacing(t *testing.T) {
	std := captureStdLog(t)
	dir := t.TempDir()
	crt, key := selfSigned(t, dir, "reload", "localhost")
	addr := freeAddr(t)
	a, b := filepath.Join(dir, "a.log"), filepath.Join(dir, "b.log")
	replace := func(prev *Instance, path, level string) (*Instance, func()) {
		t.Helper()
		gate := make(chan struct{})
		up := abortingUpstream(t, gate)
		inst := buildReplacing(t, fmt.Sprintf(`http {
    access_log off;
    error_log "%s" %s;
    server {
        listen %s;
        listen %s ssl;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { proxy_pass %s; }
    }
}`, filepath.ToSlash(path), level, addr, addr, filepath.ToSlash(crt), filepath.ToSlash(key), up.URL), prev)
		t.Cleanup(func() { shutdownWithin(inst, 5*time.Second) })
		errc, err := inst.StartReplacing(prev)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { assertNoServeError(t, errc) })
		sendRaw(t, addr, "\x16not a TLS handshake")
		return inst, startEventStream(t, addr, gate)
	}
	unchanged := func(path, want string) {
		t.Helper()
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v; want unchanged %q", path, got, err, want)
		}
	}
	handshake := regexp.MustCompile(`\[error\] http: TLS handshake error from `)
	copyError := regexp.MustCompile(`\[error\] httputil: ReverseProxy read error during body copy: `)
	old, abortOld := replace(nil, a, "error")
	before := waitForLog(t, a, handshake, 1)
	next, abortNext := replace(old, b, "error")
	abortNext()
	waitForLog(t, b, handshake, 1)
	after := waitForLog(t, b, copyError, 1)
	unchanged(a, before)

	// Force the drain deadline to expire before the old proxy sees its
	// upstream reset. Neither logger may reopen a.log or leak into b.log.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := old.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown with an active stream = %v, want context.Canceled", err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	abortOld()
	old.Addrs[0].http.ErrorLog.Print("late server error")
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Fatalf("late errors reopened the retired log (stat err = %v)", err)
	}
	unchanged(b, after)

	_, abortCrit := replace(next, b, "crit")
	abortCrit()
	unchanged(b, after)
	if got := std.String(); got != "" {
		t.Fatalf("errors bypassed error_log during reload:\n%s", got)
	}
}
