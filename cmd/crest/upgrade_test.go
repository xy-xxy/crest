package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestReleaseAssetName(t *testing.T) {
	for _, tc := range []struct {
		platform upgradePlatform
		want     string
	}{
		{upgradePlatform{"linux", "amd64", "go1.26.0", 0}, "crest-linux-amd64"},
		{upgradePlatform{"linux", "amd64", "go1.20.14", 0}, "crest-linux-amd64"},
		{upgradePlatform{"linux", "arm64", "go1.26.0", 0}, "crest-linux-arm64"},
		{upgradePlatform{"windows", "386", "go1.20.14", 6}, "crest-win7-386.exe"},
		{upgradePlatform{"windows", "386", "go1.26.0", 10}, "crest-win7-386.exe"},
		{upgradePlatform{"windows", "amd64", "go1.26.0", 10}, "crest.exe"},
		// a Win7 build stays one, even on a current Windows
		{upgradePlatform{"windows", "amd64", "go1.20.14", 10}, "crest-win7-amd64.exe"},
		{upgradePlatform{"windows", "amd64", "go1.20", 10}, "crest-win7-amd64.exe"},
		{upgradePlatform{"windows", "amd64", "go1.20.14", 6}, "crest-win7-amd64.exe"},
		// Windows 7 through 8.1 are kernel 6.x whatever built the binary
		{upgradePlatform{"windows", "amd64", "go1.26.0", 6}, "crest-win7-amd64.exe"},
		{upgradePlatform{"windows", "amd64", "go1.26.0", 0}, "crest-win7-amd64.exe"},
		{upgradePlatform{"windows", "amd64", "go1.2", 10}, "crest.exe"},
		{upgradePlatform{"windows", "arm64", "go1.26.0", 10}, ""},
		{upgradePlatform{"linux", "386", "go1.26.0", 0}, ""},
		{upgradePlatform{"linux", "arm", "go1.26.0", 0}, ""},
		{upgradePlatform{"darwin", "arm64", "go1.26.0", 0}, ""},
		{upgradePlatform{"darwin", "amd64", "go1.26.0", 0}, ""},
		{upgradePlatform{"freebsd", "amd64", "go1.26.0", 0}, ""},
	} {
		got, ok := releaseAssetName(tc.platform)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("releaseAssetName(%+v) = %q, %v; want %q", tc.platform, got, ok, tc.want)
		}
	}
}

func TestReleaseVersionOrder(t *testing.T) {
	ascending := []string{"0.7.0", "v1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "v1.0.0", "1.4.2", "1.5.0", "1.10.0", "2.0.0"}
	for i, a := range ascending {
		for j, b := range ascending {
			va, okA := parseReleaseVersion(a)
			vb, okB := parseReleaseVersion(b)
			if !okA || !okB {
				t.Fatalf("cannot parse %q or %q", a, b)
			}
			got := va.compare(vb)
			if (got < 0) != (i < j) || (got > 0) != (i > j) {
				t.Errorf("compare(%s, %s) = %d", a, b, got)
			}
		}
	}
	for _, bad := range []string{"", "dev", "v1", "1.5", "1.5.0.1", "vv1.5.0", "1.5.x", "1.5.0/../..", "1.5.0-", "latest", "1.99999999999999999999.0"} {
		if _, ok := parseReleaseVersion(bad); ok {
			t.Errorf("accepted version %q", bad)
		}
	}
	target, _ := parseReleaseVersion("v0.1.0")
	if compareToTarget("dev", target) >= 0 {
		t.Error("a development build must be upgradable to any release")
	}
}

func TestParseUpgradeArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want upgradeOptions
	}{
		{nil, upgradeOptions{}},
		{[]string{"--check"}, upgradeOptions{check: true}},
		{[]string{"--version", "1.5.0"}, upgradeOptions{version: "v1.5.0"}},
		{[]string{"--version=v1.5.0", "--force", "--no-restart", "-c", "a.yml"}, upgradeOptions{version: "v1.5.0", force: true, noRestart: true, config: "a.yml"}},
	} {
		got, err := parseUpgradeArgs(tc.args, io.Discard)
		if err != nil || got != tc.want {
			t.Errorf("parseUpgradeArgs(%q) = %+v, %v; want %+v", tc.args, got, err, tc.want)
		}
	}
	for _, args := range [][]string{{"v1.5.0"}, {"--version", ""}, {"--version", "latest"}, {"--version", "../latest"}, {"-c", ""}, {"--bogus"}} {
		if _, err := parseUpgradeArgs(args, io.Discard); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
}

func TestUpgradeCommandIsDispatched(t *testing.T) {
	var out bytes.Buffer
	handled, err := dispatchServiceCommand([]string{"upgrade", "-h"}, &out)
	if !handled || err != nil || !strings.Contains(out.String(), "-no-restart") {
		t.Fatalf("handled=%v err=%v output:\n%s", handled, err, out.String())
	}
	err = executeServiceCommand([]string{"bogus"}, io.Discard, &fakeServiceManager{}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "upgrade") {
		t.Fatalf("unknown command error does not mention upgrade: %v", err)
	}
}

func TestParseChecksum(t *testing.T) {
	a, b := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	sums := a + "  crest.exe\r\n" + strings.ToUpper(b) + " *crest-linux-amd64\n\n# comment line here\n"
	if got, err := parseChecksum([]byte(sums), "crest.exe"); err != nil || got != a {
		t.Errorf("crest.exe = %q, %v", got, err)
	}
	if got, err := parseChecksum([]byte(sums), "crest-linux-amd64"); err != nil || got != b {
		t.Errorf("crest-linux-amd64 = %q, %v", got, err)
	}
	for name, data := range map[string]string{
		"missing":     a + "  other\n",
		"suffix only": a + "  not-crest.exe\n",
		"short":       "abcd  crest.exe\n",
		"not hex":     strings.Repeat("zz", 32) + "  crest.exe\n",
		"conflicting": a + "  crest.exe\n" + b + "  crest.exe\n",
		"empty":       "",
	} {
		if got, err := parseChecksum([]byte(data), "crest.exe"); err == nil {
			t.Errorf("%s: accepted %q", name, got)
		}
	}
}

func TestParseSystemdUnit(t *testing.T) {
	for _, config := range []string{"/etc/crest/crest.yml", `/etc/crest configs/quote"-$name-%n\x.conf`, "/etc/配置/crest.yml"} {
		spec := serviceSpec{Executable: "/opt/Crest $App 100%/crest", Arguments: []string{"run-service", "-c", config}, WorkingDirectory: "/etc/crest configs"}
		exe, got := parseSystemdUnit(systemdUnit(spec))
		if exe != spec.Executable || got != config {
			t.Errorf("round trip = %q, %q; want %q, %q", exe, got, spec.Executable, config)
		}
	}
	for _, tc := range []struct{ unit, exe, config string }{
		{"[Service]\nExecStart=-/opt/crest -c /etc/crest.conf\n", "/opt/crest", "/etc/crest.conf"},
		{"[Service]\nWorkingDirectory=/etc/crest\nExecStart=/opt/crest \\\n  -c=conf/crest.yml\n", "/opt/crest", "/etc/crest/conf/crest.yml"},
		{"[Service]\nExecStart=/opt/crest -c crest.yml\n", "/opt/crest", ""},
		{"[Service]\nExecStart=/opt/crest\n", "/opt/crest", ""},
		{"[Service]\nExecStart=/opt/crest -c\n", "/opt/crest", ""},
		{"[Unit]\nExecStart=/opt/crest -c /etc/crest.yml\n", "", ""},
		{"", "", ""},
	} {
		if exe, config := parseSystemdUnit(tc.unit); exe != tc.exe || config != tc.config {
			t.Errorf("parseSystemdUnit(%q) = %q, %q; want %q, %q", tc.unit, exe, config, tc.exe, tc.config)
		}
	}
}

// upgradeHelperEnv makes a copy of the test binary act as crest: "upgrade"
// upgrades itself, "serve" is the service process. The stub release below
// understands "serve" as well.
const upgradeHelperEnv = "CREST_TEST_UPGRADE_HELPER"

const stubVersion = "1.6.0"

// stubSource stands in for a released crest: enough of -v, -t and serving to
// go through an upgrade.
const stubSource = `package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

var version, serveFails string

func main() {
	if os.Getenv("` + upgradeHelperEnv + `") == "serve" {
		if serveFails != "" {
			os.Exit(3)
		}
		fmt.Println("serving", version)
		io.Copy(io.Discard, os.Stdin)
		return
	}
	switch {
	case len(os.Args) == 2 && os.Args[1] == "-v":
		fmt.Println("crest version: crest/" + version)
	case len(os.Args) == 4 && os.Args[1] == "-t" && os.Args[2] == "-c":
		b, err := os.ReadFile(os.Args[3])
		if err != nil || strings.Contains(string(b), "unsupported") {
			fmt.Fprintln(os.Stderr, "crest: [emerg] stub rejects", os.Args[3])
			os.Exit(1)
		}
	default:
		os.Exit(2)
	}
}
`

func buildStub(t *testing.T, serveFails bool) []byte {
	t.Helper()
	dir := t.TempDir()
	src, exe := filepath.Join(dir, "stub.go"), filepath.Join(dir, "stub.exe")
	writeConf(t, src, stubSource)
	ldflags := "-X main.version=" + stubVersion
	if serveFails {
		ldflags += " -X main.serveFails=1"
	}
	cmd := exec.Command(testGoBin(), "build", "-ldflags", ldflags, "-o", exe, src)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build stub: %v\n%s", err, out)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var goodStub struct {
	once sync.Once
	data []byte
}

func stubBinary(t *testing.T) []byte {
	t.Helper()
	goodStub.once.Do(func() { goodStub.data = buildStub(t, false) })
	if goodStub.data == nil {
		t.Fatal("stub binary is not available")
	}
	return goodStub.data
}

// fakeGitHub serves one release. Fields may be changed before the first
// request to publish something broken.
type fakeGitHub struct {
	tag       string
	draft     bool
	assetName string
	binary    []byte // what the download returns
	size      int64  // what the release lists
	sums      string // "" publishes no SHA256SUMS.txt

	mu       sync.Mutex
	requests []string
	headers  []http.Header
	url      string
}

func newFakeGitHub(t *testing.T, platform upgradePlatform, binary []byte) *fakeGitHub {
	t.Helper()
	name, ok := releaseAssetName(platform)
	if !ok {
		name = "crest-unsupported"
	}
	sum := sha256.Sum256(binary)
	g := &fakeGitHub{
		tag: "v" + stubVersion, assetName: name, binary: binary, size: int64(len(binary)),
		sums: strings.Repeat("0", 64) + "  other\n" + hex.EncodeToString(sum[:]) + "  " + name + "\n",
	}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.requests = append(g.requests, r.URL.Path)
	g.headers = append(g.headers, r.Header.Clone())
	g.mu.Unlock()
	const releases = "/repos/xy-xxy/crest/releases/"
	switch r.URL.Path {
	case releases + "latest", releases + "tags/" + g.tag:
		assets := []map[string]any{{"name": g.assetName, "size": g.size, "browser_download_url": g.url + "/dl/binary"}}
		if g.sums != "" {
			assets = append(assets, map[string]any{"name": "SHA256SUMS.txt", "size": len(g.sums), "browser_download_url": g.url + "/dl/sums"})
		}
		json.NewEncoder(w).Encode(map[string]any{"tag_name": g.tag, "draft": g.draft, "assets": assets})
	case "/dl/sums":
		io.WriteString(w, g.sums)
	case "/dl/binary": // GitHub redirects to its storage host
		http.Redirect(w, r, "/storage/binary", http.StatusFound)
	case "/storage/binary":
		w.Write(g.binary)
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeGitHub) downloadedBinary() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.requests {
		if p == "/dl/binary" {
			return true
		}
	}
	return false
}

// upgradeServiceManager scripts the service and records what was done to it.
type upgradeServiceManager struct {
	fakeServiceManager
	state                          serviceState
	inspectErr, restartErr, startE error
	onStart                        func()
}

func (m *upgradeServiceManager) Inspect() (serviceState, error) { return m.state, m.inspectErr }
func (m *upgradeServiceManager) Restart() error {
	m.calls = append(m.calls, "restart")
	if m.restartErr != nil {
		m.state.Running = false
	}
	return m.restartErr
}
func (m *upgradeServiceManager) Start() error {
	m.calls = append(m.calls, "start")
	if m.onStart != nil {
		m.onStart()
	}
	return m.startE
}

// hostPlatform is a supported platform whose replacement strategy also works
// on the machine running the tests.
func hostPlatform() upgradePlatform {
	if runtime.GOOS == "windows" {
		return upgradePlatform{goos: "windows", goarch: "amd64", goVersion: "go1.26.0", windowsMajor: 10}
	}
	return upgradePlatform{goos: "linux", goarch: "amd64", goVersion: "go1.26.0"}
}

var windowsPlatform = upgradePlatform{goos: "windows", goarch: "amd64", goVersion: "go1.26.0", windowsMajor: 10}

const oldBinary = "previous crest binary"

type upgradeFixture struct {
	*upgrader
	t       *testing.T
	github  *fakeGitHub
	service *upgradeServiceManager
	dir     string
	output  bytes.Buffer
}

func newUpgradeFixture(t *testing.T, platform upgradePlatform) *upgradeFixture {
	t.Helper()
	f := &upgradeFixture{t: t, dir: t.TempDir(), service: &upgradeServiceManager{}}
	f.github = newFakeGitHub(t, platform, stubBinary(t))
	exe := filepath.Join(f.dir, "crest.exe")
	if err := os.WriteFile(exe, []byte(oldBinary), 0750); err != nil {
		t.Fatal(err)
	}
	client := newUpgradeClient()
	t.Cleanup(client.CloseIdleConnections)
	f.upgrader = &upgrader{
		out: &f.output, current: "1.5.0", platform: platform,
		apiBase: f.github.url, client: client, exe: exe, manager: f.service,
		findConfig: func() (string, error) { return "", errors.New("none") },
		rename:     renameExecutable, remove: removeExecutable, now: time.Now,
	}
	return f
}

func (f *upgradeFixture) upgrade(args ...string) error {
	f.t.Helper()
	opts, err := parseUpgradeArgs(args, io.Discard)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.run(context.Background(), opts)
}

func (f *upgradeFixture) files() []string {
	f.t.Helper()
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func (f *upgradeFixture) assertContent(name, want string) {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, name))
	if err != nil {
		f.t.Fatal(err)
	}
	if string(b) != want {
		f.t.Fatalf("%s has unexpected content (%d bytes)\noutput:\n%s", name, len(b), f.output.String())
	}
}

// assertUntouched checks that a refused upgrade left no trace.
func (f *upgradeFixture) assertUntouched(err error, wantErr string) {
	f.t.Helper()
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		f.t.Fatalf("error = %v; want it to contain %q", err, wantErr)
	}
	f.assertContent("crest.exe", oldBinary)
	if got := f.files(); !reflect.DeepEqual(got, []string{"crest.exe"}) {
		f.t.Fatalf("left files behind: %v", got)
	}
	if len(f.service.calls) != 0 {
		f.t.Fatalf("service was touched: %v", f.service.calls)
	}
}

func (f *upgradeFixture) assertUpgraded(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatalf("upgrade failed: %v\n%s", err, f.output.String())
	}
	f.assertContent("crest.exe", string(stubBinary(f.t)))
	f.assertContent("crest.exe.bak", oldBinary)
	if got := f.files(); !reflect.DeepEqual(got, []string{"crest.exe", "crest.exe.bak"}) {
		f.t.Fatalf("files after upgrade: %v", got)
	}
}

func (f *upgradeFixture) assertOutput(want string) {
	f.t.Helper()
	if !strings.Contains(f.output.String(), want) {
		f.t.Fatalf("output lacks %q:\n%s", want, f.output.String())
	}
}

func TestUpgradeCheckChangesNothing(t *testing.T) {
	darwin := upgradePlatform{goos: "darwin", goarch: "arm64", goVersion: "go1.26.0"}
	for _, tc := range []struct {
		name, current string
		platform      upgradePlatform
		args          []string
		want          []string
	}{
		{"update", "1.5.0", hostPlatform(), []string{"--check"}, []string{"Current version: v1.5.0", "Latest version: v1.6.0", "update is available"}},
		{"same", "1.6.0", hostPlatform(), []string{"--check"}, []string{"already up to date"}},
		{"older target", "1.7.0", hostPlatform(), []string{"--check", "--version", "1.6.0"}, []string{"Target version: v1.6.0", "--force"}},
		{"development build", "dev", hostPlatform(), []string{"--check"}, []string{"dev (development build)", "update is available"}},
		{"no prebuilt binary", "1.5.0", darwin, []string{"--check"}, []string{"Latest version: v1.6.0", "no prebuilt binary is published for darwin/arm64"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpgradeFixture(t, tc.platform)
			f.current = tc.current
			f.service.state = serviceState{Running: true}
			f.exe = filepath.Join(f.dir, "missing", "crest") // must not be looked at
			if err := f.upgrade(tc.args...); err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				f.assertOutput(want)
			}
			if len(f.github.requests) != 1 || len(f.service.calls) != 0 {
				t.Fatalf("requests=%v service calls=%v", f.github.requests, f.service.calls)
			}
			if got := f.files(); !reflect.DeepEqual(got, []string{"crest.exe"}) {
				t.Fatalf("files: %v", got)
			}
		})
	}
}

func TestUpgradeRequests(t *testing.T) {
	f := newUpgradeFixture(t, hostPlatform())
	f.assertUpgraded(f.upgrade("--version", "1.6.0"))
	want := []string{"/repos/xy-xxy/crest/releases/tags/v1.6.0", "/dl/sums", "/dl/binary", "/storage/binary"}
	if !reflect.DeepEqual(f.github.requests, want) {
		t.Fatalf("requests = %v, want %v", f.github.requests, want)
	}
	for i, h := range f.github.headers {
		if h.Get("User-Agent") != "crest/1.5.0" {
			t.Errorf("request %d: User-Agent = %q", i, h.Get("User-Agent"))
		}
	}
	if got := f.github.headers[0].Get("Accept"); got != "application/vnd.github+json" {
		t.Errorf("API Accept = %q", got)
	}
}

func TestUpgradeVersionPolicy(t *testing.T) {
	t.Run("same version is a no-op", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.current = stubVersion
		if err := f.upgrade(); err != nil {
			t.Fatal(err)
		}
		f.assertOutput("already up to date")
		f.assertContent("crest.exe", oldBinary)
		if f.github.downloadedBinary() {
			t.Fatal("downloaded the binary for nothing")
		}
	})
	t.Run("same version with force", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.current = stubVersion
		f.assertUpgraded(f.upgrade("--force"))
	})
	t.Run("downgrade is refused", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.current = "1.7.0"
		f.assertUntouched(f.upgrade("--version", "1.6.0"), "--force")
	})
	t.Run("downgrade with force", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.current = "1.7.0"
		f.assertUpgraded(f.upgrade("--version", "1.6.0", "--force"))
	})
	t.Run("development build", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.current = "dev"
		f.assertUpgraded(f.upgrade())
	})
	t.Run("unsupported platform", func(t *testing.T) {
		f := newUpgradeFixture(t, upgradePlatform{goos: "darwin", goarch: "arm64"})
		f.assertUntouched(f.upgrade(), "darwin/arm64")
	})
	t.Run("draft", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.github.draft = true
		f.assertUntouched(f.upgrade("--version", "1.6.0"), "draft")
	})
	t.Run("unknown release", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.assertUntouched(f.upgrade("--version", "9.9.9"), "v9.9.9 does not exist")
	})
}

func TestUpgradeRefusesUnverifiedDownload(t *testing.T) {
	flip := func(b []byte) []byte {
		b = append([]byte(nil), b...)
		b[len(b)/2] ^= 0xff
		return b
	}
	for _, tc := range []struct {
		name    string
		publish func(*fakeGitHub)
		want    string
		fetched bool // whether the binary may be requested at all
	}{
		{"no checksum file", func(g *fakeGitHub) { g.sums = "" }, "has no SHA256SUMS.txt", false},
		{"no checksum entry", func(g *fakeGitHub) { g.sums = strings.Repeat("0", 64) + "  other\n" }, "no entry for", false},
		{"huge checksum file", func(g *fakeGitHub) { g.sums = strings.Repeat("#\n", maxChecksumBytes) }, "exceeds", false},
		{"no binary for the platform", func(g *fakeGitHub) { g.assetName = "crest-plan9" }, "has no crest", false},
		{"listed size over the limit", func(g *fakeGitHub) { g.size = maxBinaryBytes + 1 }, "unexpected size", false},
		{"corrupted", func(g *fakeGitHub) { g.binary = flip(g.binary) }, "SHA-256 mismatch", true},
		{"truncated", func(g *fakeGitHub) { g.binary = g.binary[:len(g.binary)-1] }, "size differs", true},
		{"too long", func(g *fakeGitHub) { g.binary = append(g.binary[:len(g.binary):len(g.binary)], 0) }, "size differs", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpgradeFixture(t, hostPlatform())
			f.service.state = serviceState{Running: true}
			tc.publish(f.github)
			f.assertUntouched(f.upgrade(), tc.want)
			if got := f.github.downloadedBinary(); got != tc.fetched {
				t.Fatalf("binary requested = %v, want %v", got, tc.fetched)
			}
		})
	}
}

func TestUpgradeStaysOnHTTPS(t *testing.T) {
	var insecure bool
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { insecure = true }))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.RedirectHandler(plain.URL, http.StatusFound))
	defer secure.Close()
	client := secure.Client()
	client.CheckRedirect = newUpgradeClient().CheckRedirect
	u := &upgrader{apiBase: secure.URL, client: client}
	for _, target := range []string{secure.URL, plain.URL} {
		if _, err := u.readAll(context.Background(), target, "*/*", 10); err == nil {
			t.Errorf("GET %s succeeded", target)
		}
	}
	if insecure {
		t.Error("sent a plain HTTP request")
	}
}

func TestUpgradeNeedsWritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions do not restrict this user")
	}
	f := newUpgradeFixture(t, hostPlatform())
	if err := os.Chmod(f.dir, 0555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(f.dir, 0755)
	f.assertUntouched(f.upgrade(), "privileges")
	if len(f.github.requests) != 1 {
		t.Fatalf("downloaded before checking the directory: %v", f.github.requests)
	}
}

func TestUpgradePreflight(t *testing.T) {
	conf := func(t *testing.T, content string) string {
		p := filepath.Join(t.TempDir(), "配置 crest.yml")
		writeConf(t, p, content)
		return p
	}
	t.Run("binary does not run", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		garbage := []byte("not an executable")
		f.github = newFakeGitHub(t, f.platform, garbage)
		f.apiBase = f.github.url
		f.assertUntouched(f.upgrade(), "does not run on this system")
	})
	t.Run("binary is another version", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.github.tag = "v1.6.01"
		f.assertUntouched(f.upgrade(), "is not version 1.6.01")
	})
	t.Run("explicit configuration is rejected", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.assertUntouched(f.upgrade("-c", conf(t, "unsupported")), "stub rejects")
	})
	t.Run("explicit configuration is missing", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.assertUntouched(f.upgrade("-c", filepath.Join(f.dir, "none.yml")), "none.yml")
		if len(f.github.requests) != 0 {
			t.Fatal("went online before checking -c")
		}
	})
	t.Run("service configuration is rejected", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.service.state = serviceState{Running: true, Executable: f.exe, Config: conf(t, "unsupported")}
		good := conf(t, "fine")
		f.findConfig = func() (string, error) { return good, nil }
		f.assertUntouched(f.upgrade(), "stub rejects")
	})
	t.Run("explicit configuration wins", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.service.state = serviceState{Config: conf(t, "unsupported")}
		f.assertUpgraded(f.upgrade("-c", conf(t, "fine")))
	})
	t.Run("missing service configuration falls back to the default", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.service.state = serviceState{Config: filepath.Join(f.dir, "gone.yml")}
		bad := conf(t, "unsupported")
		f.findConfig = func() (string, error) { return bad, nil }
		f.assertUntouched(f.upgrade(), "stub rejects")
	})
	t.Run("no configuration at all", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		f.assertUpgraded(f.upgrade())
		f.assertOutput("skipped the configuration test")
	})
}

func TestUpgradeCanceledBeforeReplacing(t *testing.T) {
	f := newUpgradeFixture(t, hostPlatform())
	ctx, cancel := context.WithCancel(context.Background())
	f.findConfig = func() (string, error) { cancel(); return "", errors.New("none") }
	f.assertUntouched(f.run(ctx, upgradeOptions{}), "context canceled")
}

func TestUpgradeReplacement(t *testing.T) {
	t.Run("unix", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("renames over files in use")
		}
		f := newUpgradeFixture(t, hostPlatform())
		writeConf(t, f.exe+".bak", "older backup")
		f.assertUpgraded(f.upgrade())
	})
	t.Run("unix permissions", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("has no permission bits")
		}
		for _, tc := range []struct{ original, want os.FileMode }{
			{0755, 0755},
			{0750, 0750},
			{0700, 0700},
			{0640, 0740}, // the owner has to be able to run it
		} {
			f := newUpgradeFixture(t, hostPlatform())
			if err := os.Chmod(f.exe, tc.original); err != nil {
				t.Fatal(err)
			}
			f.assertUpgraded(f.upgrade())
			for file, want := range map[string]os.FileMode{f.exe: tc.want, f.exe + ".bak": tc.original} {
				st, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				if got := st.Mode().Perm(); got != want {
					t.Errorf("original mode %#o: %s has mode %#o, want %#o", tc.original, filepath.Base(file), got, want)
				}
			}
		}
	})
	t.Run("unix rename fails", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("covers the Unix strategy")
		}
		f := newUpgradeFixture(t, hostPlatform())
		f.rename = func(from, to string) error {
			if to == f.exe {
				return errors.New("disk error")
			}
			return os.Rename(from, to)
		}
		if err := f.upgrade(); err == nil || !strings.Contains(err.Error(), "disk error") {
			t.Fatal(err)
		}
		f.assertContent("crest.exe", oldBinary)
	})
	t.Run("windows", func(t *testing.T) {
		f := newUpgradeFixture(t, windowsPlatform)
		writeConf(t, f.exe+".bak", "older backup")
		f.assertUpgraded(f.upgrade())
	})
	t.Run("windows with the backup in use", func(t *testing.T) {
		f := newUpgradeFixture(t, windowsPlatform)
		f.lockWindowsExecutables()
		if err := f.upgrade(); err != nil {
			t.Fatal(err)
		}
		f.assertContent("crest.exe", string(stubBinary(t)))
		f.assertContent("crest.exe.bak", "still running")
		f.assertContent("crest.exe.bak.1.5.0-20261223010203", oldBinary)
		f.assertOutput("crest.exe.bak.1.5.0-20261223010203")
		if got := f.files(); !reflect.DeepEqual(got, []string{"crest.exe", "crest.exe.bak", "crest.exe.bak.1.5.0-20261223010203"}) {
			t.Errorf("unexpected files after upgrade: %v", got)
		}
	})
	t.Run("windows restores the binary", func(t *testing.T) {
		f := newUpgradeFixture(t, windowsPlatform)
		f.rename = func(from, to string) error {
			if to == f.exe && strings.Contains(from, upgradeTempPrefix) {
				return errors.New("sharing violation")
			}
			return os.Rename(from, to)
		}
		f.assertUntouched(f.upgrade(), "sharing violation")
	})
	t.Run("windows cleans up", func(t *testing.T) {
		f := newUpgradeFixture(t, windowsPlatform)
		old := time.Now().Add(-2 * upgradeTempMaxAge)
		for _, name := range []string{".crest-upgrade-1.tmp.exe", "crest.exe.bak.1.4.0-20260101000000"} {
			writeConf(t, filepath.Join(f.dir, name), "stale")
			if err := os.Chtimes(filepath.Join(f.dir, name), old, old); err != nil {
				t.Fatal(err)
			}
		}
		keep := []string{".crest-upgrade-2.tmp.exe", "crest.exe.bak.mine", "crest.yml.bak.20260101-000000.000", "other.exe.bak"}
		for _, name := range keep {
			writeConf(t, filepath.Join(f.dir, name), "keep")
		}
		if err := f.upgrade(); err != nil {
			t.Fatal(err)
		}
		want := append([]string{"crest.exe", "crest.exe.bak"}, keep...)
		sort.Strings(want)
		if got := f.files(); !reflect.DeepEqual(got, want) {
			t.Fatalf("files = %v, want %v", got, want)
		}
	})
}

// An in-use executable can move, but cannot be overwritten or deleted.
// Apply the same rule to the new executable after a failed service restart.
func (f *upgradeFixture) lockWindowsExecutables() {
	f.now = func() time.Time { return time.Date(2026, 12, 23, 1, 2, 3, 0, time.Local) }
	writeConf(f.t, f.exe+".bak", "still running")
	locked := func(p string) bool {
		if p != f.exe && p != f.exe+".bak" {
			return false
		}
		_, err := os.Stat(p)
		return !os.IsNotExist(err)
	}
	f.rename = func(from, to string) error {
		if locked(to) {
			return os.ErrPermission
		}
		return renameExecutable(from, to)
	}
	f.remove = func(p string) error {
		if locked(p) {
			return os.ErrPermission
		}
		return removeExecutable(p)
	}
}

func TestUpgradeWindowsLockedRollback(t *testing.T) {
	f := newUpgradeFixture(t, windowsPlatform)
	f.lockWindowsExecutables()
	f.service.state = serviceState{Running: true, Executable: f.exe}
	f.service.restartErr = errors.New("startup failed")
	f.service.onStart = func() { f.assertContent("crest.exe", oldBinary) }
	err := f.upgrade()
	if !errors.Is(err, f.service.restartErr) || !strings.Contains(err.Error(), "restored and the service is running") {
		t.Fatalf("expected restart failure with successful rollback, got %v", err)
	}
	f.assertContent("crest.exe", oldBinary)
	f.assertContent("crest.exe.bak", "still running")
	f.assertOutput("crest.exe.bak.1.5.0-20261223010203")
	if got := f.files(); !reflect.DeepEqual(got, []string{"crest.exe", "crest.exe.bak"}) {
		t.Errorf("unexpected files after rollback: %v", got)
	}
	if got := f.service.calls; !reflect.DeepEqual(got, []string{"restart", "stop", "start"}) {
		t.Errorf("service calls = %v", got)
	}
}

func TestUpgradeService(t *testing.T) {
	strategies := map[string]upgradePlatform{"windows": windowsPlatform}
	if runtime.GOOS != "windows" {
		strategies["unix"] = hostPlatform()
	}
	for name, platform := range strategies {
		platform := platform
		run := func(sub string, fn func(*testing.T, *upgradeFixture)) {
			t.Run(name+"/"+sub, func(t *testing.T) {
				f := newUpgradeFixture(t, platform)
				f.service.state = serviceState{Running: true, Executable: f.exe}
				fn(t, f)
			})
		}
		calls := func(t *testing.T, f *upgradeFixture, want ...string) {
			t.Helper()
			if !reflect.DeepEqual(f.service.calls, want) {
				t.Fatalf("service calls = %v, want %v\n%s", f.service.calls, want, f.output.String())
			}
		}
		run("restarts", func(t *testing.T, f *upgradeFixture) {
			f.assertUpgraded(f.upgrade())
			calls(t, f, "restart")
			f.assertOutput("Service crest restarted with v1.6.0")
		})
		run("no restart", func(t *testing.T, f *upgradeFixture) {
			f.assertUpgraded(f.upgrade("--no-restart"))
			calls(t, f)
			f.assertOutput("crest restart")
		})
		run("stopped", func(t *testing.T, f *upgradeFixture) {
			f.service.state.Running = false
			f.assertUpgraded(f.upgrade())
			calls(t, f)
		})
		run("state unknown", func(t *testing.T, f *upgradeFixture) {
			f.service.state = serviceState{}
			f.service.inspectErr = errors.New("access denied")
			f.assertUpgraded(f.upgrade())
			calls(t, f)
			f.assertOutput("access denied")
		})
		run("another executable", func(t *testing.T, f *upgradeFixture) {
			other := filepath.Join(t.TempDir(), "crest")
			writeConf(t, other, "other")
			bad := filepath.Join(t.TempDir(), "crest.yml")
			writeConf(t, bad, "unsupported")
			f.service.state = serviceState{Running: true, Executable: other, Config: bad}
			f.assertUpgraded(f.upgrade())
			calls(t, f)
			f.assertOutput("was not restarted")
		})
		run("separate hard link", func(t *testing.T, f *upgradeFixture) {
			link := filepath.Join(t.TempDir(), "crest.exe")
			if err := os.Link(f.exe, link); err != nil {
				t.Skip(err)
			}
			bad := filepath.Join(t.TempDir(), "crest.yml")
			writeConf(t, bad, "unsupported")
			f.service.state = serviceState{Running: true, Executable: link, Config: bad}
			f.assertUpgraded(f.upgrade())
			calls(t, f)
			f.assertOutput("another executable (" + link + "), which was not upgraded")
			if b, err := os.ReadFile(link); err != nil || string(b) != oldBinary {
				t.Fatalf("hard link changed: %d bytes, %v", len(b), err)
			}
		})
		run("registered path moves away while replacing", func(t *testing.T, f *upgradeFixture) {
			dir := t.TempDir()
			other, link := filepath.Join(dir, "other"), filepath.Join(dir, "crest")
			writeConf(t, other, "other")
			if err := os.Symlink(f.exe, link); err != nil {
				t.Skip(err)
			}
			f.service.state.Executable = link
			f.rename = func(from, to string) error {
				if to == f.exe {
					if err := os.Remove(link); err != nil {
						return err
					}
					if err := os.Symlink(other, link); err != nil {
						return err
					}
				}
				return renameExecutable(from, to)
			}
			f.assertUpgraded(f.upgrade())
			calls(t, f)
			f.assertOutput("which was not upgraded")
		})
		run("rolls back", func(t *testing.T, f *upgradeFixture) {
			f.service.restartErr = errors.New("exit status 1")
			f.service.onStart = func() { f.assertContent("crest.exe", oldBinary) }
			err := f.upgrade()
			if err == nil || !strings.Contains(err.Error(), "v1.5.0 was restored and the service is running: exit status 1") {
				t.Fatalf("error = %v", err)
			}
			calls(t, f, "restart", "stop", "start")
			f.assertContent("crest.exe", oldBinary)
			if got := f.files(); !reflect.DeepEqual(got, []string{"crest.exe"}) {
				t.Fatalf("files after rollback: %v", got)
			}
		})
		run("old version does not start either", func(t *testing.T, f *upgradeFixture) {
			f.service.restartErr = errors.New("exit status 1")
			f.service.startE = errors.New("port in use")
			err := f.upgrade()
			if err == nil || !strings.Contains(err.Error(), "does not start: port in use") {
				t.Fatalf("error = %v", err)
			}
			f.assertContent("crest.exe", oldBinary)
		})
		run("rollback fails", func(t *testing.T, f *upgradeFixture) {
			f.service.restartErr = errors.New("exit status 1")
			f.rename = func(from, to string) error {
				if from == f.exe+".bak" {
					return errors.New("disk error")
				}
				return os.Rename(from, to)
			}
			err := f.upgrade()
			if err == nil || !strings.Contains(err.Error(), "disk error") || !strings.Contains(err.Error(), f.exe+".bak") {
				t.Fatalf("error = %v", err)
			}
			calls(t, f, "restart", "stop")
			f.assertContent("crest.exe", string(stubBinary(t)))
			f.assertContent("crest.exe.bak", oldBinary)
		})
	}
	t.Run("running process outside the service", func(t *testing.T) {
		f := newUpgradeFixture(t, hostPlatform())
		conf := filepath.Join(t.TempDir(), "crest.yml")
		writeConf(t, conf, "fine")
		writeConf(t, conf+".ctl", "127.0.0.1:1 token")
		f.assertUpgraded(f.upgrade("-c", conf))
		f.assertOutput("crest -s stop -c")
	})
}

func TestSameExecutable(t *testing.T) {
	// A link that this system or user cannot create skips only its own case;
	// Windows requires a privilege for symlinks.
	link := func(t *testing.T, create func(string, string) error, target, p string) string {
		t.Helper()
		if err := create(target, p); err != nil {
			t.Skip(err)
		}
		return p
	}
	// registered prepares the path; exe is dir/crest.exe, other a second directory.
	cases := []struct {
		name       string
		registered func(t *testing.T, dir, other, exe string) string
		want       bool
	}{
		{"same path", func(_ *testing.T, _, _, exe string) string { return exe }, true},
		{"unclean path", func(_ *testing.T, dir, _, _ string) string { return dir + "/../bin/./crest.exe" }, true},
		{"symlink", func(t *testing.T, _, other, exe string) string {
			return link(t, os.Symlink, exe, filepath.Join(other, "symlink.exe"))
		}, true},
		{"symlinked directory", func(t *testing.T, dir, other, _ string) string {
			return filepath.Join(link(t, os.Symlink, dir, filepath.Join(other, "current")), "crest.exe")
		}, true},
		{"hard link elsewhere", func(t *testing.T, _, other, exe string) string {
			return link(t, os.Link, exe, filepath.Join(other, "crest.exe"))
		}, false},
		{"hard link beside it", func(t *testing.T, dir, _, exe string) string {
			return link(t, os.Link, exe, filepath.Join(dir, "crest2.exe"))
		}, false},
		{"symlink to a hard link", func(t *testing.T, _, other, exe string) string {
			hard := link(t, os.Link, exe, filepath.Join(other, "crest.exe"))
			return link(t, os.Symlink, hard, filepath.Join(other, "indirect.exe"))
		}, false},
		{"copy", func(t *testing.T, _, other, _ string) string {
			p := filepath.Join(other, "copy.exe")
			writeConf(t, p, oldBinary)
			return p
		}, false},
		{"missing", func(_ *testing.T, dir, _, _ string) string { return filepath.Join(dir, "none.exe") }, false},
		{"other case", func(t *testing.T, _, _, exe string) string {
			if runtime.GOOS != "windows" {
				t.Skip("only Windows paths ignore case")
			}
			return strings.ToUpper(exe)
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir, other := filepath.Join(root, "bin"), filepath.Join(root, "other")
			for _, d := range []string{dir, other} {
				if err := os.Mkdir(d, 0755); err != nil {
					t.Fatal(err)
				}
			}
			exe := filepath.Join(dir, "crest.exe")
			writeConf(t, exe, oldBinary)
			registered := tc.registered(t, dir, other, exe)
			if got := sameExecutable(registered, exe); got != tc.want {
				t.Errorf("sameExecutable(%q, %q) = %v", registered, exe, got)
			}
		})
	}
}

// processServiceManager is a service manager made of real child processes, so
// the executable is in use exactly as it is under systemd or the Windows SCM.
type processServiceManager struct {
	upgradeServiceManager
	exe      string
	cmd      *exec.Cmd
	stdin    io.Closer
	serving  string // first output line of the running process
	restarts int
}

func (m *processServiceManager) Inspect() (serviceState, error) {
	return serviceState{Running: m.cmd != nil, Executable: m.exe}, nil
}
func (m *processServiceManager) Start() error {
	cmd := exec.Command(m.exe, "-test.run=^TestUpgradeHelperProcess$")
	cmd.Env = append(os.Environ(), upgradeHelperEnv+"=serve")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	line, readErr := bufio.NewReader(stdout).ReadString('\n')
	if readErr != nil {
		stdin.Close()
		return fmt.Errorf("service stopped during startup: %v", cmd.Wait())
	}
	m.cmd, m.stdin, m.serving = cmd, stdin, strings.TrimSpace(line)
	return nil
}
func (m *processServiceManager) Stop() error {
	if m.cmd == nil {
		return nil
	}
	m.stdin.Close()
	err := m.cmd.Wait()
	m.cmd, m.serving = nil, ""
	return err
}
func (m *processServiceManager) Restart() error {
	m.restarts++
	if err := m.Stop(); err != nil {
		return err
	}
	return m.Start()
}

// TestUpgradeHelperProcess is not a test of its own, see upgradeHelperEnv.
func TestUpgradeHelperProcess(t *testing.T) {
	switch os.Getenv(upgradeHelperEnv) {
	case "":
		t.Skip("helper process for TestUpgradeRunningExecutable")
	case "serve":
		fmt.Println("serving 1.5.0")
		io.Copy(io.Discard, os.Stdin)
	case "upgrade":
		service := &processServiceManager{exe: os.Getenv("CREST_TEST_UPGRADE_SERVICE_EXE")}
		if err := service.Start(); err != nil {
			t.Fatal(err)
		}
		defer service.Stop()
		u := newUpgrader(os.Stdout)
		u.current, u.platform = "1.5.0", hostPlatform()
		u.apiBase, u.manager = os.Getenv("CREST_TEST_UPGRADE_API"), service
		opts, err := parseUpgradeArgs([]string{"-c", os.Getenv("CREST_TEST_UPGRADE_CONF")}, os.Stdout)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("RESULT error: %v\n", u.run(context.Background(), opts))
		fmt.Printf("RESULT service: %s\n", service.serving)
		fmt.Printf("RESULT restarts: %d\n", service.restarts)
	}
}

// TestUpgradeRunningExecutable upgrades an executable while it is running
// twice: as the process doing the upgrade and as the service.
func TestUpgradeRunningExecutable(t *testing.T) {
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	type scenario struct {
		name       string
		link       string
		serveFails bool
		want       []string
	}
	success := []string{"RESULT error: <nil>", "RESULT service: serving 1.6.0", "RESULT restarts: 1"}
	cases := []scenario{
		{"new version serves", "", false, success},
		{"new version does not start", "", true, []string{"RESULT error: service restart failed; v1.5.0 was restored", "RESULT service: serving 1.5.0"}},
	}
	if runtime.GOOS != "windows" {
		cases = append(cases,
			scenario{"upgrade via symlink", "command", false, success},
			scenario{"service via symlink", "service", false, success},
			// A hard link shares the original inode but will not follow a
			// replacement. Restarting it would interrupt the old service.
			scenario{"service via separate hard link", "hard", false, []string{"RESULT error: <nil>", "RESULT restarts: 0", "RESULT service: serving 1.5.0"}},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			release := buildStub(t, tc.serveFails)
			github := newFakeGitHub(t, hostPlatform(), release)
			dir := t.TempDir()
			exe := filepath.Join(dir, "crest.exe")
			if err := os.WriteFile(exe, self, 0755); err != nil {
				t.Fatal(err)
			}
			command, service := exe, exe
			link := filepath.Join(t.TempDir(), "crest")
			switch tc.link {
			case "service", "command":
				if err := os.Symlink(exe, link); err != nil {
					t.Fatal(err)
				}
				if tc.link == "command" {
					command = link
				} else {
					service = link
				}
			case "hard":
				if err := os.Link(exe, link); err != nil {
					t.Fatal(err)
				}
				service = link
			}
			conf := filepath.Join(t.TempDir(), "crest.yml")
			writeConf(t, conf, "fine")
			cmd := exec.Command(command, "-test.run=^TestUpgradeHelperProcess$", "-test.v")
			cmd.Env = append(os.Environ(), upgradeHelperEnv+"=upgrade", "CREST_TEST_UPGRADE_API="+github.url,
				"CREST_TEST_UPGRADE_CONF="+conf, "CREST_TEST_UPGRADE_SERVICE_EXE="+service)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(string(out), want) {
					t.Errorf("output lacks %q", want)
				}
			}
			installed, err := os.ReadFile(exe)
			if err != nil {
				t.Fatal(err)
			}
			wantInstalled := release
			if tc.serveFails {
				wantInstalled = self
			}
			if !bytes.Equal(installed, wantInstalled) {
				t.Errorf("wrong binary installed (%d bytes)", len(installed))
			}
			if tc.link == "command" || tc.link == "service" {
				if target, err := os.Readlink(link); err != nil || target != exe {
					t.Errorf("symlink target = %q, %v, want %q", target, err, exe)
				}
				if entries, err := os.ReadDir(filepath.Dir(link)); err != nil || len(entries) != 1 {
					t.Errorf("unexpected files beside symlink: %v, %v", entries, err)
				}
			}
			if !tc.serveFails {
				if backup, err := os.ReadFile(exe + ".bak"); err != nil || !bytes.Equal(backup, self) {
					t.Errorf("backup is not the previous binary: %v", err)
				}
			}
			if t.Failed() {
				t.Logf("output:\n%s", out)
			}
		})
	}
}
