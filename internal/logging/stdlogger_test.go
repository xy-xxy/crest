package logging

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

const stampRE = `\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}`

func TestStdLoggerFormat(t *testing.T) {
	for _, tc := range []struct {
		name, msg, want string
	}{
		{"plain", "http: TLS handshake error from 127.0.0.1:5: EOF", "http: TLS handshake error from 127.0.0.1:5: EOF"},
		{"percent sequences stay literal", `bad path "/%s/%x/%d%%/%!" 100%`, `bad path "/%s/%x/%d%%/%!" 100%`},
		{"empty message", "", ""},
		{"only line breaks", "\r\n\n", ""},
		{"inner blank line", "first\n\nlast\n", "first\n\nlast"},
		{"trailing line breaks are dropped", "tail\r\n\r\n", "tail"},
		{"inner line breaks are kept", "http: panic serving x: boom\ngoroutine 1 [running]:\n\tmain.go:1\n", "http: panic serving x: boom\ngoroutine 1 [running]:\n\tmain.go:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			OpenErrorWriter(&buf, LevelError).StdLogger(LevelError).Print(tc.msg)
			// exactly one timestamp: log.Logger must not add its own
			want := regexp.MustCompile(`^` + stampRE + ` \[error\] ` + regexp.QuoteMeta(tc.want) + `\n$`)
			if !want.MatchString(buf.String()) {
				t.Fatalf("got %q, want match for %s", buf.String(), want)
			}
		})
	}
}

func TestStdLoggerLevelFilter(t *testing.T) {
	var buf bytes.Buffer
	l := OpenErrorWriter(&buf, LevelCrit)
	l.StdLogger(LevelError).Print("suppressed")
	if buf.Len() != 0 {
		t.Fatalf("error_log crit let an error-level message through: %q", buf.String())
	}
	l.StdLogger(LevelCrit).Print("kept")
	if !strings.HasSuffix(buf.String(), " [crit] kept\n") {
		t.Fatalf("crit-level message missing: %q", buf.String())
	}
}

func TestStdLoggerNilErrorLogDiscards(t *testing.T) {
	var l *ErrorLog
	lg := l.StdLogger(LevelError)
	if lg == nil {
		t.Fatal("nil *log.Logger: net/http would fall back to os.Stderr")
	}
	lg.Print("dropped") // must not panic
}

func TestStdLoggerFollowsRotationReopenAndClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "err.log")
	l, err := OpenErrorWithRotate(path, LevelError, RotateOptions{MaxSize: 64, MaxBackups: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	lg := l.StdLogger(LevelError)

	lg.Print("first " + strings.Repeat("a", 40))
	lg.Print("second")
	backups := listRotatedBackups(t, dir, "err", ".log")
	if len(backups) != 1 {
		t.Fatalf("backups = %v, want one: StdLogger output must count towards rotation", backups)
	}
	if b, err := os.ReadFile(path); err != nil || !strings.HasSuffix(string(b), " [error] second\n") || strings.Contains(string(b), "first") {
		t.Fatalf("active log after rotation = %q, %v", b, err)
	}

	// the logger handed out earlier keeps working across -s reopen
	if err := l.Reopen(); err != nil {
		t.Fatal(err)
	}
	lg.Print("third")
	if b, err := os.ReadFile(path); err != nil || !strings.HasSuffix(string(b), " [error] third\n") {
		t.Fatalf("log after reopen = %q, %v", b, err)
	}

	// A replaced instance closes its log while net/http may still report
	// errors of draining connections: no panic, and the file stays closed.
	l.Close()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				lg.Printf("late %d", i)
			}
		}()
	}
	wg.Wait()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a late write reopened the closed log (stat err = %v)", err)
	}
}
