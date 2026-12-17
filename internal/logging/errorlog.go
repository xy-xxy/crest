package logging

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelNotice
	LevelWarn
	LevelError
	LevelCrit
)

var levelNames = map[Level]string{
	LevelDebug:  "debug",
	LevelInfo:   "info",
	LevelNotice: "notice",
	LevelWarn:   "warn",
	LevelError:  "error",
	LevelCrit:   "crit",
}

func ParseLevel(s string) (Level, bool) {
	for lv, name := range levelNames {
		if name == s {
			return lv, true
		}
	}
	return 0, false
}

type ErrorLog struct {
	mu     sync.Mutex
	w      io.Writer
	closer io.Closer
	rf     *RotatingFile
	min    Level
}

// OpenError creates an error log with default rotation. Path "" or "stderr"
// writes to stderr.
func OpenError(path string, min Level) (*ErrorLog, error) {
	return OpenErrorWithRotate(path, min, DefaultRotateOptions())
}

// OpenErrorWithRotate creates an error log using the given rotation options
// for file destinations.
func OpenErrorWithRotate(path string, min Level, opts RotateOptions) (*ErrorLog, error) {
	switch path {
	case "", "stderr", "/dev/stderr":
		return &ErrorLog{w: os.Stderr, min: min}, nil
	case "-", "stdout", "/dev/stdout":
		return &ErrorLog{w: os.Stdout, min: min}, nil
	}
	rf, err := OpenRotatingFile(path, opts)
	if err != nil {
		return nil, err
	}
	return &ErrorLog{w: rf, closer: rf, rf: rf, min: min}, nil
}

// OpenErrorWriter creates an error log over an arbitrary writer (e.g. a tee of
// stderr and a rotating console file). Reopen is a no-op here; the caller owns
// the underlying writer's lifecycle and reopen.
func OpenErrorWriter(w io.Writer, min Level) *ErrorLog {
	return &ErrorLog{w: w, min: min}
}

// Reopen reopens the backing file for log rotation. No-op for std streams.
func (l *ErrorLog) Reopen() error {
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

func (l *ErrorLog) Logf(lv Level, format string, args ...any) {
	if l == nil || lv < l.min {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.w == nil {
		return
	}
	fmt.Fprintf(l.w, "%s [%s] %s\n",
		time.Now().Format("2006/01/02 15:04:05"), levelNames[lv], fmt.Sprintf(format, args...))
}

// StdLogger adapts l for stdlib components that take a *log.Logger, such as
// http.Server.ErrorLog and httputil.ReverseProxy.ErrorLog. Left nil, those
// fields fall back to the bare os.Stderr, bypassing the configured error_log
// with its level filter and rotation. Each message becomes one Logf call at
// level lv. The result is never nil: a nil l yields a logger that discards.
func (l *ErrorLog) StdLogger(lv Level) *log.Logger {
	if l == nil {
		return log.New(io.Discard, "", 0)
	}
	// flag 0: Logf already prefixes the timestamp.
	return log.New(&stdLogWriter{l: l, lv: lv}, "", 0)
}

// stdLogWriter receives one Write per log.Logger message.
type stdLogWriter struct {
	l  *ErrorLog
	lv Level
}

func (w *stdLogWriter) Write(p []byte) (int, error) {
	// Logf ends the entry itself; newlines inside the message (the stack trace
	// of "http: panic serving") stay. The message may quote client input, so it
	// must never be used as the format string.
	w.l.Logf(w.lv, "%s", strings.TrimRight(string(p), "\r\n"))
	return len(p), nil
}

func (l *ErrorLog) Close() {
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

func openLogFile(path string) (*os.File, error) {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
}
