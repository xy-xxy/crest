package logging

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AccessRecord holds the per-request values access log variables resolve from.
type AccessRecord struct {
	RemoteAddr   string
	User         string
	Time         time.Time
	Request      string // "GET /x HTTP/1.1"
	Status       int
	BodyBytes    int64
	Referer      string
	UserAgent    string
	Host         string
	Duration     time.Duration
	UpstreamAddr string
	// Extra resolves variables the record does not model directly (e.g. map
	// targets, $arg_*); ok=false falls through to "-".
	Extra func(name string) (string, bool)
}

type segment struct {
	literal string
	varName string
}

// AccessLogger is the access-log sink; both a single log and a
// success/fail split satisfy it.
type AccessLogger interface {
	Log(AccessRecord)
	Close()
	Reopen() error
}

type AccessLog struct {
	mu     sync.Mutex
	w      io.Writer
	closer io.Closer
	rf     *RotatingFile
	segs   []segment
}

// OpenAccess creates an access log with default rotation. Path "" or "stdout"
// writes to stdout.
func OpenAccess(path, format string) (*AccessLog, error) {
	return OpenAccessWithRotate(path, format, DefaultRotateOptions())
}

// OpenAccessWithRotate creates an access log using the given rotation options
// for file destinations.
func OpenAccessWithRotate(path, format string, opts RotateOptions) (*AccessLog, error) {
	l := &AccessLog{segs: parseFormat(format)}
	switch path {
	case "", "-", "stdout", "/dev/stdout":
		l.w = os.Stdout
	case "stderr", "/dev/stderr":
		l.w = os.Stderr
	default:
		rf, err := OpenRotatingFile(path, opts)
		if err != nil {
			return nil, err
		}
		l.w = rf
		l.closer = rf
		l.rf = rf
	}
	return l, nil
}

// Reopen closes and reopens the backing file so an external rotator can move
// it aside, mirroring nginx's "reopen" signal. No-op for std streams.
func (l *AccessLog) Reopen() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rf == nil || l.w == nil {
		return nil
	}
	return l.rf.Reopen()
}

func (l *AccessLog) Log(r AccessRecord) {
	if l == nil {
		return
	}
	buf := make([]byte, 0, 256)
	for _, s := range l.segs {
		if s.varName == "" {
			buf = append(buf, s.literal...)
		} else {
			buf = append(buf, resolve(&r, s.varName)...)
		}
	}
	buf = append(buf, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w == nil {
		return
	}
	_, _ = l.w.Write(buf)
}

func (l *AccessLog) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closer != nil {
		l.closer.Close()
		l.closer = nil
	}
	l.w = nil
}

// SplitAccessLog routes successful responses (status < 400) and failures
// (>= 400) to separate logs.
type SplitAccessLog struct {
	success *AccessLog
	fail    *AccessLog
}

func OpenSplit(successPath, failPath, format string) (*SplitAccessLog, error) {
	return OpenSplitWithRotate(successPath, failPath, format, DefaultRotateOptions())
}

func OpenSplitWithRotate(successPath, failPath, format string, opts RotateOptions) (*SplitAccessLog, error) {
	s, err := OpenAccessWithRotate(successPath, format, opts)
	if err != nil {
		return nil, err
	}
	f, err := OpenAccessWithRotate(failPath, format, opts)
	if err != nil {
		s.Close()
		return nil, err
	}
	return &SplitAccessLog{success: s, fail: f}, nil
}

func (s *SplitAccessLog) Log(r AccessRecord) {
	if s == nil {
		return
	}
	if r.Status >= 400 {
		s.fail.Log(r)
	} else {
		s.success.Log(r)
	}
}

func (s *SplitAccessLog) Close() {
	if s == nil {
		return
	}
	s.success.Close()
	s.fail.Close()
}

func (s *SplitAccessLog) Reopen() error {
	if s == nil {
		return nil
	}
	if err := s.success.Reopen(); err != nil {
		return err
	}
	return s.fail.Reopen()
}

func resolve(r *AccessRecord, name string) string {
	switch name {
	case "remote_addr":
		return dash(r.RemoteAddr)
	case "remote_user":
		return dash(r.User)
	case "time_local":
		return r.Time.Format("02/Jan/2006:15:04:05 -0700")
	case "request":
		return dash(r.Request)
	case "status":
		return strconv.Itoa(r.Status)
	case "body_bytes_sent":
		return strconv.FormatInt(r.BodyBytes, 10)
	case "http_referer":
		return dash(r.Referer)
	case "http_user_agent":
		return dash(r.UserAgent)
	case "host":
		return dash(r.Host)
	case "request_time":
		return fmt.Sprintf("%.3f", r.Duration.Seconds())
	case "upstream_addr":
		return dash(r.UpstreamAddr)
	}
	if r.Extra != nil {
		if v, ok := r.Extra(name); ok {
			return dash(v)
		}
	}
	return "-"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func parseFormat(f string) []segment {
	var segs []segment
	var lit []byte
	i := 0
	for i < len(f) {
		if f[i] == '$' {
			if name := bracedName(f[i+1:]); name != "" {
				if len(lit) > 0 {
					segs = append(segs, segment{literal: string(lit)})
					lit = nil
				}
				segs = append(segs, segment{varName: name})
				i += len("${}") + len(name)
				continue
			}
			j := i + 1
			if j < len(f) && f[j] >= '1' && f[j] <= '9' {
				j++ // $1-$9 are capture groups, whatever follows
			} else {
				for j < len(f) && isVarChar(f[j]) {
					j++
				}
			}
			if j > i+1 {
				if len(lit) > 0 {
					segs = append(segs, segment{literal: string(lit)})
					lit = nil
				}
				segs = append(segs, segment{varName: f[i+1 : j]})
				i = j
				continue
			}
		}
		lit = append(lit, f[i])
		i++
	}
	if len(lit) > 0 {
		segs = append(segs, segment{literal: string(lit)})
	}
	return segs
}

// bracedName returns the name in a leading "{name}", as vars.Parse reads it. It is ""
// if there is none or the brace is not closed; the text is then taken literally.
func bracedName(s string) string {
	if !strings.HasPrefix(s, "{") {
		return ""
	}
	end := strings.IndexByte(s, '}')
	if end < 0 {
		return ""
	}
	return s[1:end]
}

func isVarChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}
