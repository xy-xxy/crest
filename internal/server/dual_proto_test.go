package server

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"crest/internal/config"
)

func TestPrefixConnZeroLengthRead(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	go func() {
		_, _ = b.Write([]byte("ET / HTTP/1.1"))
	}()

	pc := &prefixConn{Conn: a, first: 'G'}

	// Zero-length reads before consuming the buffered byte must not drop it.
	if n, err := pc.Read(nil); n != 0 || err != nil {
		t.Fatalf("Read(nil) = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := pc.Read([]byte{}); n != 0 || err != nil {
		t.Fatalf("Read(empty) = (%d, %v), want (0, nil)", n, err)
	}

	got := make([]byte, len("GET / HTTP/1.1"))
	if _, err := io.ReadFull(pc, got); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if string(got) != "GET / HTTP/1.1" {
		t.Fatalf("got %q, want %q", string(got), "GET / HTTP/1.1")
	}
}

func TestDualProtoCanonicalAddressMerge(t *testing.T) {
	dir := t.TempDir()
	crt, key := selfSigned(t, dir, "merge", "app.test")
	crtSlash := filepath.ToSlash(crt)
	keySlash := filepath.ToSlash(key)

	cases := []struct {
		name string
		inst func(t *testing.T) *Instance
	}{
		{
			name: "nginx",
			inst: func(t *testing.T) *Instance {
				return buildInstance(t, fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen 55236;
        listen 0.0.0.0:55236 ssl;
        listen *:55236 default_server;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "$scheme"; }
    }
}`, crtSlash, keySlash))
			},
		},
		{
			name: "yaml",
			inst: func(t *testing.T) *Instance {
				return buildFromYAML(t, fmt.Sprintf(`
error_log: {path: stderr, level: crit}
http:
  access_log: {off: true}
  servers:
    - listen: [55236, "0.0.0.0:55236 ssl", {address: "*:55236", default: true}]
      ssl_certificate: "%s"
      ssl_certificate_key: "%s"
      locations:
        - path: /
          return: {code: 200, body: "$scheme"}
`, crtSlash, keySlash))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := tc.inst(t)
			defer shutdownWithin(inst, time.Second)

			if len(inst.Addrs) != 1 {
				t.Fatalf("len(inst.Addrs) = %d, want 1", len(inst.Addrs))
			}
			a := inst.Addrs[0]
			if a.Addr != ":55236" {
				t.Fatalf("AddrServer.Addr = %q, want %q", a.Addr, ":55236")
			}
			if a.plainGroup == nil || len(a.plainGroup.vhosts) != 1 {
				t.Fatalf("plainGroup vhosts = %v, want 1 deduplicated vhost", a.plainGroup)
			}
			if a.sslGroup == nil || len(a.sslGroup.vhosts) != 1 {
				t.Fatalf("sslGroup vhosts = %v, want 1 deduplicated vhost", a.sslGroup)
			}
			if a.tlsConf == nil {
				t.Fatal("expected non-nil tlsConf")
			}
			needs, err := inst.socketNeeds()
			if err != nil {
				t.Fatalf("socketNeeds() failed: %v", err)
			}
			if len(needs) != 1 {
				t.Fatalf("len(socketNeeds) = %d, want 1", len(needs))
			}
		})
	}
}

func dialWSOverConn(t *testing.T, c net.Conn, host, path string) (string, string) {
	t.Helper()
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\n"+
		"Connection: Upgrade\r\nSec-WebSocket-Version: 13\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", path, host)
	br := bufio.NewReader(c)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("reading status line: %v", err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading headers: %v", err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	buf := make([]byte, 256)
	n, _ := br.Read(buf)
	return strings.TrimSpace(status), string(buf[:n])
}

func TestDualProtoSingleServerEndToEnd(t *testing.T) {
	dir := t.TempDir()
	crt, key := selfSigned(t, dir, "dual", "app.test")
	crtSlash := filepath.ToSlash(crt)
	keySlash := filepath.ToSlash(key)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "xfp=%s path=%s", r.Header.Get("X-Forwarded-Proto"), r.URL.Path)
	}))
	defer upstreamSrv.Close()

	wsAddr := wsBackend(t)

	formats := []struct {
		name  string
		build func(t *testing.T, addr string, logOut io.Writer) *Instance
	}{
		{
			name: "nginx",
			build: func(t *testing.T, addr string, logOut io.Writer) *Instance {
				src := fmt.Sprintf(`
http {
    access_log off;
    error_log stderr info;
    server {
        listen %s;
        listen %s ssl;
        server_name app.test;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location = /info {
            return 200 "scheme=$scheme host=$host";
        }
        location /api/ {
            proxy_pass %s;
        }
        location /ws/ {
            proxy_pass http://%s/ws/;
            proxy_set_header Host $host;
            proxy_set_header Upgrade $http_upgrade;
            proxy_set_header Connection "upgrade";
        }
    }
}`, addr, addr, crtSlash, keySlash, upstreamSrv.URL, wsAddr)
				ds, err := config.Parse(src)
				if err != nil {
					t.Fatal(err)
				}
				cfg, err := config.Load(ds)
				if err != nil {
					t.Fatal(err)
				}
				inst, err := NewWithOptions(cfg, Options{Console: logOut})
				if err != nil {
					t.Fatal(err)
				}
				return inst
			},
		},
		{
			name: "yaml",
			build: func(t *testing.T, addr string, logOut io.Writer) *Instance {
				src := fmt.Sprintf(`
error_log: {path: stderr, level: info}
http:
  access_log: {off: true}
  servers:
    - listen: ["%s", {address: "%s", ssl: true}]
      server_name: [app.test]
      ssl_certificate: "%s"
      ssl_certificate_key: "%s"
      locations:
        - path: /info
          match: exact
          return: {code: 200, body: "scheme=$scheme host=$host"}
        - path: /api/
          proxy_pass: "%s"
        - path: /ws/
          proxy_pass: "http://%s/ws/"
          proxy_set_header:
            Host: $host
            Upgrade: $http_upgrade
            Connection: upgrade
`, addr, addr, crtSlash, keySlash, upstreamSrv.URL, wsAddr)
				cfg, err := config.LoadYAML([]byte(src))
				if err != nil {
					t.Fatal(err)
				}
				inst, err := NewWithOptions(cfg, Options{Console: logOut})
				if err != nil {
					t.Fatal(err)
				}
				return inst
			},
		},
	}

	for _, fm := range formats {
		t.Run(fm.name, func(t *testing.T) {
			addr := freeAddr(t)
			var logBuf bytes.Buffer
			inst := fm.build(t, addr, &logBuf)
			errc := startInstance(t, inst)
			defer func() {
				shutdownWithin(inst, 2*time.Second)
				assertNoServeError(t, errc)
			}()

			// 1. Plain HTTP/1.1 (including keep-alive connection reuse on the same port).
			plainTr := &http.Transport{}
			defer plainTr.CloseIdleConnections()
			plainClient := &http.Client{Timeout: 3 * time.Second, Transport: plainTr}
			for i := 0; i < 2; i++ {
				req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/info", nil)
				req.Host = "app.test"
				resp, err := plainClient.Do(req)
				if err != nil {
					t.Fatalf("plain GET /info #%d: %v", i, err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK || string(body) != "scheme=http host=app.test" {
					t.Fatalf("plain /info = %d %q", resp.StatusCode, string(body))
				}
			}
			{
				req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/api/items", nil)
				req.Host = "app.test"
				resp, err := plainClient.Do(req)
				if err != nil {
					t.Fatalf("plain GET /api/items: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if string(body) != "xfp=http path=/api/items" {
					t.Fatalf("plain proxy = %q", string(body))
				}
			}

			// 2. HTTPS with ALPN HTTP/2 on the exact same port.
			h2Tr := &http.Transport{
				ForceAttemptHTTP2: true,
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, ServerName: "app.test"},
			}
			defer h2Tr.CloseIdleConnections()
			h2Client := &http.Client{Timeout: 3 * time.Second, Transport: h2Tr}
			{
				req, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/info", nil)
				req.Host = "app.test"
				resp, err := h2Client.Do(req)
				if err != nil {
					t.Fatalf("https h2 GET /info: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.ProtoMajor != 2 {
					t.Fatalf("https ALPN negotiated %s (ProtoMajor=%d), want HTTP/2", resp.Proto, resp.ProtoMajor)
				}
				if string(body) != "scheme=https host=app.test" {
					t.Fatalf("https h2 /info = %q", string(body))
				}
			}
			{
				req, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/api/items", nil)
				req.Host = "app.test"
				resp, err := h2Client.Do(req)
				if err != nil {
					t.Fatalf("https h2 GET /api/items: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.ProtoMajor != 2 || string(body) != "xfp=https path=/api/items" {
					t.Fatalf("https h2 proxy = proto:%s body:%q", resp.Proto, string(body))
				}
			}

			// 3. HTTPS with HTTP/1.1 on the exact same port.
			h1TLSClient := &http.Client{
				Timeout: 3 * time.Second,
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "app.test"},
					TLSNextProto:    make(map[string]func(string, *tls.Conn) http.RoundTripper),
				},
			}
			defer h1TLSClient.CloseIdleConnections()
			{
				req, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/api/h1", nil)
				req.Host = "app.test"
				resp, err := h1TLSClient.Do(req)
				if err != nil {
					t.Fatalf("https h1 GET /api/h1: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.ProtoMajor != 1 || string(body) != "xfp=https path=/api/h1" {
					t.Fatalf("https h1 proxy = proto:%s body:%q", resp.Proto, string(body))
				}
			}

			// 4. ws:// WebSocket upgrade on the same port.
			{
				rawConn, err := net.DialTimeout("tcp", addr, 3*time.Second)
				if err != nil {
					t.Fatalf("ws tcp dial: %v", err)
				}
				status, payload := dialWSOverConn(t, rawConn, "app.test", "/ws/")
				if !strings.Contains(status, "101") || !strings.Contains(payload, "WSDATA") {
					t.Fatalf("ws:// upgrade got status=%q payload=%q", status, payload)
				}
			}

			// 5. wss:// WebSocket upgrade on the same port.
			{
				tlsConn, err := tls.DialWithDialer(
					&net.Dialer{Timeout: 3 * time.Second},
					"tcp",
					addr,
					&tls.Config{
						InsecureSkipVerify: true,
						ServerName:         "app.test",
						NextProtos:         []string{"http/1.1"},
					},
				)
				if err != nil {
					t.Fatalf("wss tls dial: %v", err)
				}
				status, payload := dialWSOverConn(t, tlsConn, "app.test", "/ws/")
				if !strings.Contains(status, "101") || !strings.Contains(payload, "WSDATA") {
					t.Fatalf("wss:// upgrade got status=%q payload=%q", status, payload)
				}
			}

			if !strings.Contains(logBuf.String(), "listening on "+addr+" (http+ssl)") {
				t.Fatalf("expected dual-protocol listen log in %q", logBuf.String())
			}
		})
	}
}

func TestDualProtoSeparateServersProtocolIsolation(t *testing.T) {
	dir := t.TempDir()
	crtSecret, keySecret := selfSigned(t, dir, "secret", "secret.test")
	crtAlt, keyAlt := selfSigned(t, dir, "alt", "alt.test")
	addr := freeAddr(t)

	// Server 1 is plain HTTP only (no SSL certificate).
	// Server 2 & Server 3 are SSL only on the exact same port.
	conf := fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s;
        server_name public.test;
        location / {
            return 301 https://$host$request_uri;
        }
    }
    server {
        listen %s ssl default_server;
        server_name secret.test;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / {
            return 200 "secret-data:$scheme";
        }
    }
    server {
        listen %s ssl;
        server_name alt.test;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / {
            return 200 "alt-data:$scheme";
        }
    }
}`, addr, addr, filepath.ToSlash(crtSecret), filepath.ToSlash(keySecret),
		addr, filepath.ToSlash(crtAlt), filepath.ToSlash(keyAlt))

	inst := buildInstance(t, conf)
	errc := startInstance(t, inst)
	defer func() {
		shutdownWithin(inst, 2*time.Second)
		assertNoServeError(t, errc)
	}()

	// Plain HTTP client (no redirect following) sending Host: secret.test MUST NOT
	// reach the SSL-only secret.test vhost; it must stay isolated in plainGroup.
	noRedirPlain := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	for _, host := range []string{"secret.test", "alt.test", "public.test"} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/vault", nil)
		req.Host = host
		resp, err := noRedirPlain.Do(req)
		if err != nil {
			t.Fatalf("plain request Host=%s: %v", host, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusMovedPermanently {
			t.Fatalf("plain Host=%s got status %d body=%q; want 301 from plainGroup", host, resp.StatusCode, string(body))
		}
		if loc := resp.Header.Get("Location"); loc != "https://"+host+"/vault" {
			t.Fatalf("plain Host=%s Location=%q", host, loc)
		}
	}

	// HTTPS requests match SNI and route exclusively within sslGroup.
	for _, tc := range []struct {
		sni      string
		wantCert string
		wantBody string
	}{
		{"secret.test", "secret.test", "secret-data:https"},
		{"alt.test", "alt.test", "alt-data:https"},
		{"public.test", "secret.test", "secret-data:https"}, // plain-only vhost is not in sslGroup
	} {
		tr := &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, ServerName: tc.sni},
		}
		client := &http.Client{Timeout: 3 * time.Second, Transport: tr}
		req, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/vault", nil)
		req.Host = tc.sni
		resp, err := client.Do(req)
		if err != nil {
			tr.CloseIdleConnections()
			t.Fatalf("https SNI=%s: %v", tc.sni, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		tr.CloseIdleConnections()

		if resp.StatusCode != http.StatusOK || string(body) != tc.wantBody {
			t.Fatalf("https SNI=%s got %d %q, want 200 %q", tc.sni, resp.StatusCode, string(body), tc.wantBody)
		}
		if gotCert := resp.TLS.PeerCertificates[0].DNSNames[0]; gotCert != tc.wantCert {
			t.Fatalf("https SNI=%s served cert %q, want %q", tc.sni, gotCert, tc.wantCert)
		}
	}
}

func TestDualProtoIdleAndMalformedConnectionsDoNotBlock(t *testing.T) {
	dir := t.TempDir()
	crt, key := selfSigned(t, dir, "slow", "app.test")
	addr := freeAddr(t)

	conf := fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s;
        listen %s ssl;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / {
            return 200 "$scheme";
        }
    }
}`, addr, addr, filepath.ToSlash(crt), filepath.ToSlash(key))

	inst := buildInstance(t, conf)
	errc := startInstance(t, inst)
	shutdownDone := false
	defer func() {
		if !shutdownDone {
			shutdownWithin(inst, 2*time.Second)
		}
		assertNoServeError(t, errc)
	}()

	// Establish 32 idle TCP connections that never send a single byte.
	const idleCount = 32
	idleConns := make([]net.Conn, 0, idleCount)
	defer func() {
		for _, c := range idleConns {
			_ = c.Close()
		}
	}()
	for i := 0; i < idleCount; i++ {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("idle dial #%d: %v", i, err)
		}
		idleConns = append(idleConns, c)
	}

	// Also inject immediate-EOF connections and malformed 0x16 connections.
	for i := 0; i < 5; i++ {
		eofConn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_ = eofConn.Close()

		badTLS, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = badTLS.Write([]byte{0x16, 0x03, 0x01, 0x00, 0x02, 0xff, 0xff})
		_ = badTLS.Close()
	}

	// Concurrent plain HTTP and HTTPS requests must respond rapidly despite the idle connections.
	start := time.Now()
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			resp, err := c.Get("http://" + addr + "/")
			if err != nil {
				errs <- fmt.Errorf("http: %w", err)
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(b) != "http" {
				errs <- fmt.Errorf("http body=%q", string(b))
			}
		}()
		go func() {
			defer wg.Done()
			tr := &http.Transport{
				DisableKeepAlives: true,
				ForceAttemptHTTP2: true,
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, ServerName: "app.test"},
			}
			c := &http.Client{Timeout: 2 * time.Second, Transport: tr}
			resp, err := c.Get("https://" + addr + "/")
			if err != nil {
				errs <- fmt.Errorf("https: %w", err)
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if string(b) != "https" {
				errs <- fmt.Errorf("https body=%q", string(b))
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("concurrent HTTP+HTTPS took %v under idle connections (sniffing blocked Accept?)", elapsed)
	}

	// Shutdown must promptly close all in-flight sniffing connections without waiting for firstByteTimeout (10s).
	shStart := time.Now()
	shutdownWithin(inst, 2*time.Second)
	shutdownDone = true
	if shElapsed := time.Since(shStart); shElapsed > 2*time.Second {
		t.Fatalf("Shutdown took %v with idle sniffing connections", shElapsed)
	}
}

func TestDualProtoHotReloadTransitions(t *testing.T) {
	dir := t.TempDir()
	crt, key := selfSigned(t, dir, "reload", "app.test")
	crtSlash := filepath.ToSlash(crt)
	keySlash := filepath.ToSlash(key)
	addr := freeAddr(t)

	loadCfg := func(src string) *config.Config {
		t.Helper()
		ds, err := config.Parse(src)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(ds)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	getHTTP := func() (int, string, error) {
		c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := c.Get("http://" + addr + "/")
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), err
	}

	getHTTPS := func() (int, string, int, error) {
		tr := &http.Transport{
			DisableKeepAlives: true,
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, ServerName: "app.test"},
		}
		defer tr.CloseIdleConnections()
		c := &http.Client{Timeout: 2 * time.Second, Transport: tr}
		resp, err := c.Get("https://" + addr + "/")
		if err != nil {
			return 0, "", 0, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.ProtoMajor, err
	}

	// Phase 1: Pure plain HTTP.
	cfg1 := loadCfg(fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s;
        location / { return 200 "p1:$scheme"; }
    }
}`, addr))
	inst1, err := New(cfg1)
	if err != nil {
		t.Fatal(err)
	}
	errc1 := startInstance(t, inst1)

	if code, body, err := getHTTP(); err != nil || code != 200 || body != "p1:http" {
		shutdownWithin(inst1, time.Second)
		t.Fatalf("phase1 http = %d %q %v", code, body, err)
	}

	// Phase 2: Reload pure plain -> dual protocol (plain + ssl).
	cfg2 := loadCfg(fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s;
        listen %s ssl;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "p2:$scheme"; }
    }
}`, addr, addr, crtSlash, keySlash))
	inst2, err := NewReplacing(cfg2, Options{}, inst1)
	if err != nil {
		shutdownWithin(inst1, time.Second)
		t.Fatal(err)
	}
	errc2, err := inst2.StartReplacing(inst1)
	if err != nil {
		shutdownWithin(inst1, time.Second)
		t.Fatal(err)
	}
	shutdownWithin(inst1, time.Second)
	assertNoServeError(t, errc1)

	if code, body, err := getHTTP(); err != nil || code != 200 || body != "p2:http" {
		shutdownWithin(inst2, time.Second)
		t.Fatalf("phase2 http = %d %q %v", code, body, err)
	}
	if code, body, proto, err := getHTTPS(); err != nil || code != 200 || body != "p2:https" || proto != 2 {
		shutdownWithin(inst2, time.Second)
		t.Fatalf("phase2 https = %d %q proto=%d %v", code, body, proto, err)
	}

	// Leave an idle un-sniffed connection open during reload from dual -> pure SSL
	// to verify handoff cleans up in-flight sniffers without hanging or leaking.
	idleDuringReload, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		shutdownWithin(inst2, time.Second)
		t.Fatal(err)
	}
	defer idleDuringReload.Close()

	// Phase 3: Reload dual protocol -> pure SSL.
	cfg3 := loadCfg(fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s ssl;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "p3:$scheme"; }
    }
}`, addr, crtSlash, keySlash))
	inst3, err := NewReplacing(cfg3, Options{}, inst2)
	if err != nil {
		shutdownWithin(inst2, time.Second)
		t.Fatal(err)
	}
	errc3, err := inst3.StartReplacing(inst2)
	if err != nil {
		shutdownWithin(inst2, time.Second)
		t.Fatal(err)
	}
	shutdownWithin(inst2, time.Second)
	assertNoServeError(t, errc2)

	if code, body, proto, err := getHTTPS(); err != nil || code != 200 || body != "p3:https" || proto != 2 {
		shutdownWithin(inst3, time.Second)
		t.Fatalf("phase3 https = %d %q proto=%d %v", code, body, proto, err)
	}
	// On pure SSL, plain HTTP gets 400 Bad Request from net/http ServeTLS.
	if code, _, err := getHTTP(); err == nil && code == http.StatusOK {
		shutdownWithin(inst3, time.Second)
		t.Fatalf("phase3 pure ssl unexpectedly served 200 over plain http")
	}

	// Phase 4: Reload pure SSL -> dual protocol (separate plain and ssl servers).
	cfg4 := loadCfg(fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s;
        location / { return 200 "p4-plain:$scheme"; }
    }
    server {
        listen %s ssl;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "p4-ssl:$scheme"; }
    }
}`, addr, addr, crtSlash, keySlash))
	inst4, err := NewReplacing(cfg4, Options{}, inst3)
	if err != nil {
		shutdownWithin(inst3, time.Second)
		t.Fatal(err)
	}
	errc4, err := inst4.StartReplacing(inst3)
	if err != nil {
		shutdownWithin(inst3, time.Second)
		t.Fatal(err)
	}
	shutdownWithin(inst3, time.Second)
	assertNoServeError(t, errc3)
	defer func() {
		shutdownWithin(inst4, time.Second)
		assertNoServeError(t, errc4)
	}()

	if code, body, err := getHTTP(); err != nil || code != 200 || body != "p4-plain:http" {
		t.Fatalf("phase4 http = %d %q %v", code, body, err)
	}
	if code, body, proto, err := getHTTPS(); err != nil || code != 200 || body != "p4-ssl:https" || proto != 2 {
		t.Fatalf("phase4 https = %d %q proto=%d %v", code, body, proto, err)
	}
}

func freeWildcardPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func TestDualProtoProxySelfSignedHTTPSStreamingAndWS(t *testing.T) {
	dir := t.TempDir()
	crt, key := selfSigned(t, dir, "front", "app.test")
	crtSlash := filepath.ToSlash(crt)
	keySlash := filepath.ToSlash(key)

	// Gate used to prove SSE/streaming chunks arrive at the client before the
	// upstream handler finishes writing the response body.
	chunk1Seen := make(chan struct{})

	httpsBackend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, "xfp=%s:chunk-1\n", r.Header.Get("X-Forwarded-Proto"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-chunk1Seen:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "chunk-2\n")
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}

		case strings.HasPrefix(r.URL.Path, "/ws/"):
			if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				http.Error(w, "expected websocket upgrade", http.StatusBadRequest)
				return
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "hijack unsupported", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
				"Upgrade: websocket\r\n" +
				"Connection: Upgrade\r\n\r\n" +
				"WSS-UPSTREAM:" + r.Header.Get("X-Forwarded-Proto") + "\n")
			_ = rw.Flush()
			line, err := rw.ReadString('\n')
			if err == nil {
				_, _ = rw.WriteString("ECHO:" + line)
				_ = rw.Flush()
			}

		default:
			fmt.Fprintf(w, "tls-upstream xfp=%s host=%s path=%s",
				r.Header.Get("X-Forwarded-Proto"), r.Host, r.URL.Path)
		}
	}))
	defer httpsBackend.Close()

	formats := []struct {
		name  string
		build func(t *testing.T, port int) *Instance
	}{
		{
			name: "nginx",
			build: func(t *testing.T, port int) *Instance {
				return buildInstance(t, fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %d;
        listen 0.0.0.0:%d ssl;
        server_name app.test;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        proxy_ssl_verify off;
        location / {
            proxy_pass %s;
            proxy_set_header Host $host;
            proxy_set_header Upgrade $http_upgrade;
            proxy_set_header Connection $http_connection;
        }
    }
}`, port, port, crtSlash, keySlash, httpsBackend.URL))
			},
		},
		{
			name: "yaml",
			build: func(t *testing.T, port int) *Instance {
				return buildFromYAML(t, fmt.Sprintf(`
error_log: {path: stderr, level: crit}
http:
  access_log: {off: true}
  servers:
    - listen: [%d, "0.0.0.0:%d ssl"]
      server_name: [app.test]
      ssl_certificate: "%s"
      ssl_certificate_key: "%s"
      proxy_ssl_verify: false
      locations:
        - path: /
          proxy_pass: "%s"
          proxy_set_header:
            Host: $host
            Upgrade: $http_upgrade
            Connection: $http_connection
`, port, port, crtSlash, keySlash, httpsBackend.URL))
			},
		},
	}

	for _, fm := range formats {
		t.Run(fm.name, func(t *testing.T) {
			port := freeWildcardPort(t)
			dialAddr := fmt.Sprintf("127.0.0.1:%d", port)
			inst := fm.build(t, port)
			errc := startInstance(t, inst)
			defer func() {
				shutdownWithin(inst, 2*time.Second)
				assertNoServeError(t, errc)
			}()

			verifyStream := func(label string, client *http.Client, url string, wantProtoMajor int, wantXFP string) {
				t.Helper()
				chunk1Seen = make(chan struct{})
				req, err := http.NewRequest(http.MethodGet, url, nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("%s GET /stream: %v", label, err)
				}
				defer resp.Body.Close()
				if resp.ProtoMajor != wantProtoMajor {
					t.Fatalf("%s proto = %s, want major %d", label, resp.Proto, wantProtoMajor)
				}
				br := bufio.NewReader(resp.Body)
				line1, err := br.ReadString('\n')
				if err != nil {
					t.Fatalf("%s reading chunk 1: %v", label, err)
				}
				want1 := "xfp=" + wantXFP + ":chunk-1\n"
				if line1 != want1 {
					t.Fatalf("%s chunk 1 = %q, want %q", label, line1, want1)
				}
				close(chunk1Seen)
				line2, err := br.ReadString('\n')
				if err != nil {
					t.Fatalf("%s reading chunk 2: %v", label, err)
				}
				if line2 != "chunk-2\n" {
					t.Fatalf("%s chunk 2 = %q, want %q", label, line2, "chunk-2\n")
				}
			}

			// 1. Plain HTTP -> self-signed HTTPS upstream (normal + streaming).
			plainTr := &http.Transport{}
			defer plainTr.CloseIdleConnections()
			plainClient := &http.Client{Timeout: 3 * time.Second, Transport: plainTr}
			{
				resp, err := plainClient.Get("http://" + dialAddr + "/api/v1")
				if err != nil {
					t.Fatalf("plain GET /api/v1: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				want := "tls-upstream xfp=http host=127.0.0.1 path=/api/v1"
				if resp.StatusCode != http.StatusOK || string(body) != want {
					t.Fatalf("plain proxy = %d %q, want 200 %q", resp.StatusCode, string(body), want)
				}
			}
			verifyStream("plain-h1", plainClient, "http://"+dialAddr+"/stream", 1, "http")

			// 2. HTTPS by IP literal (empty SNI, HTTP/2 ALPN) -> self-signed HTTPS upstream.
			h2IPTr := &http.Transport{
				ForceAttemptHTTP2: true,
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			}
			defer h2IPTr.CloseIdleConnections()
			h2IPClient := &http.Client{Timeout: 3 * time.Second, Transport: h2IPTr}
			{
				resp, err := h2IPClient.Get("https://" + dialAddr + "/api/v2")
				if err != nil {
					t.Fatalf("https IP-literal h2 GET /api/v2: %v", err)
				}
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				want := "tls-upstream xfp=https host=127.0.0.1 path=/api/v2"
				if resp.ProtoMajor != 2 || string(body) != want {
					t.Fatalf("https IP-literal h2 = %s %q, want HTTP/2 %q", resp.Proto, string(body), want)
				}
			}
			verifyStream("https-ip-h2", h2IPClient, "https://"+dialAddr+"/stream", 2, "https")

			// 3. HTTPS HTTP/1.1 -> self-signed HTTPS upstream (streaming).
			h1TLSTr := &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: "app.test"},
				TLSNextProto:    make(map[string]func(string, *tls.Conn) http.RoundTripper),
			}
			defer h1TLSTr.CloseIdleConnections()
			h1TLSClient := &http.Client{Timeout: 3 * time.Second, Transport: h1TLSTr}
			verifyStream("https-h1", h1TLSClient, "https://"+dialAddr+"/stream", 1, "https")

			// 4. Bidirectional ws:// and wss:// upgrades proxied to self-signed HTTPS upstream.
			verifyDuplexWS := func(label string, c net.Conn, wantXFP string) {
				t.Helper()
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				fmt.Fprintf(c, "GET /ws/chat HTTP/1.1\r\nHost: app.test\r\nUpgrade: websocket\r\n"+
					"Connection: Upgrade\r\nSec-WebSocket-Version: 13\r\n"+
					"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n")
				br := bufio.NewReader(c)
				status, err := br.ReadString('\n')
				if err != nil || !strings.Contains(status, "101") {
					t.Fatalf("%s status = %q, err = %v", label, status, err)
				}
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						t.Fatalf("%s reading headers: %v", label, err)
					}
					if strings.TrimSpace(line) == "" {
						break
					}
				}
				greet, err := br.ReadString('\n')
				if err != nil || greet != "WSS-UPSTREAM:"+wantXFP+"\n" {
					t.Fatalf("%s greet = %q, err = %v", label, greet, err)
				}
				if _, err := io.WriteString(c, "ping-payload\n"); err != nil {
					t.Fatalf("%s write: %v", label, err)
				}
				echo, err := br.ReadString('\n')
				if err != nil || echo != "ECHO:ping-payload\n" {
					t.Fatalf("%s echo = %q, err = %v", label, echo, err)
				}
			}

			rawConn, err := net.DialTimeout("tcp", dialAddr, 3*time.Second)
			if err != nil {
				t.Fatalf("ws dial: %v", err)
			}
			verifyDuplexWS("ws->https", rawConn, "http")

			tlsConn, err := tls.DialWithDialer(
				&net.Dialer{Timeout: 3 * time.Second},
				"tcp",
				dialAddr,
				&tls.Config{
					InsecureSkipVerify: true,
					ServerName:         "app.test",
					NextProtos:         []string{"http/1.1"},
				},
			)
			if err != nil {
				t.Fatalf("wss dial: %v", err)
			}
			verifyDuplexWS("wss->https", tlsConn, "https")
		})
	}
}

func TestDualProtoSNIHostMismatchAndMixedVHostIsolation(t *testing.T) {
	dir := t.TempDir()
	crtDefSSL, keyDefSSL := selfSigned(t, dir, "defssl", "defssl.test")
	crtVault, keyVault := selfSigned(t, dir, "vault", "vault.test")
	crtBoth, keyBoth := selfSigned(t, dir, "both", "both.test")
	addr := freeAddr(t)

	// 4 servers sharing one port:
	// - plainonly.test: plain HTTP only (default for plainGroup, no SSL cert)
	// - defssl.test:    SSL only (default for sslGroup)
	// - vault.test:     SSL only (non-default sensitive vhost)
	// - both.test:      both plain HTTP and SSL
	conf := fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s default_server;
        server_name plainonly.test;
        location / { return 200 "plainonly:$scheme"; }
    }
    server {
        listen %s ssl default_server;
        server_name defssl.test;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "defssl:$scheme"; }
    }
    server {
        listen %s ssl;
        server_name vault.test;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "vault:$scheme"; }
    }
    server {
        listen %s;
        listen %s ssl;
        server_name both.test;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "both:$scheme"; }
    }
}`,
		addr,
		addr, filepath.ToSlash(crtDefSSL), filepath.ToSlash(keyDefSSL),
		addr, filepath.ToSlash(crtVault), filepath.ToSlash(keyVault),
		addr, addr, filepath.ToSlash(crtBoth), filepath.ToSlash(keyBoth))

	inst := buildInstance(t, conf)
	errc := startInstance(t, inst)
	defer func() {
		shutdownWithin(inst, 2*time.Second)
		assertNoServeError(t, errc)
	}()

	// 1. Plain HTTP spoofing SSL-only server_names must never hit defssl.test or vault.test;
	//    dual-enabled both.test remains reachable on plain HTTP with scheme=http.
	plainClient := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for _, tc := range []struct {
		host string
		want string
	}{
		{"plainonly.test", "plainonly:http"},
		{"defssl.test", "plainonly:http"},
		{"vault.test", "plainonly:http"},
		{"both.test", "both:http"},
	} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
		req.Host = tc.host
		resp, err := plainClient.Do(req)
		if err != nil {
			t.Fatalf("plain Host=%s: %v", tc.host, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != tc.want {
			t.Fatalf("plain Host=%s got %q, want %q", tc.host, string(b), tc.want)
		}
	}

	// 2. HTTPS with domain-fronting (SNI != Host) and empty SNI:
	//    Requesting plainonly.test via SNI or Host over TLS must never escape into plainGroup
	//    or panic; it must stay inside sslGroup and fall back to defssl.test.
	for _, tc := range []struct {
		name     string
		sni      string
		host     string
		wantCert string
		wantBody string
	}{
		{"empty-sni-plain-host", "", "plainonly.test", "defssl.test", "defssl:https"},
		{"empty-sni-ip-host", "", addr, "defssl.test", "defssl:https"},
		{"plain-sni-plain-host", "plainonly.test", "plainonly.test", "defssl.test", "defssl:https"},
		{"vault-sni-plain-host-fronting", "vault.test", "plainonly.test", "vault.test", "defssl:https"},
		{"both-sni-both-host", "both.test", "both.test", "both.test", "both:https"},
	} {
		tr := &http.Transport{
			DisableKeepAlives: true,
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, ServerName: tc.sni},
		}
		client := &http.Client{Timeout: 3 * time.Second, Transport: tr}
		req, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/", nil)
		req.Host = tc.host
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("https case %s: %v", tc.name, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != tc.wantBody {
			t.Fatalf("https case %s body = %q, want %q", tc.name, string(b), tc.wantBody)
		}
		if gotCert := resp.TLS.PeerCertificates[0].DNSNames[0]; gotCert != tc.wantCert {
			t.Fatalf("https case %s cert = %q, want %q", tc.name, gotCert, tc.wantCert)
		}
	}
}

func waitSniffState(t *testing.T, inst *Instance, wantSniff, wantPending int) {
	t.Helper()
	a := inst.Addrs[0]
	q := a.view.q
	deadline := time.Now().Add(2 * time.Second)
	stable := 0
	for time.Now().Before(deadline) {
		if a.dual.sniffLen() == wantSniff && len(q.pending) == wantPending {
			stable++
			if stable >= 3 {
				return
			}
		} else {
			stable = 0
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for sniffLen=%d pending=%d (got sniffLen=%d pending=%d)",
		wantSniff, wantPending, a.dual.sniffLen(), len(q.pending))
}

func TestDualProtoSniffSemaphoreFullReloadAndShutdown(t *testing.T) {
	dir := t.TempDir()
	crt, key := selfSigned(t, dir, "sem", "app.test")
	crtSlash := filepath.ToSlash(crt)
	keySlash := filepath.ToSlash(key)
	addr := freeAddr(t)

	mkCfg := func(tag string) *config.Config {
		t.Helper()
		ds, err := config.Parse(fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s;
        listen %s ssl;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "%s:$scheme"; }
    }
}`, addr, addr, crtSlash, keySlash, tag))
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(ds)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	inst1, err := New(mkCfg("v1"))
	if err != nil {
		t.Fatal(err)
	}
	errc1 := startInstance(t, inst1)

	// Open maxConcurrentSniffs + 8 silent connections: FIFO eviction closes the
	// oldest 8 so acceptLoop never stalls, leaving the newest 128 in sniffing.
	const extraEvicted = 8
	const totalSilent = maxConcurrentSniffs + extraEvicted
	conns := make([]net.Conn, 0, totalSilent)
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i := 0; i < totalSilent; i++ {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			shutdownWithin(inst1, 2*time.Second)
			t.Fatalf("silent dial #%d: %v", i, err)
		}
		conns = append(conns, c)
	}
	waitSniffState(t, inst1, maxConcurrentSniffs, 0)

	for i := 0; i < extraEvicted; i++ {
		_ = conns[i].SetReadDeadline(time.Now().Add(time.Second))
		var b [1]byte
		if _, err := conns[i].Read(b[:]); !errors.Is(err, io.EOF) {
			shutdownWithin(inst1, 2*time.Second)
			t.Fatalf("expected oldest silent conn #%d to be FIFO-evicted with EOF, got %v", i, err)
		}
	}

	// Reload while all 128 sniff slots are occupied; drain inst1 concurrently as runner.reload does.
	inst2, err := NewReplacing(mkCfg("v2"), Options{}, inst1)
	if err != nil {
		shutdownWithin(inst1, 2*time.Second)
		t.Fatal(err)
	}
	reloadStart := time.Now()
	errc2, err := inst2.StartReplacing(inst1)
	if err != nil {
		shutdownWithin(inst1, 2*time.Second)
		t.Fatal(err)
	}
	oldDone := make(chan struct{})
	go func() {
		shutdownWithin(inst1, 2*time.Second)
		close(oldDone)
	}()

	// The newest pre-reload connection (already in inst1's sniffing set) sends
	// its request during the handoff grace window and must be served by inst2.
	carried := conns[len(conns)-1]
	_ = carried.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(carried, "GET / HTTP/1.1\r\nHost: app.test\r\nConnection: close\r\n\r\n"); err != nil {
		shutdownWithin(inst2, 2*time.Second)
		t.Fatalf("writing to carried pre-reload connection: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(carried), nil)
	if err != nil {
		shutdownWithin(inst2, 2*time.Second)
		t.Fatalf("reading carried pre-reload response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "v2:http" {
		shutdownWithin(inst2, 2*time.Second)
		t.Fatalf("carried connection got %d %q, want 200 %q", resp.StatusCode, string(body), "v2:http")
	}

	<-oldDone
	assertNoServeError(t, errc1)
	if d := time.Since(reloadStart); d > time.Second {
		shutdownWithin(inst2, 2*time.Second)
		t.Fatalf("reload + old Shutdown with 128 idle sniffers took %v, want < 1s", d)
	}

	// Saturate inst2's sniff slots as well and verify full Shutdown aborts immediately.
	const inst2Silent = maxConcurrentSniffs + extraEvicted
	extra := make([]net.Conn, 0, inst2Silent)
	defer func() {
		for _, c := range extra {
			_ = c.Close()
		}
	}()
	for i := 0; i < inst2Silent; i++ {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			shutdownWithin(inst2, 2*time.Second)
			t.Fatalf("inst2 silent dial #%d: %v", i, err)
		}
		extra = append(extra, c)
	}
	waitSniffState(t, inst2, maxConcurrentSniffs, 0)

	shStart := time.Now()
	shutdownWithin(inst2, 2*time.Second)
	assertNoServeError(t, errc2)
	if d := time.Since(shStart); d > 500*time.Millisecond {
		t.Fatalf("inst2 Shutdown with full sniff slots took %v, want < 500ms", d)
	}
}

func TestDualProtoOver160IdleConnectionsNoHeadOfLineBlocking(t *testing.T) {
	dir := t.TempDir()
	crt, key := selfSigned(t, dir, "hol", "app.test")
	addr := freeAddr(t)

	inst := buildInstance(t, fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s;
        listen %s ssl;
        server_name app.test;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "$scheme"; }
    }
}`, addr, addr, filepath.ToSlash(crt), filepath.ToSlash(key)))

	errc := startInstance(t, inst)
	defer func() {
		shutdownWithin(inst, 2*time.Second)
		assertNoServeError(t, errc)
	}()

	// Hold 180 (> 160 = hardSniffGoroutineCap > 128 = maxConcurrentSniffs) idle
	// connections open without triggering any reload.
	const idleCount = 180
	idleConns := make([]net.Conn, 0, idleCount)
	defer func() {
		for _, c := range idleConns {
			_ = c.Close()
		}
	}()
	for i := 0; i < idleCount; i++ {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("idle dial #%d: %v", i, err)
		}
		idleConns = append(idleConns, c)
	}
	waitSniffState(t, inst, maxConcurrentSniffs, 0)

	// Oldest idleCount-maxConcurrentSniffs connections must have been FIFO-evicted.
	for i := 0; i < idleCount-maxConcurrentSniffs; i++ {
		_ = idleConns[i].SetReadDeadline(time.Now().Add(time.Second))
		var b [1]byte
		if _, err := idleConns[i].Read(b[:]); !errors.Is(err, io.EOF) {
			t.Fatalf("idle conn #%d should have been FIFO-evicted, got %v", i, err)
		}
	}

	// Normal concurrent HTTP and HTTPS requests must complete well under 1s (no 10s~50s stall).
	start := time.Now()
	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers*2)
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			c := &http.Client{Timeout: time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			resp, err := c.Get("http://" + addr + "/")
			if err != nil {
				errs <- fmt.Errorf("http: %w", err)
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(b) != "http" {
				errs <- fmt.Errorf("http got %d %q", resp.StatusCode, string(b))
			}
		}()
		go func() {
			defer wg.Done()
			tr := &http.Transport{
				DisableKeepAlives: true,
				ForceAttemptHTTP2: true,
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, ServerName: "app.test"},
			}
			c := &http.Client{Timeout: time.Second, Transport: tr}
			resp, err := c.Get("https://" + addr + "/")
			if err != nil {
				errs <- fmt.Errorf("https: %w", err)
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(b) != "https" || resp.ProtoMajor != 2 {
				errs <- fmt.Errorf("https got %d %q proto=%s", resp.StatusCode, string(b), resp.Proto)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("concurrent HTTP+HTTPS under >=160 idle connections took %v, want < 1s", elapsed)
	}
}

func TestDualProtoReloadHandoffPreservesInFlightSniffAndReadyConns(t *testing.T) {
	dir := t.TempDir()
	crtV1, keyV1 := selfSigned(t, dir, "v1", "v1.test")
	crtV2, keyV2 := selfSigned(t, dir, "v2", "v2.test")
	crtV1Slash, keyV1Slash := filepath.ToSlash(crtV1), filepath.ToSlash(keyV1)
	crtV2Slash, keyV2Slash := filepath.ToSlash(crtV2), filepath.ToSlash(keyV2)

	loadCfg := func(src string) *config.Config {
		t.Helper()
		ds, err := config.Parse(src)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(ds)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	dualConf := func(addr, tag, crt, key string) *config.Config {
		return loadCfg(fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s;
        listen %s ssl;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "%s:$scheme"; }
    }
}`, addr, addr, crt, key, tag))
	}

	plainConf := func(addr, tag string) *config.Config {
		return loadCfg(fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s;
        location / { return 200 "%s:$scheme"; }
    }
}`, addr, tag))
	}

	sslConf := func(addr, tag, crt, key string) *config.Config {
		return loadCfg(fmt.Sprintf(`
http {
    access_log off;
    error_log stderr crit;
    server {
        listen %s ssl;
        ssl_certificate "%s";
        ssl_certificate_key "%s";
        location / { return 200 "%s:$scheme"; }
    }
}`, addr, crt, key, tag))
	}

	verifyPlainConn := func(t *testing.T, c net.Conn, wantBody string) {
		t.Helper()
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: v2.test\r\nConnection: close\r\n\r\n"); err != nil {
			t.Fatalf("writing HTTP request: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("reading HTTP response: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(b) != wantBody {
			t.Fatalf("plain response = %d %q, want 200 %q", resp.StatusCode, string(b), wantBody)
		}
	}

	verifyTLSConn := func(t *testing.T, raw net.Conn, wantCertDNS, wantBody string) {
		t.Helper()
		defer raw.Close()
		_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
		tc := tls.Client(raw, &tls.Config{
			InsecureSkipVerify: true,
			ServerName:         wantCertDNS,
			NextProtos:         []string{"http/1.1"},
		})
		if err := tc.Handshake(); err != nil {
			t.Fatalf("TLS handshake on handed-off conn: %v", err)
		}
		gotCert := tc.ConnectionState().PeerCertificates[0].DNSNames[0]
		if gotCert != wantCertDNS {
			t.Fatalf("handed-off TLS conn used cert %q, want %q", gotCert, wantCertDNS)
		}
		if _, err := io.WriteString(tc, "GET / HTTP/1.1\r\nHost: "+wantCertDNS+"\r\nConnection: close\r\n\r\n"); err != nil {
			t.Fatalf("writing HTTPS request: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(tc), nil)
		if err != nil {
			t.Fatalf("reading HTTPS response: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(b) != wantBody {
			t.Fatalf("https response = %d %q, want 200 %q", resp.StatusCode, string(b), wantBody)
		}
	}

	modes := []struct {
		name      string
		wantPlain bool
		wantTLS   bool
		nextCfg   func(addr string) *config.Config
	}{
		{
			name:      "dual_to_dual",
			wantPlain: true,
			wantTLS:   true,
			nextCfg:   func(addr string) *config.Config { return dualConf(addr, "v2", crtV2Slash, keyV2Slash) },
		},
		{
			name:      "dual_to_plain",
			wantPlain: true,
			wantTLS:   false,
			nextCfg:   func(addr string) *config.Config { return plainConf(addr, "v2") },
		},
		{
			name:      "dual_to_ssl",
			wantPlain: false,
			wantTLS:   true,
			nextCfg:   func(addr string) *config.Config { return sslConf(addr, "v2", crtV2Slash, keyV2Slash) },
		},
	}

	for _, tc := range modes {
		tc := tc
		t.Run(tc.name+"/in_flight_sniff_10ms_after_reload", func(t *testing.T) {
			addr := freeAddr(t)
			inst1, err := New(dualConf(addr, "v1", crtV1Slash, keyV1Slash))
			if err != nil {
				t.Fatal(err)
			}
			errc1 := startInstance(t, inst1)

			var plainC, tlsC net.Conn
			wantSniff := 0
			if tc.wantPlain {
				plainC, err = net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					shutdownWithin(inst1, time.Second)
					t.Fatal(err)
				}
				defer plainC.Close()
				wantSniff++
			}
			if tc.wantTLS {
				tlsC, err = net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					shutdownWithin(inst1, time.Second)
					t.Fatal(err)
				}
				defer tlsC.Close()
				wantSniff++
			}
			// Wait until inst1's dualProtoListener has already accepted the connections into sniffing.
			waitSniffState(t, inst1, wantSniff, 0)

			inst2, err := NewReplacing(tc.nextCfg(addr), Options{}, inst1)
			if err != nil {
				shutdownWithin(inst1, time.Second)
				t.Fatal(err)
			}
			errc2, err := inst2.StartReplacing(inst1)
			if err != nil {
				shutdownWithin(inst1, time.Second)
				t.Fatal(err)
			}
			oldDone := make(chan struct{})
			go func() {
				shutdownWithin(inst1, 2*time.Second)
				close(oldDone)
			}()
			defer func() {
				<-oldDone
				assertNoServeError(t, errc1)
				shutdownWithin(inst2, 2*time.Second)
				assertNoServeError(t, errc2)
			}()

			// First packet arrives 10ms after StartReplacing while conn was in old's sniffing set.
			time.Sleep(10 * time.Millisecond)
			if tc.wantPlain {
				verifyPlainConn(t, plainC, "v2:http")
			}
			if tc.wantTLS {
				verifyTLSConn(t, tlsC, "v2.test", "v2:https")
			}
		})

		t.Run(tc.name+"/pre_sniffed_in_ready_before_reload", func(t *testing.T) {
			rawLn, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := rawLn.Addr().String()
			q := queueListener(rawLn, acceptQueueSize)
			defer q.Close()

			inst1, err := New(dualConf(addr, "v1", crtV1Slash, keyV1Slash))
			if err != nil {
				t.Fatal(err)
			}
			defer shutdownWithin(inst1, time.Second)

			// Create old's view + dualProtoListener without starting old's Accept consumer,
			// so connections that already sent their first byte accumulate in oldDual.ready.
			v1 := q.view()
			oldDual := newDualProtoListener(v1, inst1.Addrs[0].tlsConf)
			defer oldDual.Close()

			wantReady := 0
			var plainC net.Conn
			if tc.wantPlain {
				plainC, err = net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer plainC.Close()
				_ = plainC.SetDeadline(time.Now().Add(2 * time.Second))
				if _, err := io.WriteString(plainC, "GET / HTTP/1.1\r\nHost: v2.test\r\nConnection: close\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				wantReady++
			}

			tlsDone := make(chan error, 1)
			if tc.wantTLS {
				rawTLS, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				wantReady++
				go func() {
					defer rawTLS.Close()
					_ = rawTLS.SetDeadline(time.Now().Add(2 * time.Second))
					cli := tls.Client(rawTLS, &tls.Config{
						InsecureSkipVerify: true,
						ServerName:         "v2.test",
						NextProtos:         []string{"http/1.1"},
					})
					if err := cli.Handshake(); err != nil {
						tlsDone <- fmt.Errorf("TLS handshake failed: %w", err)
						return
					}
					if gotCert := cli.ConnectionState().PeerCertificates[0].DNSNames[0]; gotCert != "v2.test" {
						tlsDone <- fmt.Errorf("served cert %q, want v2.test", gotCert)
						return
					}
					if _, err := io.WriteString(cli, "GET / HTTP/1.1\r\nHost: v2.test\r\nConnection: close\r\n\r\n"); err != nil {
						tlsDone <- err
						return
					}
					resp, err := http.ReadResponse(bufio.NewReader(cli), nil)
					if err != nil {
						tlsDone <- err
						return
					}
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK || string(b) != "v2:https" {
						tlsDone <- fmt.Errorf("https got %d %q, want 200 v2:https", resp.StatusCode, string(b))
						return
					}
					tlsDone <- nil
				}()
			}

			// Wait until oldDual has sniffed the first byte(s) into oldDual.ready.
			deadline := time.Now().Add(2 * time.Second)
			for oldDual.readyLen() < wantReady {
				if time.Now().After(deadline) {
					t.Fatalf("timed out waiting for oldDual.readyLen=%d (got %d)", wantReady, oldDual.readyLen())
				}
				time.Sleep(2 * time.Millisecond)
			}

			// Trigger hot-reload view handoff: closing v1 must requeue oldDual.ready back to q.
			_ = v1.Close()
			if c, err := oldDual.Accept(); !errors.Is(err, net.ErrClosed) {
				if c != nil {
					_ = c.Close()
				}
				t.Fatalf("oldDual.Accept() after view close = (%v, %v), want net.ErrClosed", c, err)
			}

			// Start successor server over q.view() in the target protocol mode.
			inst2, err := New(tc.nextCfg(addr))
			if err != nil {
				t.Fatal(err)
			}
			defer shutdownWithin(inst2, time.Second)
			a2 := inst2.Addrs[0]
			srv2 := &http.Server{Handler: a2, TLSConfig: a2.tlsConf}
			defer srv2.Close()
			v2 := q.view()
			switch {
			case a2.plainGroup != nil && a2.sslGroup != nil:
				go srv2.Serve(newDualProtoListener(v2, a2.tlsConf))
			case a2.sslGroup != nil:
				go srv2.ServeTLS(v2, "", "")
			default:
				go srv2.Serve(v2)
			}

			if tc.wantPlain {
				resp, err := http.ReadResponse(bufio.NewReader(plainC), nil)
				if err != nil {
					t.Fatalf("reading handed-off ready HTTP response: %v", err)
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK || string(b) != "v2:http" {
					t.Fatalf("handed-off ready plain = %d %q, want 200 v2:http", resp.StatusCode, string(b))
				}
			}
			if tc.wantTLS {
				if err := <-tlsDone; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
