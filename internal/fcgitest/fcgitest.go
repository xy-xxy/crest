// Package fcgitest provides a FastCGI server for tests. It works on the level of
// single records, so tests can check how a request was framed and send
// responses no well-behaved server would.
package fcgitest

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Record is one FastCGI record.
type Record struct {
	Type    byte
	ID      uint16
	Content []byte
}

// ReadRecord reads one record and skips its padding.
func ReadRecord(br *bufio.Reader) (Record, error) {
	var h [8]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		return Record{}, err
	}
	if h[0] != 1 {
		return Record{}, fmt.Errorf("version %d", h[0])
	}
	rec := Record{Type: h[1], ID: binary.BigEndian.Uint16(h[2:]), Content: make([]byte, binary.BigEndian.Uint16(h[4:]))}
	if _, err := io.ReadFull(br, rec.Content); err != nil {
		return rec, err
	}
	_, err := br.Discard(int(h[6]))
	return rec, err
}

// Frame encodes one record, with deliberately odd padding.
func Frame(typ byte, content string) string {
	pad := 3
	h := []byte{1, typ, 0, 1, byte(len(content) >> 8), byte(len(content)), byte(pad), 0}
	return string(h) + content + strings.Repeat("\xff", pad)
}

// End encodes an END_REQUEST record.
func End(protocolStatus byte) string {
	return Frame(3, string([]byte{0, 0, 0, 7, protocolStatus, 0, 0, 0}))
}

// OK encodes a complete response with the given header and body.
func OK(header, body string) string {
	var b strings.Builder
	out := header + "\r\n\r\n" + body
	for len(out) > 65535 {
		b.WriteString(Frame(6, out[:65535]))
		out = out[65535:]
	}
	b.WriteString(Frame(6, out) + Frame(6, "") + End(0))
	return b.String()
}

// Request is what arrived for one request.
type Request struct {
	Flags       byte
	Params      map[string]string
	Body        []byte
	ParamFrames int // PARAMS records
	BodyFrames  int // STDIN records
	Conn        int // which accepted connection carried it
}

// ReadRequest parses a request independently of the code under test.
func ReadRequest(br *bufio.Reader) (*Request, error) {
	rec, err := ReadRecord(br)
	if err != nil {
		return nil, err
	}
	if rec.Type != 1 || rec.ID != 1 || len(rec.Content) != 8 || binary.BigEndian.Uint16(rec.Content) != 1 {
		return nil, fmt.Errorf("bad BEGIN_REQUEST %+v", rec)
	}
	req := &Request{Flags: rec.Content[2], Params: map[string]string{}}
	var raw []byte
	for {
		if rec, err = ReadRecord(br); err != nil {
			return nil, err
		}
		if rec.Type != 4 {
			return nil, fmt.Errorf("record type %d inside PARAMS", rec.Type)
		}
		if len(rec.Content) == 0 {
			break
		}
		req.ParamFrames++
		raw = append(raw, rec.Content...)
	}
	size := func() int {
		if raw[0] < 128 {
			n := int(raw[0])
			raw = raw[1:]
			return n
		}
		n := int(binary.BigEndian.Uint32(raw) & 0x7fffffff)
		raw = raw[4:]
		return n
	}
	for len(raw) > 0 {
		n, v := size(), size()
		name := string(raw[:n])
		if _, dup := req.Params[name]; dup {
			return nil, fmt.Errorf("parameter %s sent twice", name)
		}
		req.Params[name] = string(raw[n : n+v])
		raw = raw[n+v:]
	}
	for {
		if rec, err = ReadRecord(br); err != nil {
			return req, err
		}
		if rec.Type != 5 {
			return nil, fmt.Errorf("record type %d inside STDIN", rec.Type)
		}
		if len(rec.Content) == 0 {
			return req, nil
		}
		req.BodyFrames++
		req.Body = append(req.Body, rec.Content...)
	}
}

// Server answers every request with the bytes Respond returns. It keeps the
// connection open when the client asked for that and closes it otherwise.
type Server struct {
	Addr    string // for fastcgi_pass: "host:port" or "unix:/path"
	ln      net.Listener
	mu      sync.Mutex
	conns   []net.Conn
	reqs    []*Request
	open    atomic.Int32
	Respond func(*Request) string
}

// NewServer starts a server on "tcp" or "unix", which the end of the test stops.
func NewServer(t *testing.T, network string, respond func(*Request) string) *Server {
	t.Helper()
	address := "127.0.0.1:0"
	if network == "unix" {
		// t.TempDir can exceed the 104-byte limit of a socket path
		dir, err := os.MkdirTemp("", "fcgi")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		address = filepath.Join(dir, "s.sock")
	}
	ln, err := net.Listen(network, address)
	if err != nil {
		if network == "unix" {
			t.Skipf("unix sockets unavailable: %v", err)
		}
		t.Fatal(err)
	}
	s := &Server{Addr: ln.Addr().String(), ln: ln, Respond: respond}
	if network == "unix" {
		s.Addr = "unix:" + address
	}
	t.Cleanup(s.stop)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, c)
			n := len(s.conns)
			s.mu.Unlock()
			s.open.Add(1)
			go s.serve(c, n)
		}
	}()
	return s
}

func (s *Server) serve(c net.Conn, n int) {
	defer s.open.Add(-1)
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		req, err := ReadRequest(br)
		if err != nil {
			return
		}
		req.Conn = n
		s.mu.Lock()
		s.reqs = append(s.reqs, req)
		s.mu.Unlock()
		if _, err := io.WriteString(c, s.Respond(req)); err != nil || req.Flags&1 == 0 {
			return
		}
	}
}

// NewHastyServer starts a server that answers with raw as soon as it has the
// parameters of a request, whatever becomes of the body: it closes the connection
// or, if the client asked to keep it, skips what still arrives. If raw is empty it
// closes the connection without an answer. It returns the address for fastcgi_pass.
func NewHastyServer(t *testing.T, raw string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	serve := func(c net.Conn) {
		defer c.Close()
		br := bufio.NewReader(c)
		keep := false
		for {
			rec, err := ReadRecord(br)
			if err != nil {
				return
			}
			if rec.Type == 1 {
				keep = rec.Content[2]&1 != 0
			}
			if rec.Type != 4 || len(rec.Content) != 0 {
				continue
			}
			if _, err := io.WriteString(c, raw); err != nil || raw == "" || !keep {
				return
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return ln.Addr().String()
}

func (s *Server) stop() {
	s.ln.Close()
	s.CloseConns()
}

// Open returns the number of open connections.
func (s *Server) Open() int { return int(s.open.Load()) }

// CloseConns closes every connection, like a restarting php-fpm.
func (s *Server) CloseConns() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		c.Close()
	}
}

// Requests returns what has arrived so far.
func (s *Server) Requests() []*Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*Request(nil), s.reqs...)
}

// Last returns the most recent request.
func (s *Server) Last(t *testing.T) *Request {
	t.Helper()
	reqs := s.Requests()
	if len(reqs) == 0 {
		t.Fatal("the backend got no request")
	}
	return reqs[len(reqs)-1]
}
