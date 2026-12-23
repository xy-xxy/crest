package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	upgradeAPIBase    = "https://api.github.com"
	upgradeRepo       = "xy-xxy/crest"
	checksumAssetName = "SHA256SUMS.txt"

	maxReleaseJSONBytes = 2 << 20
	maxChecksumBytes    = 256 << 10
	maxBinaryBytes      = 64 << 20

	upgradeAPITimeout      = 15 * time.Second
	upgradeDownloadTimeout = 5 * time.Minute
	// A first run can be slow while antivirus software scans the new file.
	preflightTimeout = time.Minute

	// Every temporary file of an upgrade starts with this prefix, so a later
	// run can recognize what an interrupted one left behind.
	upgradeTempPrefix  = ".crest-upgrade-"
	upgradeTempMaxAge  = time.Hour
	upgradeBackupStamp = "20060102150405"
)

type upgradeOptions struct {
	check     bool
	version   string // release tag; empty means the latest release
	force     bool
	noRestart bool
	config    string
}

// upgradePlatform is everything that decides which release binary fits.
type upgradePlatform struct {
	goos, goarch string
	goVersion    string // toolchain that built the running binary
	windowsMajor uint32 // Windows kernel major version, 0 elsewhere
}

// upgrader carries one "crest upgrade" run. Its environment is held in fields
// so tests can point it at a local server, another executable and a fake
// service manager.
type upgrader struct {
	out        io.Writer
	current    string
	platform   upgradePlatform
	apiBase    string
	client     *http.Client
	exe        string // binary to replace; empty means the running one
	manager    serviceManager
	findConfig func() (string, error)
	rename     func(oldPath, newPath string) error
	remove     func(string) error
	now        func() time.Time
}

type githubRelease struct {
	TagName string         `json:"tag_name"`
	Draft   bool           `json:"draft"`
	Assets  []releaseAsset `json:"assets"`
}

type releaseAsset struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	URL  string `json:"browser_download_url"`
}

func (r *githubRelease) asset(name string) (releaseAsset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return releaseAsset{}, false
}

func runUpgradeCommand(args []string, out io.Writer) error {
	opts, err := parseUpgradeArgs(args, out)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	// Once files are being replaced, neither a closed output pipe nor a
	// dropped terminal may end the process halfway. Interrupts cancel the
	// context instead, which is honored up to the replacement.
	ignoreSIGPIPE()
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) { // leave nohup in effect
		signals = append(signals, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()
	return newUpgrader(out).run(ctx, opts)
}

func newUpgrader(out io.Writer) *upgrader {
	return &upgrader{
		out:     out,
		current: version,
		platform: upgradePlatform{
			goos: runtime.GOOS, goarch: runtime.GOARCH,
			goVersion: runtime.Version(), windowsMajor: windowsMajorVersion(),
		},
		apiBase: upgradeAPIBase,
		client:  newUpgradeClient(),
		manager: newServiceManager(),
		findConfig: func() (string, error) {
			p, _, err := resolveConfigPath("")
			return p, err
		},
		rename: renameExecutable,
		remove: removeExecutable,
		now:    time.Now,
	}
}

func parseUpgradeArgs(args []string, out io.Writer) (upgradeOptions, error) {
	var opts upgradeOptions
	flags := flag.NewFlagSet("crest upgrade", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.BoolVar(&opts.check, "check", false, "only compare the current version with the release; download and change nothing")
	flags.StringVar(&opts.version, "version", "", "release to install, such as v1.5.0 or 1.5.0 (default: the latest release)")
	flags.BoolVar(&opts.force, "force", false, "reinstall the same version or install an older one")
	flags.BoolVar(&opts.noRestart, "no-restart", false, "replace the binary without restarting the running system service")
	flags.StringVar(&opts.config, "c", "", "configuration file the new binary must accept (-t) before it is installed\n(default: the system service's file, then crest.yml/crest.yaml/crest.conf)")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	if flags.NArg() != 0 {
		return opts, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	// An empty value is most likely an unset shell variable. Falling back to
	// the defaults would install or validate something the user did not name.
	var empty error
	flags.Visit(func(f *flag.Flag) {
		if (f.Name == "version" || f.Name == "c") && f.Value.String() == "" {
			empty = fmt.Errorf("-%s requires a value", f.Name)
		}
	})
	if empty != nil {
		return opts, empty
	}
	if opts.version != "" {
		if _, ok := parseReleaseVersion(opts.version); !ok {
			return opts, fmt.Errorf("invalid version %q (expected a release such as v1.5.0)", opts.version)
		}
		opts.version = "v" + strings.TrimPrefix(opts.version, "v")
	}
	return opts, nil
}

// releaseAssetName picks the published binary for a platform. Windows amd64
// has two: a binary built by a current Go does not start before Windows 10, so
// a crest built with Go 1.20 stays on the Win7 build, and so does any older
// (or unidentified) Windows.
func releaseAssetName(p upgradePlatform) (string, bool) {
	switch p.goos + "/" + p.goarch {
	case "linux/amd64":
		return "crest-linux-amd64", true
	case "linux/arm64":
		return "crest-linux-arm64", true
	case "windows/386":
		return "crest-win7-386.exe", true
	case "windows/amd64":
		if strings.HasPrefix(p.goVersion, "go1.20") || p.windowsMajor < 10 {
			return "crest-win7-amd64.exe", true
		}
		return "crest.exe", true
	}
	return "", false
}

type releaseVersion struct {
	major, minor, patch int
	pre                 string
}

var releaseVersionPattern = regexp.MustCompile(`^v?(\d{1,6})\.(\d{1,6})\.(\d{1,6})(?:-([0-9A-Za-z.-]+))?$`)

func parseReleaseVersion(s string) (releaseVersion, bool) {
	m := releaseVersionPattern.FindStringSubmatch(s)
	if m == nil {
		return releaseVersion{}, false
	}
	v := releaseVersion{pre: m[4]}
	v.major, _ = strconv.Atoi(m[1])
	v.minor, _ = strconv.Atoi(m[2])
	v.patch, _ = strconv.Atoi(m[3])
	return v, true
}

// compare orders versions as semver does: numerically, with a pre-release
// before its release.
func (v releaseVersion) compare(o releaseVersion) int {
	for _, d := range []int{v.major - o.major, v.minor - o.minor, v.patch - o.patch} {
		if d != 0 {
			return d
		}
	}
	switch {
	case v.pre == o.pre:
		return 0
	case v.pre == "":
		return 1
	case o.pre == "":
		return -1
	}
	a, b := strings.Split(v.pre, "."), strings.Split(o.pre, ".")
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] == b[i] {
			continue
		}
		x, errX := strconv.Atoi(a[i])
		y, errY := strconv.Atoi(b[i])
		switch {
		case errX == nil && errY == nil && x != y:
			return x - y
		case errX == nil && errY != nil:
			return -1
		case errX != nil && errY == nil:
			return 1
		}
		return strings.Compare(a[i], b[i])
	}
	return len(a) - len(b)
}

// compareToTarget is negative when target is an upgrade of current. A
// development build has no place in the release order; any release upgrades it.
func compareToTarget(current string, target releaseVersion) int {
	v, ok := parseReleaseVersion(current)
	if !ok {
		return -1
	}
	return v.compare(target)
}

func displayVersion(v string) string {
	if _, ok := parseReleaseVersion(v); !ok {
		return v + " (development build)"
	}
	return "v" + strings.TrimPrefix(v, "v")
}

func (u *upgrader) run(ctx context.Context, opts upgradeOptions) error {
	if opts.config != "" && !opts.check {
		if _, err := os.Stat(opts.config); err != nil {
			return fmt.Errorf("configuration file: %w", err)
		}
	}
	rel, err := u.fetchRelease(ctx, opts.version)
	if err != nil {
		return err
	}
	target, ok := parseReleaseVersion(rel.TagName)
	if !ok {
		return fmt.Errorf("release tag %q is not a version number", rel.TagName)
	}
	order := compareToTarget(u.current, target)
	assetName, supported := releaseAssetName(u.platform)
	if opts.check {
		u.reportCheck(rel.TagName, opts.version == "", order, supported)
		return nil
	}

	from := displayVersion(u.current)
	if !opts.force {
		if order == 0 {
			fmt.Fprintf(u.out, "crest %s is already up to date.\n", from)
			return nil
		}
		if order > 0 {
			return fmt.Errorf("the current version %s is newer than %s; use --force to downgrade", from, rel.TagName)
		}
	}
	if !supported {
		return fmt.Errorf("no prebuilt binary is published for %s/%s, so crest cannot upgrade itself here; build %s from source instead",
			u.platform.goos, u.platform.goarch, rel.TagName)
	}
	binary, ok := rel.asset(assetName)
	if !ok {
		return fmt.Errorf("release %s has no %s", rel.TagName, assetName)
	}
	if binary.Size <= 0 || binary.Size > maxBinaryBytes {
		return fmt.Errorf("release %s: unexpected size of %s: %d bytes", rel.TagName, assetName, binary.Size)
	}
	sums, ok := rel.asset(checksumAssetName)
	if !ok {
		return fmt.Errorf("release %s has no %s; refusing to install an unverified binary", rel.TagName, checksumAssetName)
	}

	if u.exe == "" {
		if u.exe, err = currentExecutable(); err != nil {
			return fmt.Errorf("locate the running executable: %w", err)
		}
	}
	original, err := os.Stat(u.exe)
	if err != nil {
		return err
	}
	service, err := u.manager.Inspect()
	if err != nil {
		fmt.Fprintf(u.out, "Warning: cannot read the state of the crest service: %v\n", err)
	}
	// Restarting a service that runs some other file would interrupt it for
	// nothing, and its configuration says nothing about this binary.
	foreign := service.Executable != "" && !sameExecutable(service.Executable, u.exe)
	if foreign {
		service.Config = ""
	}
	conf, err := u.preflightConfig(opts.config, service.Config)
	if err != nil {
		return err
	}

	// Creating the file first reports missing privileges before the download.
	tmp, err := u.createTemp()
	if err != nil {
		return fmt.Errorf("cannot write to the installation directory (root or Administrator privileges may be required): %w", err)
	}
	tmpPath := tmp.Name()
	defer removeExecutable(tmpPath) // gone already once installed
	err = u.download(ctx, tmp, binary, sums)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// Keep the original permissions: an administrator may have closed the binary
	// to other users. Only the owner's access is needed to run and copy it.
	if err = os.Chmod(tmpPath, original.Mode().Perm()|0500); err != nil {
		return err
	}
	if err = u.preflight(ctx, tmpPath, strings.TrimPrefix(rel.TagName, "v"), conf); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}

	// From here on the context is ignored: finish or roll back.
	backup, err := u.replace(tmpPath, original)
	if err != nil {
		return err
	}
	fmt.Fprintf(u.out, "Replaced %s: %s -> %s\nBackup: %s\n", u.exe, from, rel.TagName, backup)

	// Only now is it certain what the registered path leads to. Restarting the
	// service from any other file would pass off its version as the new one.
	if service.Executable != "" && !sameFile(service.Executable, u.exe) {
		foreign = true
	}
	switch {
	case service.Running && foreign:
		fmt.Fprintf(u.out, "The running crest service uses another executable (%s), which was not upgraded; the service was not restarted.\n", service.Executable)
	case service.Running && opts.noRestart:
		fmt.Fprintln(u.out, "The crest service still runs the previous version; run 'crest restart' to switch.")
	case service.Running:
		if err = u.restartOrRollBack(backup, from); err != nil {
			return err
		}
		fmt.Fprintf(u.out, "Service crest restarted with %s.\n", rel.TagName)
	}
	if conf != "" && (!service.Running || foreign) {
		if _, err := os.Stat(conf + ".ctl"); err == nil {
			fmt.Fprintf(u.out, "A crest process appears to be running with %s. To switch it to the new version, stop it with\n'crest -s stop -c \"%s\"' and start it again.\n", conf, conf)
		}
	}
	u.cleanUp(backup)
	fmt.Fprintln(u.out, "Upgrade complete.")
	return nil
}

func (u *upgrader) reportCheck(tag string, latest bool, order int, supported bool) {
	label := "Target version:"
	if latest {
		label = "Latest version:"
	}
	fmt.Fprintf(u.out, "Current version: %s\n%s %s\n", displayVersion(u.current), label, tag)
	switch {
	case order == 0:
		fmt.Fprintln(u.out, "crest is already up to date.")
	case order > 0:
		fmt.Fprintln(u.out, "The current version is newer; installing this release would be a downgrade and needs --force.")
	case latest:
		fmt.Fprintln(u.out, "An update is available; run 'crest upgrade' to install it.")
	default:
		fmt.Fprintf(u.out, "An update is available; run 'crest upgrade --version %s' to install it.\n", tag)
	}
	if !supported {
		fmt.Fprintf(u.out, "Note: no prebuilt binary is published for %s/%s; build from source to upgrade.\n", u.platform.goos, u.platform.goarch)
	}
}

func newUpgradeClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			ForceAttemptHTTP2:     true,
		},
		CheckRedirect: checkUpgradeRedirect,
	}
}

// checkUpgradeRedirect keeps downloads on HTTPS. The checksums come from the
// same release as the binary, so they only prove anything over TLS.
func checkUpgradeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing a redirect from HTTPS to %s", req.URL.Scheme)
	}
	return nil
}

// get returns a 200 response whose body the caller must close. Other statuses
// are errors.
func (u *upgrader) get(ctx context.Context, rawURL, accept string) (*http.Response, error) {
	if strings.HasPrefix(u.apiBase, "https://") && !strings.HasPrefix(rawURL, "https://") {
		return nil, fmt.Errorf("refusing to download over an insecure URL: %s", rawURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "crest/"+u.current)
	req.Header.Set("Accept", accept)
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	resp.Body.Close()
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		return nil, fmt.Errorf("GET %s: %s (GitHub API rate limit reached; try again later)", rawURL, resp.Status)
	}
	return nil, &httpStatusError{url: rawURL, code: resp.StatusCode, status: resp.Status}
}

type httpStatusError struct {
	url    string
	code   int
	status string
}

func (e *httpStatusError) Error() string { return "GET " + e.url + ": " + e.status }

// readAll reads a small document, refusing one larger than limit.
func (u *upgrader) readAll(ctx context.Context, rawURL, accept string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, upgradeAPITimeout)
	defer cancel()
	resp, err := u.get(ctx, rawURL, accept)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", rawURL, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("GET %s: response exceeds %d bytes", rawURL, limit)
	}
	return data, nil
}

func (u *upgrader) fetchRelease(ctx context.Context, tag string) (*githubRelease, error) {
	endpoint := u.apiBase + "/repos/" + upgradeRepo + "/releases/latest"
	if tag != "" {
		endpoint = u.apiBase + "/repos/" + upgradeRepo + "/releases/tags/" + url.PathEscape(tag)
	}
	data, err := u.readAll(ctx, endpoint, "application/vnd.github+json", maxReleaseJSONBytes)
	var status *httpStatusError
	if errors.As(err, &status) && status.code == http.StatusNotFound {
		if tag == "" {
			return nil, errors.New("no release has been published")
		}
		return nil, fmt.Errorf("release %s does not exist", tag)
	}
	if err != nil {
		return nil, fmt.Errorf("query release: %w", err)
	}
	var rel githubRelease
	if err = json.Unmarshal(data, &rel); err != nil {
		return nil, fmt.Errorf("query release: invalid response: %w", err)
	}
	if rel.Draft {
		return nil, fmt.Errorf("release %s is still a draft", rel.TagName)
	}
	if tag != "" && rel.TagName != tag {
		return nil, fmt.Errorf("query release: asked for %s, got %q", tag, rel.TagName)
	}
	return &rel, nil
}

// parseChecksum finds a file's digest in sha256sum output. A line is the
// digest, a space, the mode (a space for text, an asterisk for binary) and the
// file name, in which every further byte counts, spaces and asterisks included.
func parseChecksum(data []byte, name string) (string, error) {
	found := ""
	for _, line := range strings.Split(string(data), "\n") {
		sum, file, ok := strings.Cut(strings.TrimSuffix(line, "\r"), " ")
		if !ok || file != " "+name && file != "*"+name {
			continue
		}
		sum = strings.ToLower(sum)
		if raw, err := hex.DecodeString(sum); err != nil || len(raw) != sha256.Size {
			return "", fmt.Errorf("%s: malformed digest for %s", checksumAssetName, name)
		}
		if found != "" && found != sum {
			return "", fmt.Errorf("%s: conflicting digests for %s", checksumAssetName, name)
		}
		found = sum
	}
	if found == "" {
		return "", fmt.Errorf("%s has no entry for %s; refusing to install an unverified binary", checksumAssetName, name)
	}
	return found, nil
}

// download writes the binary to f and returns nil only if its size and
// SHA-256 are the published ones.
func (u *upgrader) download(ctx context.Context, f *os.File, binary, sums releaseAsset) error {
	if sums.Size > maxChecksumBytes {
		return fmt.Errorf("download %s: the listed size of %d bytes exceeds %d bytes", checksumAssetName, sums.Size, maxChecksumBytes)
	}
	data, err := u.readAll(ctx, sums.URL, "application/octet-stream", maxChecksumBytes)
	if err != nil {
		return fmt.Errorf("download %s: %w", checksumAssetName, err)
	}
	// A shortened list could lack the very entry that contradicts another one.
	if sums.Size > 0 && int64(len(data)) != sums.Size {
		return fmt.Errorf("download %s: got %d bytes, but the release lists %d", checksumAssetName, len(data), sums.Size)
	}
	want, err := parseChecksum(data, binary.Name)
	if err != nil {
		return err
	}
	fmt.Fprintf(u.out, "Downloading %s (%.1f MB)...\n", binary.Name, float64(binary.Size)/(1<<20))
	ctx, cancel := context.WithTimeout(ctx, upgradeDownloadTimeout)
	defer cancel()
	resp, err := u.get(ctx, binary.URL, "application/octet-stream")
	if err != nil {
		return fmt.Errorf("download %s: %w", binary.Name, err)
	}
	defer resp.Body.Close()
	h := sha256.New()
	// One byte more than expected is enough to notice an oversized body.
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, binary.Size+1))
	if err != nil {
		return fmt.Errorf("download %s: %w", binary.Name, err)
	}
	if n != binary.Size {
		return fmt.Errorf("download %s: the size differs from the %d bytes the release lists", binary.Name, binary.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("download %s: SHA-256 mismatch: expected %s, got %s", binary.Name, want, got)
	}
	return f.Sync()
}

// createTemp creates a file next to the executable, so that it can be renamed
// into place. Windows only runs files with an executable extension.
func (u *upgrader) createTemp() (*os.File, error) {
	pattern := upgradeTempPrefix + "*.tmp"
	if u.platform.goos == "windows" {
		pattern += ".exe"
	}
	return os.CreateTemp(filepath.Dir(u.exe), pattern)
}

// preflightConfig chooses the configuration the new binary has to accept, or
// "" if this machine has none yet.
func (u *upgrader) preflightConfig(explicit, service string) (string, error) {
	if explicit != "" {
		return filepath.Abs(explicit)
	}
	if service != "" {
		_, err := os.Stat(service)
		if err == nil {
			return service, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("configuration file of the crest service: %w", err)
		}
	}
	found, err := u.findConfig()
	if err != nil {
		return "", nil
	}
	return filepath.Abs(found)
}

// preflight runs the downloaded binary before it replaces anything: -v shows
// that it starts on this system and is the wanted version, -t that it accepts
// the configuration in use.
func (u *upgrader) preflight(ctx context.Context, exe, wantVersion, conf string) error {
	run := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
		defer cancel()
		b, err := exec.CommandContext(ctx, exe, args...).CombinedOutput()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return string(bytes.TrimSpace(b)), err
	}
	output, err := run("-v")
	if err != nil {
		return fmt.Errorf("the downloaded binary does not run on this system: %w\n%s", err, output)
	}
	reported := false
	for _, field := range strings.Fields(output) {
		reported = reported || field == "crest/"+wantVersion
	}
	if !reported {
		return fmt.Errorf("the downloaded binary is not version %s; it reports %q", wantVersion, output)
	}
	if conf == "" {
		fmt.Fprintln(u.out, "No configuration file found; skipped the configuration test.")
		return nil
	}
	if output, err = run("-t", "-c", conf); err != nil {
		return fmt.Errorf("the new version rejects %s (use -c to test another file): %w\n%s", conf, err, output)
	}
	fmt.Fprintf(u.out, "The new version accepts %s.\n", conf)
	return nil
}

// replace installs tmp as the executable and returns where the previous binary
// was kept. On error the executable is the previous binary.
func (u *upgrader) replace(tmp string, original os.FileInfo) (backup string, err error) {
	preserveOwner(tmp, original)
	backup = u.exe + ".bak"
	if u.platform.goos != "windows" {
		// Renaming over a running executable is fine on Unix, writing into one
		// is not (ETXTBSY), and the old .bak may still be running.
		if err = u.copyExecutable(backup, original); err != nil {
			return "", fmt.Errorf("back up %s: %w", u.exe, err)
		}
		if err = u.rename(tmp, u.exe); err != nil {
			return "", fmt.Errorf("replace %s: %w", u.exe, err)
		}
		return backup, nil
	}

	// Windows neither overwrites nor deletes a running executable, but allows
	// renaming it. A .bak that cannot be deleted is still running, left by an
	// earlier upgrade without a restart.
	if err = u.remove(backup); err != nil && !errors.Is(err, fs.ErrNotExist) {
		backup += "." + u.current + "-" + u.now().Format(upgradeBackupStamp)
	}
	if err = u.rename(u.exe, backup); err != nil {
		return "", fmt.Errorf("back up %s: %w", u.exe, err)
	}
	if err = u.rename(tmp, u.exe); err != nil {
		if undo := u.rename(backup, u.exe); undo != nil {
			return "", fmt.Errorf("replace %s: %w; restoring it failed too: %v. Rename %s back to %s", u.exe, err, undo, backup, u.exe)
		}
		return "", fmt.Errorf("replace %s: %w (the previous binary is back in place)", u.exe, err)
	}
	return backup, nil
}

func (u *upgrader) copyExecutable(dst string, original os.FileInfo) error {
	src, err := os.Open(u.exe)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := u.createTemp()
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, src)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	preserveOwner(tmp.Name(), original)
	if err = os.Chmod(tmp.Name(), original.Mode().Perm()); err != nil {
		return err
	}
	return u.rename(tmp.Name(), dst)
}

// restartOrRollBack restarts the service with the new binary. If that fails it
// puts the previous binary back and starts it again.
func (u *upgrader) restartOrRollBack(backup, from string) error {
	fmt.Fprintln(u.out, "Restarting the crest service...")
	restartErr := u.manager.Restart()
	if restartErr == nil {
		return nil
	}
	fmt.Fprintf(u.out, "The restart failed; rolling back to %s...\n", from)
	// The new process may be half started, and systemd keeps retrying it.
	// Failing to stop it is not fatal: the rollback works regardless.
	_ = u.manager.Stop()
	if err := u.rollBack(backup); err != nil {
		return fmt.Errorf("service restart failed (%v) and the rollback failed: %w. The previous binary is %s; put it back at %s and run 'crest start'", restartErr, err, backup, u.exe)
	}
	if err := u.manager.Start(); err != nil {
		// Without the privileges to control the service, the restart never
		// stopped it either.
		if state, inspectErr := u.manager.Inspect(); inspectErr != nil || !state.Running {
			return fmt.Errorf("service restart failed (%v); %s was restored, but the service does not start: %w", restartErr, from, err)
		}
	}
	return fmt.Errorf("service restart failed; %s was restored and the service is running: %w", from, restartErr)
}

func (u *upgrader) rollBack(backup string) error {
	if u.platform.goos != "windows" {
		return u.rename(backup, u.exe)
	}
	// The new binary may still be running, so it has to be moved out of the way.
	failed := filepath.Join(filepath.Dir(u.exe), upgradeTempPrefix+"failed-"+u.now().Format(upgradeBackupStamp)+".tmp.exe")
	if err := u.rename(u.exe, failed); err != nil {
		return err
	}
	if err := u.rename(backup, u.exe); err != nil {
		_ = u.rename(failed, u.exe)
		return err
	}
	_ = u.remove(failed)
	return nil
}

// cleanUp deletes what earlier upgrades left behind, as far as nothing uses it
// anymore. keep is the backup of this upgrade.
func (u *upgrader) cleanUp(keep string) {
	dir, base := filepath.Split(u.exe)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	oldBackup := regexp.MustCompile("^" + regexp.QuoteMeta(base) + `\.bak(\..+-\d{14})?$`)
	for _, e := range entries {
		name := e.Name()
		if name == filepath.Base(keep) || !e.Type().IsRegular() {
			continue
		}
		// Only the Windows replacement creates backups other than .bak.
		stale := u.platform.goos == "windows" && oldBackup.MatchString(name)
		if strings.HasPrefix(name, upgradeTempPrefix) {
			// A younger one may belong to an upgrade that is still running.
			info, err := e.Info()
			stale = err == nil && u.now().Sub(info.ModTime()) > upgradeTempMaxAge
		}
		if stale {
			_ = u.remove(filepath.Join(dir, name))
		}
	}
}

// sameExecutable reports whether the service's registered path leads to the
// directory entry being upgraded, so that the service follows the replacement.
// A symlink does; a hard link is the same file only until then and keeps the
// old one. If that cannot be determined it says yes, and the check after the
// replacement decides.
func sameExecutable(registered, exe string) bool {
	a, err := filepath.EvalSymlinks(registered)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	b, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return true
	}
	equal := func(x, y string) bool {
		return x == y || runtime.GOOS == "windows" && strings.EqualFold(x, y)
	}
	// One directory can have several paths, through a bind mount for example.
	return equal(a, b) || equal(filepath.Base(a), filepath.Base(b)) && sameFile(filepath.Dir(a), filepath.Dir(b))
}

// sameFile reports whether two paths currently lead to the same file or
// directory. A missing one is not the same; any other error counts as yes.
func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	y, err := os.Stat(b)
	return err != nil || os.SameFile(x, y)
}
