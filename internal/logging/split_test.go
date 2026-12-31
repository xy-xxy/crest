package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAccessLogCaptureVariables(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.log")
	l, err := OpenAccess(file, "$1_x $12 $Tenant $status")
	if err != nil {
		t.Fatal(err)
	}
	l.Log(AccessRecord{Status: 200, Extra: func(name string) (string, bool) { return "<" + name + ">", true }})
	l.Close()
	if got, _ := os.ReadFile(file); string(got) != "<1>_x <1>2 <Tenant> 200\n" {
		t.Errorf("got %q", got)
	}
}

func TestAccessLogBracedVariables(t *testing.T) {
	extra := func(name string) (string, bool) { return "<" + name + ">", true }
	for format, want := range map[string]string{
		"${1}0 ${host}_x ${status}ms":       "<1>0 a.test_x 200ms",
		"$1${1}$host${host}":                "<1><1>a.testa.test",
		"${12} ${Tenant}":                   "<12> <Tenant>",
		"${host":                            "${host",
		"$host ${ $status":                  "a.test ${ 200",
		"${} $ {host} $":                    "${} $ {host} $",
		"{\"h\":\"${host}\",\"s\":$status}": "{\"h\":\"a.test\",\"s\":200}",
	} {
		file := filepath.Join(t.TempDir(), "a.log")
		l, err := OpenAccess(file, format)
		if err != nil {
			t.Fatal(err)
		}
		l.Log(AccessRecord{Status: 200, Host: "a.test", Extra: extra})
		l.Close()
		if got, _ := os.ReadFile(file); string(got) != want+"\n" {
			t.Errorf("%s: got %q, want %q", format, got, want)
		}
	}
}

func TestSplitAccessLog(t *testing.T) {
	dir := t.TempDir()
	sp := filepath.Join(dir, "success.log")
	fp := filepath.Join(dir, "fail.log")
	s, err := OpenSplit(sp, fp, "$request $status")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.Log(AccessRecord{Request: "GET /a", Status: 200, Time: now}) // success
	s.Log(AccessRecord{Request: "GET /b", Status: 302, Time: now}) // success (<400)
	s.Log(AccessRecord{Request: "GET /c", Status: 404, Time: now}) // fail
	s.Log(AccessRecord{Request: "GET /d", Status: 503, Time: now}) // fail
	s.Close()

	success, _ := os.ReadFile(sp)
	fail, _ := os.ReadFile(fp)

	if n := strings.Count(string(success), "\n"); n != 2 {
		t.Errorf("success.log: want 2 lines, got %d:\n%s", n, success)
	}
	if n := strings.Count(string(fail), "\n"); n != 2 {
		t.Errorf("fail.log: want 2 lines, got %d:\n%s", n, fail)
	}
	if !strings.Contains(string(success), "/a") || !strings.Contains(string(success), "/b") {
		t.Error("success.log missing 2xx/3xx entries")
	}
	if !strings.Contains(string(fail), "/c") || !strings.Contains(string(fail), "/d") {
		t.Error("fail.log missing 4xx/5xx entries")
	}
	if strings.Contains(string(success), "/c") {
		t.Error("failure leaked into success.log")
	}
}
