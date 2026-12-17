package server

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// wsEchoBackend completes a websocket handshake and then echoes every line it
// receives. closed reports each tunnel the proxy tears down.
func wsEchoBackend(t *testing.T) (addr string, closed <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	done := make(chan struct{}, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				br := bufio.NewReader(c)
				if _, err := http.ReadRequest(br); err != nil {
					return
				}
				fmt.Fprint(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						done <- struct{}{}
						return
					}
					fmt.Fprint(c, line)
				}
			}(c)
		}
	}()
	return ln.Addr().String(), done
}

// Long-lived streams (SSE, WebSocket) outlive the drain timeout of the
// instance a reload replaced: Shutdown gives up waiting, closes that
// instance's access and error logs, and the streams keep running on its
// handlers until they end on their own. None of that may panic, cut the
// streams, report a fatal serve error (which would exit the process), or
// disturb the new instance's handles on the same log files.
func TestReloadLongLivedStreamsOutliveDrainedInstance(t *testing.T) {
	for _, buffering := range []string{"on", "off"} {
		t.Run("proxy_buffering_"+buffering, func(t *testing.T) {
			events := make(chan string)
			sse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fl := w.(http.Flusher)
				fmt.Fprint(w, "data: hello\n\n")
				fl.Flush()
				for {
					select {
					case ev, ok := <-events:
						if !ok {
							return
						}
						fmt.Fprintf(w, "data: %s\n\n", ev)
						fl.Flush()
					case <-r.Context().Done():
						return
					}
				}
			}))
			defer sse.Close()
			wsAddr, wsClosed := wsEchoBackend(t)

			dir := t.TempDir()
			accessLog := filepath.Join(dir, "access.log")
			errorLog := filepath.Join(dir, "error.log")
			addr := freeAddr(t)
			conf := func(body, extra string) string {
				return fmt.Sprintf(`http {
    access_log %s;
    error_log %s info;
    server {
        listen %s;
        location /resource/sse { proxy_buffering %s; proxy_pass %s; }
        location /ws/ { proxy_pass http://%s; }
        location / { return 200 %q; }
        %s
    }
}`, filepath.ToSlash(accessLog), filepath.ToSlash(errorLog), addr, buffering, sse.URL, wsAddr, body, extra)
			}

			first := buildInstance(t, conf("gen0", ""))
			errcs := []<-chan error{startInstance(t, first)}
			mustFetch(t, addr, "/", "gen0")

			// SSE through the first instance
			resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + addr + "/resource/sse")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			sseReader := bufio.NewReader(resp.Body)
			// nextLine returns the next non-blank line of the stream, or "" once
			// the stream has ended.
			nextLine := func() string {
				t.Helper()
				got := make(chan string, 1)
				go func() {
					for {
						line, err := sseReader.ReadString('\n')
						if err != nil {
							got <- ""
							return
						}
						if line = strings.TrimSpace(line); line != "" {
							got <- line
							return
						}
					}
				}()
				select {
				case line := <-got:
					return line
				case <-time.After(5 * time.Second):
					t.Fatal("SSE stream stalled")
					return ""
				}
			}
			readEvent := func(want string) {
				t.Helper()
				if line := nextLine(); line != "data: "+want {
					t.Fatalf("SSE event = %q, want %q", line, "data: "+want)
				}
			}
			sendEvent := func(ev string) {
				t.Helper()
				select {
				case events <- ev:
				case <-time.After(5 * time.Second):
					t.Fatalf("SSE upstream is no longer being read (event %q)", ev)
				}
			}
			readEvent("hello")

			// WebSocket tunnel through the first instance
			ws, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()
			fmt.Fprint(ws, "GET /ws/general-client HTTP/1.1\r\nHost: example.com\r\nUpgrade: websocket\r\n"+
				"Connection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
			wsReader := bufio.NewReader(ws)
			if status, err := wsReader.ReadString('\n'); err != nil || !strings.Contains(status, "101") {
				t.Fatalf("websocket handshake: %q, %v", status, err)
			}
			for {
				line, err := wsReader.ReadString('\n')
				if err != nil {
					t.Fatalf("websocket handshake headers: %v", err)
				}
				if strings.TrimSpace(line) == "" {
					break
				}
			}
			echo := func(msg string) {
				t.Helper()
				ws.SetDeadline(time.Now().Add(5 * time.Second))
				fmt.Fprintf(ws, "%s\n", msg)
				if got, err := wsReader.ReadString('\n'); err != nil || got != msg+"\n" {
					t.Fatalf("websocket echo %q = %q, %v", msg, got, err)
				}
			}
			echo("before-reload")

			// Several reloads in a row. Each replaced instance gets a drain
			// window that exceeds production's five-second drain timeout. The
			// shutdowns run in the background, as runner.reload does, while the
			// streams continue through later replacements.
			cur := first
			drained := make([]<-chan struct{}, 0, 3)
			t.Cleanup(func() { shutdownWithin(cur, time.Second) })
			for gen := 1; gen <= 3; gen++ {
				body := fmt.Sprintf("gen%d", gen)
				next := buildInstance(t, conf(body, `location /download/ { return 200 "dl"; }`))
				errc, err := next.StartReplacing(cur)
				if err != nil {
					t.Fatal(err)
				}
				errcs = append(errcs, errc)
				replaced := cur
				cur = next
				done := make(chan struct{})
				drained = append(drained, done)
				go func() {
					shutdownWithin(replaced, 6*time.Second)
					close(done)
				}()

				mustFetch(t, addr, "/", body)
				mustFetch(t, addr, "/download/pkg", "dl")
				sendEvent(body)
				readEvent(body) // still relayed by the first instance
				echo(body)
			}
			for _, done := range drained {
				select {
				case <-done:
				case <-time.After(12 * time.Second):
					t.Fatal("replaced instance did not finish its six-second drain")
				}
			}
			// Both streams have now outlived the five-second drain timeout of
			// their original instance. They must remain usable after its logs
			// have closed and several newer instances have taken over.
			sendEvent("after-drain")
			readEvent("after-drain")
			echo("after-drain")

			// The streams end on the instance whose logs are long closed: its
			// handlers still write an access record (and possibly an error line).
			close(events)
			if line := nextLine(); line != "" {
				t.Fatalf("SSE stream carried %q after the upstream finished", line)
			}
			ws.Close()
			select {
			case <-wsClosed:
			case <-time.After(5 * time.Second):
				t.Fatal("websocket tunnel was not torn down after the client left")
			}
			time.Sleep(50 * time.Millisecond) // let the tunnel's handler return and log

			for _, errc := range errcs {
				assertNoServeError(t, errc)
			}
			mustFetch(t, addr, "/", "gen3")

			// The live instance still logs to the files its predecessors closed.
			mustFetch(t, addr, "/download/after-streams", "dl")
			deadline := time.Now().Add(3 * time.Second)
			for {
				b, _ := os.ReadFile(accessLog)
				if strings.Contains(string(b), "GET /download/after-streams") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("live instance lost its access log:\n%s", b)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}
