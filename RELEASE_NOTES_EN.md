# crest

A drop-in nginx alternative written in Go: single binary, zero runtime
dependencies, natively compatible with `nginx.conf`, plus a cleaner YAML config
format and a built-in browser admin console.

## v1.8.0 — 2026-12-31

- Added regex capture variables (`$1`–`$9` and named capture groups) and dynamic
  `proxy_pass` variable expansion across both `nginx.conf` and YAML (no `resolver`
  directive required):
  - Regex `server_name`, regex `location`, `rewrite`, and `map` rules populate
    `$1`–`$9` (including `${1}` braced syntax, also supported in `log_format`) as
    well as PCRE-style named capture groups `(?<name>...)` / `(?P<name>...)`.
    Built-in request variables (`$host`, `$arg_*`, `$http_*`, `$cookie_*`, etc.)
    and `map` targets cannot be shadowed by identically named captures; regex
    `server_name` expressions preserve escape classes (`\S`/`\D`/`\W`), and YAML
    `map` cases preserve declaration order.
  - `proxy_pass` supports per-request variable expansion (e.g.
    `https://node$1.example.com/$2`, `http://127.0.0.1:900$1`, `http://$backend`),
    dynamically dialing hostnames or routing into configured `upstream`
    load-balancing pools. HTTPS sends the expanded logical hostname (or `upstream`
    name, matching nginx's default) as TLS SNI and verifies certificates against it
    when `proxy_ssl_verify` is enabled; concurrent dial limits are isolated per
    backend address.
  - Hardened dynamic URL expansion against SSRF and parameter/path injection:
    validates `scheme`, `host[:port]`, `path`, and `query` components separately
    with decoded-source tracking, blocking `%23` (`#`), `%3F` (`?`), `%40` (`@`),
    TLD suffix extensions (alphabetic, Punycode, and Unicode combining TLDs), and
    fixed-port continuations; preserves decoded `%3F` inside `rewrite` path
    replacements; validates `Host` headers (including malformed IDNA names) before
    upstream selection so invalid client `Host` values cannot trip `MarkDown` across
    an upstream pool; isolates `proxy_cache` keys by canonical resolved target URL
    and bypasses cache lookups on invalid targets.
- Added response body substring and regular-expression replacement (`sub_filter` /
  `subs_filter`, inherited across `http` / `server` / `location` in both
  `nginx.conf` and YAML `sub_filters`):
  - Supports chained fixed-string rules (case-insensitive ASCII by default, or
    `exact` case-sensitive) and regular-expression rules (`regex` / `regex_i`, or
    `subs_filter` flags `r`/`i`/`o`/`g`) alongside `sub_filter_once`,
    `sub_filter_types`, and `sub_filter_last_modified`. Replacement templates
    expand request variables, and regex rules also resolve their own `$1`–`$9` and
    named capture groups.
  - Pure fixed-string rules stream in constant memory via a sliding overlap window
    across chunk boundaries; rule sets containing regular expressions use Go's
    linear-time RE2 engine with a `10 MiB` bounded buffer (oversized responses and
    `text/event-stream` SSE log a warning and pass through unchanged without
    excessive memory growth).
  - Automatic compression, cache, and `Range` coordination: routes with active
    replacement rules suppress implicit upstream `Accept-Encoding` (and FastCGI
    `HTTP_ACCEPT_ENCODING`) so responses arrive uncompressed and can be
    re-compressed by outer `gzip`; runs outside `proxy_cache` / `fastcgi_cache` so
    per-request variables like `$host` evaluate fresh on cache hits; strips client
    `Range` / `If-Range` headers on filtered routes so partial requests cannot
    bypass replacement, and prevents `206 Partial Content` responses from poisoning
    shared full-`GET` cache entries.

## v1.7.0 — 2026-12-29

- Added native FastCGI v1 client support for serving PHP applications via
  `php-fpm` / `php-cgi` (pure Go, zero new external dependencies, compatible with
  Windows 7 32/64-bit and Linux):
  - `fastcgi_pass` supports TCP addresses (`127.0.0.1:9000`), Unix domain sockets
    (`unix:/run/php/php-fpm.sock`), and `upstream` load-balancing pools (with
    connection-failure failover, `$upstream_addr` logging, and `fastcgi_keep_conn`
    persistent connection pooling featuring cross-platform stale-idle detection,
    worker-starvation prevention, and strict non-replay of delivered `POST`
    requests).
  - Full dual-frontend (`nginx.conf` and `YAML`) support for `fastcgi_index`,
    `fastcgi_param` (YAML `fastcgi_params`, including `if_not_empty`),
    `fastcgi_split_path_info`, `fastcgi_connect_timeout`, `fastcgi_send_timeout`,
    `fastcgi_read_timeout`, `fastcgi_buffering`, `fastcgi_buffers`,
    `fastcgi_max_temp_file_size`, `fastcgi_intercept_errors` (integrating with
    `error_page` and built-in Crest SVG error pages), `fastcgi_hide_header`,
    `fastcgi_pass_header`, `fastcgi_keep_conn`, `fastcgi_cache_path`,
    `fastcgi_cache`, and `fastcgi_cache_valid`.
  - Built-in standard CGI/PHP parameters (including `SCRIPT_FILENAME`, enabling
    WordPress / Laravel / Symfony setups in YAML with just `root` and
    `fastcgi_pass`); `include fastcgi_params;` and `include fastcgi.conf;` (plus
    `.default`) fall back automatically to built-in standard definitions when no
    local file exists on disk (local files on disk always take precedence).
  - Added `$document_root`, `$fastcgi_script_name`, `$fastcgi_path_info`,
    `$https`, `$content_type`, `$content_length`, `$remote_port`, `$server_name`,
    `$server_addr`, and `$server_port`; strips client `Proxy` headers to mitigate
    `httpoxy` (CVE-2016-5385), populates `REMOTE_USER` exclusively from verified
    `auth_basic` credentials, and routes `FCGI_STDERR` to `error_log` (capped at
    64 KiB per request).
- Aligned PHP routing and static/cache security boundaries:
  - Directory `index` (`index index.php index.html`) and `try_files` (including
    `/index.php?$query_string` query splitting, `try_files $uri $uri.php =404`
    script candidate re-matching, `location ~ \.php$ { try_files $uri =404; }`,
    and restricted target static `location` re-matching) execute after the current
    location's access controls and rate/connection limits, preventing PHP source
    disclosure and directory ACL/limit bypasses while deduplicating same-zone
    limits across internal redirects.
  - Blocked trailing-slash file paths (`/a.php/`), case variants (`/index.PHP` on
    case-insensitive filesystems, including `@named` FastCGI setups), and Windows
    trailing dots, trailing spaces, and NTFS `::$DATA` alternate data streams from
    falling through to static file serving.
  - Hardened shared response caching (`proxy_cache` / `fastcgi_cache`) to inspect
    every `Set-Cookie` header field and merge multi-line `Cache-Control` headers
    (`private`, `no-store`, `no-cache`, and minimum `max-age`).

## v1.6.1 — 2026-12-25

- Fixed nil-pointer panics and silent entry drops when parsing `null` / empty YAML
  config entries (`null`, `~`, or bare `-` items): empty entries in
  `http.upstreams`, `http.servers`, `server.locations`, `stream.upstreams`,
  `stream.servers`, `access`, `add_headers`, `proxy_redirect`, and
  `proxy_cookie_path` — as well as ambiguous `access` items setting both `allow`
  and `deny` — are now rejected with explicit location-specific validation errors,
  preventing admin-editor validation panics and accidental ACL weakening.
- Normalized request paths before `location` selection and default `/actuator`
  protection: backslashes (`\`) are treated as `/`, repeated slashes merge, `.` and
  `..` dot segments are resolved, and directory trailing slashes are preserved, so
  variant spellings such as `//admin/panel`, `/%5Cadmin/panel`,
  `/a/../admin/panel`, `/%5Cactuator/env`, and `/%5Cactuator/../public` can no
  longer bypass `location` rules or Actuator blocking.
- Aligned `proxy_pass` and static directory redirect boundaries with normalized
  matching: `proxy_pass` with a URI strips prefixes matched via normalization and
  forwards the normalized path whenever the request contains `..` segments so an
  upstream cannot resolve outside the matched `location` (preserving raw URIs and
  original access-log request lines otherwise); static directory `301` trailing-slash
  redirects now clean leading multi-slashes and backslashes (`GET //docs` redirects
  to `/docs/` instead of protocol-relative `//docs/`).

## v1.6.0 — 2026-12-23

- Added `crest upgrade` for in-place self-updates from GitHub Releases, supporting
  `--check` (compare versions without downloading or modifying files), `--version
  <tag>` (install a specific release), `--force` (reinstall or downgrade),
  `--no-restart` (replace the binary without restarting the system service), and
  `-c <path>` (validate a specific configuration file before installing).
- Automatic platform and Windows 7 target selection across `linux/amd64`,
  `linux/arm64`, `windows/386` (`crest-win7-386.exe`), and `windows/amd64` (keeps
  Go 1.20 builds and Windows versions older than Windows 10 on
  `crest-win7-amd64.exe` so Win7 / Server 2008 R2 installations never download an
  incompatible modern-Go binary).
- Mandatory cryptographic verification and pre-flight self-tests: blocks HTTPS-to-HTTP
  redirect downgrades, verifies `SHA256SUMS.txt` size and SHA-256 digest before
  touching the installed executable, and runs `<new_binary> -v` plus `<new_binary>
  -t -c <config>` (preferring `-c` from the registered system service, then default
  config discovery) so incompatible configs abort cleanly before replacement.
- Safe live replacement, service restart, and automatic rollback: preserves
  restricted Unix permissions (such as `0750`/`0700`) via atomic rename; on Windows,
  renames the running `.exe` aside to `.bak` (falling back to a timestamped backup
  if `.bak` is still held open) with brief antivirus-lock retries. When the system
  service (`systemd` or Windows SCM) registered to the upgraded executable is
  running, `crest upgrade` restarts it automatically and rolls back to `.bak` if
  the new binary fails to start. (Note: `v1.5.0` and earlier do not include
  `upgrade`; update manually once to `v1.6.0`.)

## v1.5.0 — 2026-12-23

- Added a built-in Crest branded HTML error page: self-contained HTML5 with
  per-status semantic inline SVG vector icons (`4xx` amber warning and `5xx` coral
  error accents, ~3.6 KB per page, zero external requests, automatic light/dark
  theme and narrow-viewport adaptation, with footer signature honoring
  `server_tokens`). Crest's own errors (`401`, `403`, `404`, `405`, `413`, `500`,
  `502`, `503`, and bodyless `return 4xx/5xx`) now serve this page by default while
  preserving `WWW-Authenticate`, `Allow`, and `add_header ... always` headers.
  Explicit `error_page` rules still take precedence (falling back to the built-in
  page under the original error code if the target is missing); `return <code>
  "text"`, default `/actuator` denials, and control-channel endpoints remain plain
  text.
- Added `proxy_intercept_errors` across `http`, `server`, and `location` scopes in
  both nginx syntax and YAML (nearest-scope inheritance, default `off` / `false` so
  backend JSON API errors pass through untouched). When enabled, upstream `>= 400`
  responses are replaced by the configured `error_page` or the built-in Crest error
  page, stripping upstream headers such as `Set-Cookie`.
- Internal `error_page` redirects now convert non-`HEAD` methods to `GET` and strip
  `Range` and `If-*` conditional headers (matching nginx so failed `POST` requests
  can serve static error pages instead of hitting `405`), and `@named` proxy
  locations reached via `try_files` now honor `proxy_intercept_errors`.
- Fixed proxy, buffering, and cache edge cases: chunked request bodies exceeding
  `client_max_body_size` on `proxy_pass` routes now return `413` instead of `502`
  and no longer count against `upstream` `max_fails`; `103 Early Hints`
  informational responses no longer lock buffered status or skew `Server` headers,
  stats, and access logs; and `proxy_cache_valid any` no longer caches Crest's own
  `502` / `413` internal errors.

## v1.4.2 — 2026-12-17

- Deduplicated `log/console.log` output when `stderr` already targets that file
  (for example, under `StandardError=append:...` in systemd, an ops agent, or
  shell redirection): startup checks `os.SameFile` and omits the redundant
  `os.Stderr` leg of the console tee, preventing doubled log lines and stopping
  post-rotation writes from appending to the renamed backup file through the
  inherited `stderr` descriptor.
- Routed Go standard-library HTTP and reverse-proxy error logs through crest's
  `error_log`: listener `http.Server` errors (such as `http: TLS handshake error`,
  HTTP/2 framing errors, and handler panics) and `httputil.ReverseProxy` mid-stream
  abort errors now log at `error` level through the configured `error_log` (honoring
  level filtering, built-in size rotation, and `crest -s reopen`, without leaking
  to raw `stderr` when `error_log` points to a file). Control-channel `http.Server`
  errors likewise route through `console`.
- Note: when `error_log` is unset, TLS handshake and mid-stream proxy errors are
  now recorded in `log/console.log` instead of being lost when `stderr` is
  detached or discarded; internet-facing HTTPS ports subject to scanners may see
  more handshake lines there unless `error_log` sets a separate path or `crit`
  threshold.
- Fixed a race that made `crest -s stop` (the control channel's `/stop`)
  occasionally report `EOF`: when an idle server shut down quickly, the control
  connection could be force-closed before the `/stop` response had been sent, so
  the client failed even though the server had stopped normally. Shutdown now lets
  in-flight control requests finish their responses before disconnecting them,
  waiting up to 2 seconds before it forces the connections closed.

## v1.4.1 — 2026-12-17

- Fixed an abrupt server exit (`SIGPIPE`) on Linux / Unix when crest was launched
  with `stdout` or `stderr` attached to a pipe (for example, from a remote SSH
  command, an ops agent, or a restarted `journald` stream) whose reader later
  closed: writing `crest: configuration reloaded` on `crest -s reload`, config
  warnings, `error_log` console lines, `access_log stdout`, or Go `net/http` TLS
  handshake errors to broken fd 1/2 terminated the server process immediately
  (surfacing as `EOF` to the `-s reload` client).
- Server runs (foreground and systemd service mode) now ignore `SIGPIPE` before
  any output is written, so broken `stdout` / `stderr` writes fail harmlessly
  with `EPIPE` while `log/console.log` and file logs continue recording. Short
  CLI invocations (`-v`, `-t`, `-s`) keep the standard command-line pipe
  behavior.

## v1.4.0 — 2026-12-08

- On Windows, double-clicking `crest.exe` (or a shortcut to it) now runs crest in
  the background. The window shows the startup output, including the admin
  console address, then closes by itself about three seconds after crest is
  ready, and crest keeps running without a window.
- If startup fails, the window now stays open with the error until you press
  Enter. Previously it closed at once, and the cause was only in
  `log/console.log`.
- Running `crest` from cmd or PowerShell is unchanged and stays in the
  foreground. Stop a background crest with `crest -s stop` or the admin
  console's 停止服务 button. Its output keeps going to `log/console.log`.
- In background mode, a control channel that fails to start (for example, a
  fixed `ui.listen` port that is already in use) is now a startup error. Without
  a window, the control channel is the only normal way to stop crest. Foreground
  runs still only warn.
- Added single-port HTTP and HTTPS listening: the same port can now declare both
  plain and `ssl` `listen` entries, either on one `server` block or across
  separate `server` blocks with strict plain/TLS virtual-host group isolation.
  Asynchronous first-byte protocol detection dispatches HTTP/1.1, TLS (including
  ALPN HTTP/2), SSE streaming responses, and `ws://` / `wss://` WebSocket
  upgrades on one socket. Slow idle connections are evicted in FIFO order once
  sniff slots fill so normal clients are not blocked, and pre-sniffed or
  in-flight connections are requeued to the successor instance across a hot
  reload without resets.
- Added nginx `include` directive support in any scope for literal file paths and
  glob patterns (expanded in lexicographical order; zero glob matches are skipped
  quietly and directories are ignored), with relative paths anchored to the main
  config file's directory. Cycle detection resolves symlinks, errors and warnings
  report the included file and line number, and the admin console lists included
  sub-files while editing only the main config file.
- Added built-in size-based log rotation and unified `-s reopen`: file logs (the
  default `log/success.log`, `log/error.log`, `log/console.log` and explicit
  `access_log` / `error_log` file paths) now rotate automatically at `50m` with
  `10` backups and `30d` retention by default, closing the active handle before
  renaming for Windows/Win7 file-locking compatibility. Thresholds can be tuned
  via top-level `log_rotate` in both nginx syntax and YAML, or disabled with
  `log_rotate off;` / `log_rotate: {off: true}`. `crest -s reopen` now reopens
  `console.log` together with `access_log` and `error_log`.
- Added side-effect-free build-level config validation and atomic admin saves:
  both `crest -t` and admin console saves run a full build-level dry-run anchored
  to the main config directory — validating regexes, zone and `log_format`
  references, CIDRs, `htpasswd` files, SSL certificate/key pairs, and
  HTTP/stream listen conflicts without creating files or directories or binding
  ports. Saving from the admin console atomically replaces the main config via a
  same-directory temporary file, preserves file permissions, and keeps the latest
  10 timestamped backups `<conf>.bak.<timestamp>`.

Upgrade note: closing the window no longer stops a double-clicked crest. Use
`crest -s stop` or the admin console, or run it from cmd to keep it in the
foreground. Any launch that gives crest its own window also switches to the
background, including a scheduled task that starts `crest.exe` directly. Such a
task now ends once crest is up, and ending the task no longer stops crest. In
addition: (1) `include` directives in nginx configs were previously warned about
and ignored and now load the referenced files — a missing literal file or an
error inside an included file will fail config loading, so verify with `crest -t`
before upgrading; (2) file logs now enable 50 MiB built-in rotation by default —
set `log_rotate off` if an external `logrotate` job already manages them; (3)
admin console config backups now use `<conf>.bak.<timestamp>` (retaining the
latest 10) instead of overwriting a single `.bak` file.

## v1.3.0 — 2026-11-24

- Added real client IP support (nginx's realip module): `set_real_ip_from` lists
  the trusted proxies (IP or CIDR), `real_ip_header` names the header (default
  `X-Real-IP`) and `real_ip_recursive` handles several proxies in a row. All
  three work in http, server and location, and each is inherited on its own, in
  both nginx syntax and YAML. An empty YAML list trusts nobody.
- For requests from a trusted proxy, the client address is replaced for the whole
  request: access log, `allow`/`deny`, `limit_req`/`limit_conn`, `ip_hash`,
  `$remote_addr`, and the `X-Real-IP` / `X-Forwarded-For` sent upstream. No proxy
  is trusted by default, so nothing changes unless it is configured.
- Added `$realip_remote_addr` and `$realip_remote_port`, which keep the
  connection's own address and port. The admin console's `ui.allow` always checks
  the actual connection address and is unaffected.
- Differences from nginx: trusted proxies cannot be hostnames (an error) or
  `unix:` (a warning in nginx syntax, an error in YAML); `proxy_protocol` is not
  supported (nginx syntax warns and replaces nothing, YAML rejects it); an
  IPv4-mapped IPv6 address is treated as IPv4, and is an error as a trusted proxy:
  write the IPv4 form.
- The sample `crest.yml` no longer sets a fixed `ui.token`; a random one is
  generated at each start. If you used the sample's token as is, change it.

Upgrade note: `set_real_ip_from`, `real_ip_header` and `real_ip_recursive` in an
nginx config were previously warned about and ignored as unknown directives; they
now take effect. Make sure the trusted list contains only proxies that set or
append the header themselves. A trusted `0.0.0.0/0` lets any client forge its
address. Hostnames and other unsupported addresses now make the config fail to
load, so check it with `crest -t` before upgrading.

## v1.2.0 — 2026-11-22

- HTTP listeners now reject decoded paths matching `(?i)(^|/)actuator([/;]|$)`
  with `403 Forbidden` by default, including internal rewrites, try_files and
  error-page redirects. No per-site rule is needed; access logs and statistics
  are retained. This covers TLS terminated by crest, not stream TLS passthrough.
- Added `block_actuator`, enabled by default, with http-level defaults and
  per-server overrides applied on config reload. YAML uses `true/false`, while
  nginx syntax uses `on/off`. Disabling it does not override manual deny rules.
- Added the Windows 7 32-bit target `crest-win7-386.exe` to every default build,
  using the independent Go 1.20.14 toolchain (x86/SSE2). The existing four targets
  and host SDK remain unchanged.
- Split Windows icon resources by amd64/386 architecture and added `-arch` to
  the icon generator.
- Fixed: when a reload added a listen address that failed to bind (for example,
  an occupied port), crest replied "reloaded" and then the whole process exited,
  taking unchanged ports down too. The reload now fails with an error and the
  running configuration keeps serving.
- Fixed: reload no longer refuses connections. Addresses present in both
  configs (HTTP, stream TCP and UDP) hand their bound sockets to the new
  instance inside the process. The old instance stops accepting at once and
  finishes in-flight requests in the background for up to 5s, without delaying
  the reload. Previously the port could stay closed for up to 5s. `80`, `*:80`
  and `0.0.0.0:80` count as the same address.
- Fixed: reload no longer empties `proxy_cache` or resets rate limiting. As in
  nginx, zones with an unchanged definition keep their state: the cache index
  and files, `limit_req` buckets (a changed `rate` drains the existing buckets
  at the new rate) and `limit_conn` counts, which include requests the old
  instance is still finishing, so concurrency no longer exceeds the limit while
  it drains. A zone whose key or cache directory changed starts empty, and a
  rejected reload leaves the running cache untouched. Passive upstream health
  (`max_fails`) still starts fresh, matching nginx's per-worker state.
- After a reload, the old instance closes its idle upstream keep-alive
  connections once its requests drain, instead of keeping them for the 90s idle
  timeout, so frequent reloads no longer pile up upstream connections.
- Fixed: nginx config string escapes now match nginx. In every argument, quoted
  or not, `\n` `\t` `\r` become newline, tab and carriage return, and `\"` `\'`
  `\\` become the character. Previously they were output literally: for example,
  `return 200 "ok\n"` returned the four characters `ok\n`, and a `log_format`
  separated by `\t` wrote a literal `\t`. Regex escapes such as `\d` and `\.` are
  unaffected. Path directives (`root`, `alias`, `access_log`, `error_log`,
  certificates, `auth_basic_user_file`, `proxy_cache_path`) keep backslashes as
  written, so Windows paths like `C:\nginx\html` keep working.

## v1.1.0 — 2026-10-30

- Added `install`, `start`, `stop`, `restart`, `status` and `uninstall` service
  commands using native Windows SCM (including the Win7 build) and Linux systemd.
- `install` validates configuration and registers automatic startup; `--start`
  also starts immediately, and `--dry-run` only prints the plan. Use an elevated
  Administrator terminal on Windows or root for Linux registration.
- Registration pins absolute executable/configuration paths and the working
  directory, handles spaces/Unicode, and refuses to overwrite existing services.
  Uninstall stops and unregisters the service without deleting application files.
- Native service start/stop drives the server lifecycle and reports startup
  failures. systemd receives READY after initialization. Service mode suppresses
  browser auto-open and writes logs to the file before attempting console output.
- Build output now defaults to `dist/`. Removed old root-level binaries and
  checksums; download artifacts from GitHub Releases instead.

Validation covers full/race tests, real systemd lifecycle tests in an isolated
Linux VM, and Windows/Win7 cross-compilation including Windows-specific tests.
Actual Windows SCM registration has not been tested on a Windows machine.
The performance bounds and known limitations documented for v1.0.0 still apply.

## v1.0.0 — 2026-10-30

- Reduced connection churn under burst proxy traffic: the default upstream idle pool increases from
  100 to 512 connections per host; each proxy transport limits concurrent TCP
  dials to 16, with cancellation and connect-timeout support. Active streaming
  connections are not capped by this dial budget. Explicit `keepalive` remains
  authoritative.
- Added a bounded TCP accept queue (512 pending connections per HTTP listener)
  so connection acceptance is decoupled from HTTP/TLS initialization. Shutdown
  closes pending sockets and leaves active requests to normal graceful shutdown.
- Bounded cache response recording to four concurrent objects across the process
  (8 MiB body limit each). Excess misses stream uncached with `X-Cache-Status:
  BYPASS`. Ineligible responses, SSE and HEAD misses stream without whole-body
  buffering; HEAD misses preserve their status and headers.
- Cached files now use immutable generations. Concurrent replacement cannot mix
  old headers with a new body, and files are retired after their readers close.
  Graceful shutdown cleans up this instance's cache files. Multi-value Vary
  request headers and equivalent Vary ordering are handled consistently.
- Removed a busy loop in the proxy buffer while waiting for the next body chunk.
  Cache publication still precedes release of a cacheable response to the client.
- Added a reproducible concurrency/RSS harness, regression tests and a detailed
  [performance report](docs/performance.md), including pre-fix failures.
- Added a separate Go 1.20.14 Windows 7 build target and `OUTPUT_DIR` support for
  packaging without replacing existing executables or the host SDK.

These are measured workload limits, not an unlimited-concurrency or fixed-RSS
promise. `GOMEMLIMIT` is soft; configure admission limits and leave OS headroom.
Known limits: macOS cold-start loopback bursts can still reset connections;
Linux repeat-run P99 latency reached 4.2s, so this is not a low-latency SLO
guarantee. Windows/Win7/Linux artifacts are cross-compiled; performance is checked on
macOS ARM64 and an isolated Linux ARM64 VM. Win7 uses a legacy Go toolchain. Cache index persistence, FastCGI
and stream TLS termination remain future work.

## v0.7.0

Added and fixed:

- Added token-protected JSON `/healthz` and `/readyz`. `/readyz` reports ready
  only after an HTTP or stream listener binds successfully, and becomes
  unavailable as shutdown begins.
- Added JSON status output through `Accept: application/json` or
  `/status?format=json`, while keeping the compatible one-line text `/status`.
- Added production `proxy_cache` Vary variants with constant-time lookup;
  `Vary: *` responses are skipped, GET populates shared entries, and HEAD can
  read them without poisoning the body.
- Restored the original request Host and URL after proxy handling so reusing a
  request object cannot change its cache key. Cacheable responses are inserted
  before their buffered body is released to the client, preventing an
  immediate follow-up request from racing the cache write.

The cache index is still in-memory and cold after restart. FastCGI and TLS
termination for stream remain future work.

## v0.6.0

**Renamed: gonx → crest.** The old name carried nginx's shadow, and this project long outgrew "nginx, but in Go". A crest is the lip of a weir — the line water passes over, which is exactly where traffic gets routed, split and throttled.

Upgrading needs manual steps; every one of these identifiers changed:

| Item | Old | New |
|---|---|---|
| Executable | `gonx.exe` / `gonx-linux-*` | `crest.exe` / `crest-linux-*` |
| Default config file | `gonx.conf` | `crest.conf` |
| Control file | `<conf>.ctl` | unchanged |
| Admin token header | `X-Gonx-Token` | `X-Crest-Token` |
| Admin console cookie | `gonx_token` | `crest_token` |
| pprof env var | `GONX_PPROF` | `CREST_PPROF` |
| `Server` response header | `gonx/<version>` | `crest/<version>` |
| Go module path | `gonx` | `crest` |

**Config file contents need no changes** — directive syntax and YAML field names are identical. Rename `gonx.yml` to `crest.yml` (or keep any name and pass `-c`). Ops commands go from `gonx -s reload` to `crest -s reload`.

**The config file is auto-detected when `-c` is omitted.** The default used to be a fixed `crest.conf`, while the recommended format is YAML — so double-clicking the exe on Windows usually failed outright, with the console vanishing before the message could be read. Omitting `-c` now probes `crest.yml` / `crest.yaml` / `crest.conf` in the working directory and then beside the executable, and `-s reload` and friends resolve the same way. When nothing is found the error lists every path tried instead of just saying no config exists, and it is written to `log/console.log` as well, so it survives the window closing. An explicit `-c` behaves exactly as before.

New icon too: the old one was nginx green with a white letter G — both parts of the old identity. The new mark is a deep-blue-to-cyan gradient behind two white water lines (a cresting wave over its wake). `genicon` now also emits the Windows resource object `rsrc_windows.syso` directly, which previously needed an external tool like rsrc or goversioninfo, so the exe icon rebuilds with the project.

Release builds now pass `-trimpath`, so binaries no longer embed the build machine's absolute source paths (which previously leaked the builder's username and directory layout).

## v0.5.0

Added:

- **`proxy_buffering` / `proxy_buffers` / `proxy_max_temp_file_size`** — the
  last substantial mechanism crest was missing next to nginx: buffering the
  upstream response so a slow client no longer holds the backend connection
  open. crest streamed straight through before, so a slow download pinned the
  upstream for its whole duration (measured: a 4MB response to a 12MB/s client
  held the backend ~150ms); with buffering the same case releases it in
  **1–9ms**. On by default, matching nginx, inherited http < server < location.

  Two deliberate differences from nginx: **(1)** buffered bytes are forwarded
  as soon as they arrive rather than once a buffer fills, so SSE and other
  incremental responses keep their latency with buffering left on — in nginx
  those need it switched off; **(2)** the temp file is written on its own
  goroutine, keeping disk latency off the upstream's critical path. An earlier
  inline-spool version measured no better than not buffering at all (50–183ms)
  before the write moved off that path.

  `proxy_buffers: {count, size}` sets the per-response memory budget (default
  8×32k) beyond which data spools to disk; `proxy_max_temp_file_size: 0` keeps
  the buffer in memory only, falling back to back-pressure past it; and
  `proxy_buffering: false` streams straight through. `proxy_buffer_size`,
  `proxy_busy_buffers_size`, `proxy_request_buffering` and
  `proxy_temp_file_write_size` have no counterpart in crest and are now
  accepted silently instead of warned about.

## v0.4.7

Added:

- **A "clear" button in the admin console's log panel** — empties the log
  currently on screen (`success.log` / `error.log` / `console.log`) behind a
  confirmation. The writers hold the file in `O_APPEND` mode, so it truncates
  in place: no reopen, no sparse gap. Backed by
  `POST /api/logs/clear?name=<success|error|console>`, guarded by the same
  token and `ui.allow` list as the rest of the console.

Security fixes:

- **The `.bak` the admin console writes when saving a config was
  world-readable.** The backup is a full copy of the config, which normally
  carries `ui.token`. The control file `.ctl` has always been written 0600,
  but the backup was hard-coded to 0644, so any local user could read the
  admin token out of `crest.yml.bak`. The backup now inherits the original
  config file's permission bits, falling back to 0600.
- **`..\` escaped the configured root on Windows.** A backslash in the URI is
  an ordinary character to `path.Clean`, but Windows `filepath.Join` treats it
  as a real separator and resolves the `..`, so a request like
  `/..%5C..%5Ccrest.yml` could read files outside the root — including the
  config file holding the admin token. Linux was unaffected (a backslash is a
  legal filename character there). The mapping now normalises backslashes to
  URI separators before cleaning and re-checks that the result is still inside
  the base directory; both guards apply on every platform. Browsers already
  rewrite `\` to `/` per the WHATWG URL spec, so normal traffic is unchanged.

Fixes:

- **WebSockets through an `upstream` pool always returned 502.** When the
  target is an upstream, the response body is wrapped so the backend returns
  to the pool once the connection closes (least_conn's active count depends on
  it) — but the wrapper exposed only `io.ReadCloser`, dropping `Write`. Go's
  reverse proxy type-asserts a 101 response body to `io.ReadWriteCloser` to
  build the bidirectional tunnel, so the assertion failed with `101 switching
  protocols response with non-writable body` and the request became a 502. A
  direct `proxy_pass http://host:port` was unaffected; only
  `proxy_pass http://<upstream>` triggered it. The wrapper now forwards
  `Write`, keeping the release behaviour intact.
- **`error_page` handed the intercepted response's headers to the error
  page.** The 502's own `Content-Type: text/plain` overrode the error page's
  real type, so a custom HTML page **rendered as source** in the browser, and
  the internal interception marker `X-Crest-Internal` leaked to the client. The
  staged headers are now cleared on interception, so the error page starts as
  a fresh response the way nginx builds it.
- **A server with only proxy locations and no `root` answered 500 instead of
  404 for unmatched requests.** That shape is common (a port hosting nothing
  but a few `proxy_pass` locations), and every stray `/favicon.ico` or scanner
  probe of `/` was recorded as a server error — unlike nginx, which falls back
  to its built-in default root and 404s, and noisy enough to pollute
  `error.log` and monitoring. It now returns 404 and logs one warn-level line
  (filtered out at the default error level).
- **A HEAD request poisoned `proxy_cache`.** HEAD shares the cache key with
  GET but carries no body, so its empty response was stored and every later
  GET answered `200` with an **empty body**. Only a GET may populate an entry
  now; HEAD still reads from one a GET created.
- **`rewrite` to an absolute URL dropped the original query string.** nginx
  appends the previous request arguments to the replacement unless it ends in
  `?`; crest did that only for local replacements and redirected to an absolute
  URL verbatim, so `rewrite ^/x/(.*)$ http://host/$1 redirect;` lost the
  client's `?a=1` entirely. A trailing `?` no longer leaves a bare `?` dangling
  in the `Location` header either.
- **WebSockets always returned 502 on any route with `add_header` or `expires`.**
  The response writers for those two directives (`headerAdder` / `expiresWriter`)
  did not forward `Hijack()`, so the reverse proxy could not take over the
  underlying connection to complete the 101 upgrade; Go's proxy failed with
  `can't switch protocols using non-Hijacker ResponseWriter type` and returned
  `502 Bad Gateway`. Because `add_header` / `expires` are inherited from the
  http / server scope, a single outer directive broke every WebSocket under that
  server while the location itself looked perfectly fine — a hard failure to
  track down. Both writers now pass Hijack through, matching `gzip` /
  `proxy_cache` / `limit_rate` and the other wrappers.
- **`error_log: {path: stderr}` silently swallowed every runtime error.**
  Errors only reached `log/console.log` when `error_log` was unset; an explicit
  `stderr` wrote to the process's raw stderr instead — which nobody reads when
  crest runs as a Windows service, a double-clicked exe, or any detached process,
  so diagnostics like `proxy error for ...` were lost and a 502 left nothing but
  a bare status code in the access log. `stderr` (and `/dev/stderr`) now go
  through the console tee like the unset case, reaching both the terminal and
  `log/console.log`, matching the documented role of console.log as the home for
  process messages and runtime errors.
- Added a WebSocket upgrade regression test covering a bare proxy plus the
  `add_header` / `expires` / `gzip` / `error_page` combinations.

## v0.4.6

- `rewrites` — now accepts both a single-rule mapping `rewrites: {pattern: ..., replacement: ..., flag: redirect}` and a multi-rule list `rewrites: [{...}, {...}]`. Previously only a list was accepted, so a single rule still had to be written as a list. Note: a `replacement` URL containing `:` (e.g. `http://$host:9022/...`) must be quoted inside a YAML flow `{...}` mapping.

## v0.4.5

- `proxy_ssl_verify` — whether to verify the upstream cert when proxying to an HTTPS backend. **Defaults off (matching nginx)**: proxying to a self-signed HTTPS backend (e.g. an internal two-tier proxy) now works out of the box instead of returning 502 on cert verification failure. Set `proxy_ssl_verify: on` to enforce verification (http/server/location, nearest wins).

## v0.4.4

Performance fix:

- **Backend idle connection pool default raised 16 → 100.** Load testing showed the old default starved mid/high concurrency: each request was forced to open/close a fresh backend TCP connection (connect/close syscall storm + TIME_WAIT buildup), halving throughput and pushing tail latency into the seconds. After the fix, the same load doubles throughput and drops p100 tail from ~2900ms to ~40ms. Very high concurrency should still set an explicit upstream `keepalive` matching the load (but not excessively large).
- Reverse proxy no longer probes for HTTP/2 (`ForceAttemptHTTP2: false`) — saves overhead when the backend is plain HTTP/1.1.
- New diagnostic: set `CREST_PPROF=127.0.0.1:6060` to enable Go pprof (off by default) for load-test profiling.

## v0.4.3

- `proxy_send_timeout` — timeout for writing the request to the backend (max gap between successful writes), inherited http < server < location. Completes the trio of nginx proxy timeouts.

## v0.4.2

**nginx parity (batch 2):**

- `limit_rate` / `limit_rate_after` — response bandwidth throttling; the first N
  bytes go full-speed, the rest are paced to the rate.
- `valid_referers` — anti-hotlinking: an invalid `Referer` gets 403; rules support
  `none` / `blocked` / `server_names` / domains (`*.foo.com`) / `~regex`.
- upstream `keepalive` — idle connection pool to backends (connection reuse, less
  handshake overhead under load).
- `gzip_static` — serve a precompressed `<file>.gz` when it exists and the client
  accepts gzip, skipping on-the-fly compression.

## v0.4.1

**nginx parity (batch 1):**

- `expires` — response caching headers (duration / `off` / `epoch` / `max` /
  negative no-cache), inherited http < server < location.
- `proxy_redirect` — rewrite the `Location` header from an upstream 3xx; `off`
  disables it, the default maps the `proxy_pass` URL back to the location prefix.
- `proxy_hide_header` / `proxy_pass_header` — control which upstream response
  headers pass through; `Date` / `Server` / `X-Accel-*` are hidden by default.
- `server_tokens` — whether the `Server` response header carries the version.
- `ssl_protocols` — configurable allowed TLS versions (http/server scope),
  default minimum TLS 1.2.

**Security:**

- **TLS 1.2 minimum by default** — TLS 1.0/1.1 are deprecated (RFC 8996) and now
  rejected; override with `ssl_protocols`.

**Admin console:**

- `ui.allow` — IP allow list (IP / CIDR). When bound to `0.0.0.0` only listed
  clients are admitted; loopback or a specific host IP already limits reach, so
  no list is needed.
- `-s reload` warns — on both the command line and the console — that `ui`
  changes need a full restart (the control channel is fixed at process start).
- Fix: the auto-opened admin URL uses `127.0.0.1` under a wildcard listen
  (`0.0.0.0` / `::`) so the browser can reach it.

## v0.4.0

## Highlights

- 🎛️ **Browser admin console** (`crest -s ui`) — live request stats with
  per-port filtering, in-browser config editor with syntax highlighting and
  validate-before-save, log viewer, one-click reload/stop.
- 📝 **Native YAML config** — alongside `nginx.conf` syntax, auto-detected by
  extension/content; unknown fields are rejected at validation time instead of
  being silently ignored.
- 📊 **Three-way runtime log split** — successful requests → `success.log`,
  failures (≥400) → `error.log`, process messages → `console.log`.
- 🔧 **One-command cross-platform build** (`build.sh`) — Windows (with icon) +
  Linux amd64/arm64 static binaries.
- 🐛 **Fix:** default IPv4-only listening (matching nginx) — resolves the
  dual-stack case where a `localhost` client arrives as `::1` and gets forwarded
  verbatim as `X-Real-IP`, crashing IPv4-only backends. Explicit IPv6 literals
  (`[::]:port`) still bind IPv6.

## Config enhancements

- `listen` accepts three forms: a bare port, nginx-style string shorthand
  (`"443 ssl default"`), or a mapping (`{port: 443, ssl: true}`; the older
  `{address: ...}` still works).
- Relative paths inside the config (root/alias/certs/htpasswd/logs/cache dirs)
  resolve against the **config file's directory**, not the working directory;
  missing roots/certs are warned at load time so `crest -t` catches them.
- New ops commands: `crest -s ui` (open console), `crest -s reopen` (log rotation).

## Full feature set

HTTP serving, reverse proxy, load balancing (weighted round-robin / least_conn /
ip_hash with max_fails / fail_timeout / backup / down health checks), rate
limiting (limit_req / limit_conn), proxy caching, TLS + SNI + automatic HTTP/2,
L4 proxying (stream, TCP/UDP), rewrite, try_files (incl. named locations
`@name`), gzip, error_page, add_header, allow/deny, auth_basic
(bcrypt/apr1/SHA1/plain), autoindex, map, proxy_set_header / proxy_cookie_path,
a variable system (`$uri` `$host` `$upstream_addr` `$proxy_add_x_forwarded_for`
…), and hot reload (`-s reload`, a bad config never takes down the running
server).

## Known limitations

- No automatic HTTPS (ACME/Let's Encrypt) — certificates are provided manually.
- No service discovery (Docker/Kubernetes).
- Reload has a millisecond port-handoff window (not zero-downtime).
- proxy_cache is cold after restart, ignores Vary; 8MB max per cached object.
- Log rotation on Windows is limited by file locking (not an issue on Linux).

## Downloads

| Platform | File |
|---|---|
| Windows x64 | `crest.exe` |
| Linux x64 | `crest-linux-amd64` |
| Linux arm64 | `crest-linux-arm64` |

Verify with `SHA256SUMS.txt`. Built with Go 1.20+; runs as a single static
binary with no runtime dependencies.
