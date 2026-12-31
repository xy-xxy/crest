<table border="0" cellspacing="0" cellpadding="0"><tr>
<td width="220" align="center" valign="middle"><img src="crest.png" width="190" alt="crest"></td>
<td valign="middle"><h1>crest</h1><b>nginx-compatible web server &amp; reverse proxy, written in Go</b></td>
</tr></table>

![Go](https://img.shields.io/badge/Go-1.20%2B-00ADD8?logo=go&logoColor=white)
![Version](https://img.shields.io/badge/version-v1.8.0-17a2c6)
![Platform](https://img.shields.io/badge/platform-Windows%20%7C%20Linux%20(amd64%2Farm64)-555)
![Tests](https://img.shields.io/badge/tests-9%20packages%20passing-brightgreen)
![Config](https://img.shields.io/badge/config-nginx.conf%20%2B%20YAML-17a2c6)

> Release notes: [English](RELEASE_NOTES_EN.md) · [中文](RELEASE_NOTES_CN.md) — current version **v1.8.0**

crest is a single-binary, zero-dependency web server and reverse proxy. It runs
your existing `nginx.conf` as-is, adds a cleaner native YAML format, hosts PHP
through FastCGI (php-fpm), and ships a built-in browser admin console — aimed at
small / internal / self-hosted deployments.

Two config formats, auto-detected by file extension:

- **`.yml` / `.yaml`** — crest's native YAML format (recommended, see `crest.yml`)
- **anything else (`.conf`, …)** — nginx.conf-compatible syntax (drop in your existing config)

Both parse to the exact same internal structure, so they are functionally equivalent.

> [!IMPORTANT]
> crest targets deployments where nginx.conf compatibility and a friendly admin UI
> matter more than web-scale hardening. It is a single-author project with **no
> automatic HTTPS (ACME) and no service discovery** yet — for those, use nginx,
> Caddy or Traefik. See [Limitations and roadmap](#limitations-and-roadmap).

## Table of contents

- [Quick start](#quick-start)
- [YAML config at a glance](#yaml-config-at-a-glance)
- [Supported directives](#supported-directives)
- [Runtime logs](#runtime-logs)
- [Ops commands](#ops-commands)
- [Install as a system service](#install-as-a-system-service)
- [Self-upgrade](#self-upgrade)
- [Admin console](#admin-console)
- [Linux deployment](#linux-deployment)
- [nginx-aligned semantics](#nginx-aligned-semantics)
- [Limitations and roadmap](#limitations-and-roadmap)
- [Build](#build)
- [Layout](#layout)
- [Tests](#tests)

## Quick start

```sh
# no arguments: picks up crest.yml / crest.yaml / crest.conf from the working
# directory, then from beside the executable — this is the double-click case
./crest

# start with a YAML config
go run ./cmd/crest -c crest.yml

# start with an nginx.conf config
go run ./cmd/crest -c testdata/nginx_basic.conf

# validate a config (like nginx -t; works for both formats)
go run ./cmd/crest -t -c crest.yml

# build
go build -o dist/crest.exe ./cmd/crest
```

On Windows, double-clicking `crest.exe` (or a shortcut to it) runs crest in the
background: the window shows the startup output, then closes by itself about
three seconds after crest is ready. If startup fails, the window stays open with
the error until you press Enter. Running it from cmd or PowerShell keeps it in
the foreground as before. Stop a background crest with `crest -s stop` or the
admin console's 停止服务 button; its output keeps going to `log/console.log`.

## YAML config at a glance

```yaml
error_log: {path: logs/error.log, level: warn}

http:
  gzip: {enabled: true, min_length: 1k, types: [text/css, application/javascript]}

  upstreams:
    backend:
      balancer: least_conn        # round_robin | least_conn | ip_hash
      servers:
        - {address: 127.0.0.1:9001, weight: 3, max_fails: 2, fail_timeout: 30s}
        - {address: 127.0.0.1:9002, backup: true}

  servers:
    - listen: [8080, {port: 443, ssl: true, default: true}]
      server_name: [example.com, "*.example.org"]
      root: /var/www
      ssl_certificate: /etc/cert.pem
      ssl_certificate_key: /etc/key.pem
      error_pages:
        - {codes: [502, 503], uri: /50x.html}
      locations:
        - path: /
          try_files: [$uri, $uri/, /index.html]
        - path: /ping
          match: exact               # exact | prefix | regex | regex_i | prefix_priority
          return: {code: 200, body: pong}
        - path: /api/
          proxy_pass: http://backend
          proxy_set_header: {Host: $host, X-Real-IP: $remote_addr}
          proxy_cookie_path: [{from: /api/, to: /}]
          limit_req: {zone: perip, burst: 10, nodelay: true}
```

Unknown fields are rejected (`KnownFields`) so typos never slip through silently.
A full runnable example lives at the repo root: `crest.yml` (a direct translation
of `nginx.conf`).

After starting, visit <http://localhost:8080/> (static page) and
<http://localhost:8080/ping> (the `return` directive).

## PHP sites (FastCGI)

Point a location at php-fpm (or `php-cgi -b 127.0.0.1:9000` on Windows). A `root`
and `fastcgi_pass` are enough: crest sends the usual CGI parameters, including
`SCRIPT_FILENAME`, by itself. This runs WordPress, Laravel, Symfony and the like:

```yaml
http:
  servers:
    - listen: [8080]
      root: /var/www/app/public
      index: [index.php, index.html]
      locations:
        - path: /
          try_files: [$uri, $uri/, "/index.php?$query_string"]
        - path: \.php$
          match: regex
          try_files: [$uri, =404]
          fastcgi_pass: unix:/run/php/php-fpm.sock    # or 127.0.0.1:9000, or an upstream name
          # optional
          fastcgi_params: {APP_ENV: production}
          fastcgi_read_timeout: 300s
```

An nginx configuration works unchanged:

```nginx
server {
    listen 8080;
    root /var/www/app/public;
    index index.php index.html;

    location / {
        try_files $uri $uri/ /index.php?$query_string;
    }
    location ~ \.php$ {
        try_files $uri =404;
        fastcgi_pass unix:/run/php/php-fpm.sock;
        fastcgi_index index.php;
        fastcgi_param SCRIPT_FILENAME $document_root$fastcgi_script_name;
        include fastcgi_params;
    }
}
```

`fastcgi_params` and `fastcgi.conf` (also with `.default`) do not have to exist:
crest has nginx's versions built in and uses them when the included file is
missing. A file on disk always wins, and any other missing include is an error.

## Supported directives

| Context | Directives |
|---|---|
| main | `http` `stream` `ui` `log_rotate` (top-level built-in size/count/age log rotation; `events` / `worker_processes` etc. are accepted but ignored) |
| any scope | `include` (file or glob patterns & nested includes, resolved relative to the main config directory) |
| http | `server` `upstream` `log_format` `access_log` `error_log` `root` `index` `gzip*` `sub_filter*` `subs_filter` `limit_req_zone` `limit_conn_zone` `proxy_cache_path` `client_max_body_size` `server_tokens` `block_actuator` `ssl_protocols` `expires` `proxy_buffering` `proxy_buffers` `proxy_max_temp_file_size` `proxy_intercept_errors` `fastcgi_cache_path` `fastcgi_*` |
| server | `listen` (with `ssl` / `default`) `server_name` `root` `index` `access_log` `location` `rewrite` `ssl_certificate` `ssl_certificate_key` `gzip*` `sub_filter*` `subs_filter` `limit_req` `limit_conn` `proxy_cache` `proxy_cache_valid` `error_page` `client_max_body_size` `server_tokens` `block_actuator` `ssl_protocols` `expires` `proxy_buffering` `proxy_buffers` `proxy_max_temp_file_size` `proxy_intercept_errors` `fastcgi_*` |
| location | `root` `alias` `index` `proxy_pass` `fastcgi_pass` `fastcgi_split_path_info` `return` `rewrite` `try_files` (incl. `@named`) `gzip*` `sub_filter*` `subs_filter` `limit_req` `limit_conn` `proxy_cache` `proxy_cache_valid` `proxy_set_header` `proxy_cookie_path` `proxy_redirect` `proxy_hide_header` `proxy_pass_header` `client_max_body_size` `add_header` `allow`/`deny` `auth_basic`/`auth_basic_user_file` `autoindex` `expires` `proxy_connect_timeout`/`proxy_read_timeout` `proxy_buffering`/`proxy_buffers`/`proxy_max_temp_file_size` `proxy_intercept_errors` `fastcgi_*` |
| upstream | `server` (`host:port`, or `unix:/path` for FastCGI; with `weight=` `max_fails=` `fail_timeout=` `backup` `down`) `least_conn` `ip_hash` |
| stream | `upstream` `server` |
| stream server | `listen` (with `udp`) `proxy_pass` `proxy_timeout` `proxy_connect_timeout` `proxy_responses` |

`http` / `server` also accept `add_header` `allow`/`deny` `auth_basic*`
`autoindex` `map` and the timeout directives (nearest scope wins).

`proxy_pass` accepts variables, including the captures `$1`-`$9` and `(?<name>...)`
of a regex `server_name`, `location`, `rewrite` or `map`; no `resolver` is needed. See
[`proxy_pass` with variables](#nginx-aligned-semantics).

`http` / `server` / `location` accept `set_real_ip_from` `real_ip_header`
`real_ip_recursive`; each of the three is inherited on its own.

`gzip*` = `gzip` `gzip_types` `gzip_min_length` `gzip_comp_level` (inherited
across http/server/location).

`sub_filter*` = `sub_filter` (YAML `sub_filters`) `sub_filter_once`
`sub_filter_types` `sub_filter_last_modified`; `subs_filter` is the variant with
flags. See [replacing text in responses](#replacing-text-in-responses).

`fastcgi_*` = `fastcgi_index` `fastcgi_param` (YAML `fastcgi_params`)
`fastcgi_connect_timeout` `fastcgi_send_timeout` `fastcgi_read_timeout`
`fastcgi_buffering` `fastcgi_buffers` `fastcgi_max_temp_file_size`
`fastcgi_intercept_errors` `fastcgi_hide_header` `fastcgi_pass_header`
`fastcgi_keep_conn` `fastcgi_cache` `fastcgi_cache_valid` (inherited across
http/server/location). `fastcgi_buffer_size` `fastcgi_busy_buffers_size`
`fastcgi_temp_file_write_size` and `fastcgi_request_buffering` are accepted and
have no effect. In YAML, `fastcgi_cache` uses the zones of `cache_paths`.

## Runtime logs

By default (when the config sets no explicit `access_log` / `error_log`), crest
splits runtime logs three ways into a `log/` directory **next to the executable**:

| File | Contents |
|---|---|
| `log/success.log` | Successful requests (HTTP status < 400) |
| `log/error.log` | Failed requests (status ≥ 400) |
| `log/console.log` | Process messages (start / reload / stop) and runtime errors, also echoed to the terminal |

Note: `error.log` here records **failed HTTP requests**; process-level errors
(nginx's `error_log`) go to `console.log`.

- The directory is based on the **executable's location**, not the working
  directory — `log/` is created wherever the binary runs.
- If the config sets `access_log` / `error_log` explicitly, that wins and no
  split happens — except for `error_log: stderr` (and `/dev/stderr`), which is
  routed through the same tee as the default so runtime errors still land in
  `console.log`. Writing to a detached process's bare stderr would throw them
  away, which is exactly when you need them.
- The `listening on` line in `console.log` is info level and filtered out by the
  default `error` level; set `error_log.level` to `info` to see it.
- **Built-in log rotation**: all file logs — the default `log/success.log`,
  `log/error.log`, `log/console.log` as well as explicit `access_log` /
  `error_log` file paths — rotate automatically by default (**50 MiB** / **10
  backups** / **30 days**). Adjust at top level (`log_rotate max_size=50m
  max_backups=10 max_age=30d;` in nginx syntax, or `log_rotate: {max_size: 50m,
  max_backups: 10, max_age: 30d}` in YAML), or disable built-in rotation with
  `log_rotate off;` / `log_rotate: {off: true}`.
- `crest -s reopen` reopens `console.log` together with `access_log` and
  `error_log` (for external `logrotate` workflows).

## Ops commands

Like `nginx -s`. `-c` may be omitted whenever the config is discoverable — the
same probe the no-argument start uses, so running these from the config's own
directory needs no path:

```sh
crest -s reload   # hot reload: switches only if the new config validates and binds
crest -s reopen   # reopen log files (for external logrotate)
crest -s status   # show runtime status
crest -s stop     # graceful stop
crest -s ui       # open the browser admin console

crest -s reload -c /etc/crest/crest.yml   # or point at one explicitly
```

The control file is `<conf>.ctl`, so `-c` must name the *same* config the
running instance was started with.

The token-protected control channel exposes JSON `/healthz` and `/readyz`, plus
the compatible text `/status`. Send `Accept: application/json` or use
`/status?format=json` for structured status data.

## Install as a system service

Service commands are available starting with v1.1.0. Earlier v1.0.0 archives
do not include them.

Place the executable and configuration in their permanent locations first.
Linux uses **systemd**; Windows uses the native **Service Control Manager**
(including the separate Win7 build). No NSSM or external service wrapper is needed.
The fixed service name is `crest`; the default account is root on Linux and
LocalSystem on Windows. Keep the installation directory accessible only to administrators and the service
account: the control file and console log contain the admin token.

Linux (systemd):

```sh
sudo ./crest install                       # register and enable at boot
sudo ./crest start                         # start now
sudo ./crest install -c /etc/crest/crest.yml --start   # install and start
./crest status
sudo ./crest restart
sudo ./crest stop
sudo ./crest uninstall                     # stop, disable and unregister
```

Windows, in an Administrator PowerShell:

```powershell
.\crest.exe install                         # register, automatic startup
.\crest.exe start
.\crest.exe install -c "C:\Tools\crest\crest.yml" --start
.\crest.exe status
.\crest.exe restart
.\crest.exe stop
.\crest.exe uninstall
# With Win7, substitute crest-win7-amd64.exe (64-bit) or crest-win7-386.exe (32-bit).
```

Use either `install` followed by `start`, or `install --start`; repeated installs
are refused to avoid overwriting an existing registration. `install --dry-run`
prints the planned executable/configuration paths without changing the system.
Omitting `-c` uses the usual config discovery; installation records **absolute
paths**, so service startup does not depend on the terminal's working directory.
Service registration does not copy the executable or inherit the installing
terminal's environment variables. The working directory is the config directory; relative paths inside configs
continue resolving there. Do not move the executable/configuration after install;
uninstall and reinstall to change the registered paths.

`install` validates config syntax but does not bind ports. Startup failures such
as occupied ports are reported to the service manager. Logs stay in `log/` next
to the executable; service mode suppresses `ui.open`. `crest -s reload -c ...`
remains available, and systemd also supports `systemctl reload crest`.
`status` queries the OS service; `-s status` queries crest's runtime control API.
Uninstalling leaves the executable, configuration, logs and application files in
place. Service registration is not implemented on macOS or non-systemd Linux.

## Self-upgrade

`crest upgrade` replaces the running binary with a release from
[GitHub Releases](https://github.com/xy-xxy/crest/releases) and restarts the
system service if it is running. Use `sudo` or an Administrator terminal when
the installation directory or the service requires it. v1.5.0 and earlier do not
have this command: replace those by hand once, and note that downgrading to one
of them removes it again.

```sh
crest upgrade --check             # compare versions only; changes nothing
sudo crest upgrade                # install the latest release
sudo crest upgrade --version 1.5.0          # a specific release (v1.5.0 works too)
sudo crest upgrade --version 1.4.2 --force  # downgrade, or reinstall the same version
sudo crest upgrade --no-restart   # replace the binary, restart later with 'crest restart'
sudo crest upgrade -c /etc/crest/crest.yml  # config the new version must accept
```

Nothing is replaced until the new binary has passed every check:

1. Its size and SHA-256 match the release's `SHA256SUMS.txt`. A release without
   that file, or without an entry for the binary, is refused.
2. It starts on this machine and reports the expected version (`-v`).
3. It accepts your configuration (`-t`): the `-c` file if given, otherwise the
   one the system service is registered with, otherwise the usual config
   discovery. Without any configuration file this step is skipped.

The previous binary is kept next to the new one as `<executable>.bak` (on
Windows `<executable>.bak.<version>-<time>` if the `.bak` is still running). If
the service does not restart with the new version, the previous binary is put
back and the service started again; the command then exits with an error.

- Prebuilt binaries exist for Linux amd64/arm64 and Windows amd64/386. On other
  platforms only `--check` works; build from source to upgrade.
- On 64-bit Windows, a Win7 build and any Windows before 10 get
  `crest-win7-amd64.exe`; everything else gets `crest.exe`.
- A crest that is not running as the system service (foreground, double-click,
  another supervisor) keeps running the old version until you restart it. A
  service registered with a different executable is not restarted either.
- `HTTPS_PROXY` / `NO_PROXY` are honored. `sudo` may drop them; use `sudo -E`.
- On Linux, file capabilities (`setcap`) are not carried over to the new binary.

## Admin console

The admin console **runs inside the crest server process** (it is the control
channel). Two ways to open it:

1. `crest -s ui -c <conf>` — open the browser any time (works with the default
   random port + random token)
2. Pin the address in the config so it is ready at startup (bookmarkable,
   optional auto-open):

```yaml
ui:
  listen: 127.0.0.1:8899   # fixed admin port (random by default)
  token: my-secret          # fixed access token (random per start by default)
  open: true                # auto-open the browser on startup
  allow: [127.0.0.1, 192.168.0.0/16]  # IP allow list; only needed when bound to 0.0.0.0
```

The admin URL is printed to the terminal and `console.log` at startup. Changes to
the `ui` section require a full restart (reload does not rebuild the control
channel — crest warns you if you reload after changing it). Keep `listen` on
`127.0.0.1`; binding a non-loopback address makes the console reachable from the
network — add an `allow` list, or crest warns.

Features:

- **Request stats**: total / 2xx / 3xx / 4xx / 5xx, live, with per-port filter
- **One-click actions**: reload config, reopen logs, graceful stop
- **Log viewer**: tail 200 lines of success.log / error.log / console.log,
  auto-refresh, line numbers, and a **clear** button for the log on screen
  (truncates in place, so the running server keeps writing to it)
- **In-browser config editor**: VS Code-style syntax highlighting; runs a
  same-directory build-level dry-run before saving (relative paths and `include`
  globs resolve against the main config directory, and a bad config is rejected
  with 400 without touching disk); atomically replaces the main config file and
  writes timestamped backups `<conf>.bak.<timestamp>` (retaining the latest 10);
  when `include` is used, displays the list of included sub-files while editing
  only the main config file; one-click "save & reload"; a config help drawer
  with a full annotated example

The page is a single self-contained HTML file (no external assets), light/dark
theme aware, and works on Windows / Linux.

## Linux deployment

Pure Go, no cgo — cross-compile to a dependency-free static binary (runs on any
distro, or a `scratch` container):

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o dist/crest ./cmd/crest
# arm64: GOARCH=arm64
```

Or build all targets at once with `./build.sh` (Windows with icon + Linux
amd64/arm64).

On Linux: binding ports 80/443 needs root or
`setcap 'cap_net_bind_service=+ep' crest`; log rotation works with standard
logrotate (`mv` + `crest -s reopen`) with none of Windows' file-locking limits.

The control channel: the main process opens a token-guarded port on 127.0.0.1 and
writes its address to `<conf>.ctl` (mode 0600), which the `-s` commands read —
Windows has no SIGHUP, so this approach is consistent across platforms.

Reload starts the new instance before retiring the old one. Listen addresses
present in both configs (HTTP, stream TCP and UDP) keep their bound sockets,
handed over inside the process, so no connection is refused during a reload.
Addresses that are new in the config are bound first; if one fails (for
example, the port is occupied), the reload is rejected with an error and the
running configuration keeps serving. The old instance stops accepting at once
and finishes in-flight requests in the background for up to 5s; reload does not
wait for them. It then closes its idle upstream keep-alive connections. Established stream TCP connections and UDP sessions stay on their
original upstream until they end.

Unchanged zones keep their state across a reload, as in nginx: the
`proxy_cache` index and files, `limit_req` buckets (a changed `rate` applies to
the existing buckets) and `limit_conn` counts, which also include requests the
old instance is still finishing. A zone whose key or cache directory changed
starts empty (nginx rejects that reload instead). Passive upstream health
(`max_fails` marks) starts fresh, as it does with nginx's per-worker state. `80`, `*:80` and `0.0.0.0:80` count as the
same address; hostnames are compared as written, so changing `localhost:80` to
`127.0.0.1:80` is rejected while the old socket holds the port.

## nginx-aligned semantics

- **location matching**: `=` exact → `^~` prefix short-circuit → `~`/`~*` regex
  in config order → longest plain prefix. Locations are compared with the decoded,
  normalized path: `\` counts as `/`, repeated slashes merge, `.` and `..` are
  resolved and a trailing slash is kept, so `//admin/x`, `/%5Cadmin/x` and
  `/a/../admin/x` all match `location /admin/`. A prefix or `=`
  location written with `//` or `\` therefore never matches. `rewrite` patterns,
  `$uri` and the access log still see the path as sent
- **server_name matching**: exact → `*.example.com` (longest) → `www.*` (longest)
  → `~regex` → default server. A regex ignores case
- **root vs alias**: `root` appends the full URI, `alias` replaces the location prefix
- **proxy_pass**: with a URI it replaces the location prefix (`/api/x` +
  `http://b/v1/` → `/v1/x`); without one it passes the original URI through.
  Either way a path with a `..` segment is sent normalized, so the upstream
  cannot resolve it to something outside the matched location;
  default `Host: $proxy_host`, and injects `X-Real-IP` / `X-Forwarded-For` /
  `X-Forwarded-Proto`
- **proxy_pass with variables**: the target is worked out for each request, in
  nginx syntax and YAML alike. Names are looked up by the system's resolver, so
  there is no `resolver` directive to configure.

  ```nginx
  # one location for eight services
  location ~ ^/svc([1-8])(/.*)?$ { proxy_pass https://node$1.example.com$2; }

  # one server for all tenants: acme.gw.example.com -> acme.internal.example.com
  server {
      server_name ~^(?<tenant>[^.]+)\.gw\.example\.com$;
      location / { proxy_pass https://$tenant.internal.example.com; }
  }

  # a map picks the backend: an upstream, or an address
  map $host $backend { default web; ~^api-(\d+)\. 10.0.0.$1:8080; }
  location / { proxy_pass http://$backend; }
  ```

  - A host without a port that names an `upstream` is balanced over it, with
    failover.
  - HTTPS sends the expanded name as SNI and `Host`, and `proxy_ssl_verify on` checks
    the certificate against it. For an `upstream`, with or without variables, that is
    the name of the upstream, as in nginx, not the address of a member.
  - Without a URI, the client's own path and arguments are passed on. That is also
    the case when the URI is only a variable and it is empty: `/svc3` above
    arrives as `/svc3`, as in nginx. Use `^/svc([1-8])(?:/(.*))?$` with
    `https://node$1.example.com/$2` to always remove the prefix.
  - A URI with variables replaces the path. The arguments are kept, unless the URL
    says something about them itself: `/$2$is_args$args`, `/$2?tenant=$1`, or
    `/$2?` to drop them. (nginx drops them for a plain `/$2`.)
  - A URI without variables replaces the location prefix, as it does when the host
    is fixed: `location /api/ { proxy_pass http://$backend/v2/; }` sends `/api/x`
    as `/v2/x`. (nginx would send `/v2/` for every request.)
  - A client cannot leave the host you wrote around a variable. Values are put into
    the scheme, host, path and arguments separately; a host with any other
    character than those of a name, address and port, or a scheme other than
    `http` and `https`, is answered with 502 and logged. In the path and
    arguments, `#`, `?`, spaces and the like are encoded. A variable behind the
    last fixed part of a host (`example.com$2`) must begin with `/` or be empty;
    only the last name or number may be completed (`node$1`, `10.0.0.1$1`), unless
    it has the form of a top-level domain (a dot and two letters or more: `.com`,
    `.local`). A port may be completed by the one variable right behind it, if there
    is none in front of it: `127.0.0.1:900$1`, but not `node$1.example.com:80$2`.
    Where nothing fixed follows a variable, as in `http://$1`, the client does choose
    the host: capture no more than you need, or use a `map`
  - Only a `"scheme://host"` with variables in it is accepted, not a variable
    for the whole URL. `-t` reports what cannot become a valid URL
- **real client IP**: behind a load balancer or CDN, `set_real_ip_from` lists the
  trusted proxies (IP or CIDR; default none, so nothing is trusted) and
  `real_ip_header` names the header they set (default `X-Real-IP`). The client
  address is then replaced for the whole request: access log, `allow`/`deny`,
  `limit_req`/`limit_conn` keys, `ip_hash`, `$remote_addr`, and the `X-Real-IP` /
  `X-Forwarded-For` sent upstream. With several proxies in front, use
  `real_ip_header X-Forwarded-For` and `real_ip_recursive on`: the last address
  that is not a trusted proxy is the client. `$realip_remote_addr` and
  `$realip_remote_port` keep the connection's own address. Trust only proxies
  that set or append the header themselves — a trusted `0.0.0.0/0` lets every
  client choose its address. Differences from nginx: hostnames and `unix:` are
  not accepted as trusted proxies (a hostname is an error, `unix:` a warning),
  `proxy_protocol` is not supported (nginx syntax warns and replaces nothing,
  YAML rejects it), and an IPv4-mapped IPv6 address becomes plain IPv4 (as a
  trusted proxy it is an error: write the IPv4 form)
- **proxy_buffering**: on by default, like nginx — the upstream response is
  read at full speed into a buffer (memory up to `proxy_buffers` count × size,
  then a temp file capped by `proxy_max_temp_file_size`) so the backend
  connection is released without waiting for a slow client. Two deliberate
  differences: the buffer is forwarded as soon as bytes arrive rather than
  once a buffer fills, so SSE and other incremental responses keep their
  latency with buffering left on; and the temp file is written on its own
  goroutine, keeping disk latency off the upstream's critical path. Set
  `proxy_buffering off` to stream straight through, or
  `proxy_max_temp_file_size 0` to keep the buffer in memory only
- **upstream**: smooth weighted round-robin (nginx's algorithm); connection
  failure fails over to the next backend and takes the failed one out for 10s
  (default `fail_timeout`)
- **access_log**: built-in `combined` format; custom `log_format` (supports
  `$remote_addr` `$request` `$status` `$body_bytes_sent` `$http_referer`
  `$http_user_agent` `$host` `$request_time` `$upstream_addr` …); path can be
  `stdout` / `stderr` / a file
- **variables**: `$uri` `$request_uri` `$args` `$is_args` `$host` `$scheme`
  `$remote_addr` `$request_method` `$http_*` `$arg_*` `$cookie_*` etc. in
  `return`/`rewrite`/`try_files`; `${name}` form also works
- **captures**: `$1`-`$9` hold the groups of the last regex that matched, in the
  order `server_name`, server `rewrite`, `location`, location `rewrite`. Named
  groups, `(?<name>...)` or `(?P<name>...)`, stay available as `$name` next to those of
  later matches; one named like a `map` or built-in variable is ignored, and so is any
  name that begins with `http_`, `arg_` or `cookie_`. A location without a regex leaves
  `$1` as it is, so a `server_name` capture can be used in `location /`; the groups
  of a regex location do not replace it there after an internal redirect. `$1` is always
  one digit: `$1_api` and `$12` are `$1` followed by text. Regular expressions
  are Go's (RE2): no lookaround or backreferences
- **FastCGI variables**: `$document_root` `$realpath_root` `$request_filename`
  `$fastcgi_script_name` `$fastcgi_path_info` `$https` `$content_type`
  `$content_length` `$remote_port` `$remote_user` `$server_name` `$server_addr`
  `$server_port`
- **rewrite**: `last`/`break`/`redirect`/`permanent` flags, `$1`-`$9` captures,
  the `?` query-merge / trailing-`?` drop behavior matches nginx; `last` re-runs
  location matching (bounded to 10 cycles). Only a `?` you write starts the query
  string: one that a client sends as `%3F` stays in the path, and captured text is
  encoded where it is put into the query string or a redirect
- **try_files**: `try_files $uri $uri/ /fallback;`, last item is an internal
  redirect or a `=404`-style status — ready for SPAs. The redirect may carry its
  own query string (`/index.php?$query_string`), which replaces the request's.
  `$uri/` matching a directory requested without its slash redirects to it (301).
  As in nginx, the location's own access rules, `auth_basic`, body size and limits
  apply before `try_files`, and a redirected request holds its `limit_conn` slot
  until it has been answered. A file found under another name is served by the same
  location, with two exceptions that nginx does not make. If its URI belongs to a
  location with `fastcgi_pass` (or `return`, or `proxy_pass` other than in
  `location /`), it is answered there, so `try_files $uri $uri.php =404` runs the
  script instead of sending its source. The same goes for a location with its own
  `allow`/`deny`, `auth_basic` or `valid_referers`, so `try_files $uri $uri.bak =404`
  does not get around `location ~ \.bak$ { deny all; }`
- **index**: a request for a directory is redirected internally to its index
  file, so `index index.php` runs the script in the location for `.php` files.
  The directory's own access rules, `auth_basic` and limits apply first. A file
  requested with a trailing slash (`/a.php/`) is a 404
- **fastcgi_pass**: `host:port`, `unix:/path` or an upstream name, optionally
  after `fastcgi://`; variables are not supported. Upstreams balance and fail
  over as for `proxy_pass`; a POST or PATCH is only sent to a second backend if
  the first cannot have received it. An unreachable backend, a broken response or
  a rejected request is a 502, a timeout (60s each by default) a 504. What PHP
  writes to stderr goes to `error_log`, at most 64 KiB per request
- **fastcgi_param**: on top of the defaults every request header is sent as
  `HTTP_*`, except `Proxy` (httpoxy) and, as in nginx, names with characters other
  than letters, digits and `-`. Three differences from nginx: parameters of
  several scopes are merged by name, where nginx drops the outer ones as soon as
  an inner scope has any; `REMOTE_USER` is empty unless `auth_basic` has checked
  it, in this location or in the one that `index` or `try_files` redirected from
  (set `fastcgi_param REMOTE_USER $remote_user` to send it anyway); and
  `SERVER_SOFTWARE` is `crest`, so set `fastcgi_param SERVER_SOFTWARE nginx` if
  an application such as WordPress looks for nginx to enable permalinks
- **fastcgi_split_path_info**: a regex with two captures, the script and the path
  info; `-t` rejects one with fewer. `try_files $fastcgi_script_name =404` keeps
  `$fastcgi_path_info`. The `set $path_info …` line of Debian's
  `fastcgi-php.conf` is ignored, so for URLs like `/index.php/users` write
  `fastcgi_param PATH_INFO $fastcgi_path_info`
- **fastcgi_keep_conn**: off by default. When on, up to 8 idle connections per
  backend (upstream `keepalive` overrides it) are kept for 60s. An idle connection
  occupies a php-fpm worker, so none is kept while other requests are waiting for
  one. A connection that php-fpm has closed is replaced without counting against
  `max_fails`. A POST, PATCH or upload is not sent twice if PHP may have received
  it; to make that rare, it waits 1 ms on a reused connection to see that it stays
  open
- **fastcgi_cache**: works like `proxy_cache`, except that the original request
  URI is part of the key, because a front controller serves every page as
  `/index.php`. `fastcgi_cache_key`, `fastcgi_cache_bypass` and `fastcgi_no_cache`
  are not supported: do not cache pages that depend on a login cookie
- **fastcgi_intercept_errors**: like `proxy_intercept_errors`, off by default
- **`.php` and case**: on Windows and macOS, where `/a.PHP` opens `a.php`, regex
  locations ignore case in every server that uses `fastcgi_pass`, also if only in
  a `@named` location, as in nginx
- **HTTPS**: `listen 443 ssl` + `ssl_certificate`/`ssl_certificate_key`, certs
  chosen by SNI on `server_name`; the standard library negotiates **HTTP/2**
  automatically. TLS 1.2 minimum by default (`ssl_protocols` to override).
  Declaring both plain and `ssl` `listen` entries on the same port (in one
  `server` block or across separate `server` blocks, e.g.
  `listen: [8080, "8080 ssl"]` or `listen 8080; listen 8080 ssl;`) automatically
  serves **HTTP and HTTPS on that single port** via first-byte TLS detection,
  with plain HTTP and SSL virtual hosts isolated by protocol
- **gzip**: filtered by Content-Type (`text/html` always), `gzip_min_length`
  threshold, 206 / already-encoded responses skipped
- **connection acceptance**: each HTTP listener has a bounded 512-connection
  accept queue to absorb short bursts before HTTP/TLS initialization. This is
  separate from active-request limits and requires OS socket/file-descriptor
  headroom.
- **upstream connections**: defaults to 512 idle connections per backend host
  (explicit upstream `keepalive` overrides it). Each proxy transport admits at
  most 16 concurrent TCP connection attempts; waiting respects request
  cancellation and `proxy_connect_timeout`. Established streams are unaffected.
- **load balancing**: smooth weighted round-robin default; `least_conn` (by
  active/weight ratio); `ip_hash` (client sticks to one backend, fails over)
- **limit_req**: nginx's leaky-bucket (`rate=Nr/s|r/m`, `burst=`, `nodelay`),
  503 over the limit, queued requests released at the rate
- **limit_conn**: per-key concurrency count, 503 over the limit. A request that
  `index` or `try_files` redirects counts once per zone, for both kinds of limit;
  if the locations use different zones, all of them apply
- **proxy_cache**: disk store + in-memory index; TTL priority is upstream
  `Cache-Control`/`Expires` > `proxy_cache_valid`; `no-store`/`no-cache`/`private`/
  `Set-Cookie`/`Authorization` requests are not cached; of several `Cache-Control`
  lines the most restrictive applies; responses carry
  `X-Cache-Status: HIT|MISS|BYPASS` (`BYPASS` means the recording budget is full).
  Each client `Host` has entries of its own. A request with `Range` goes to the
  backend past the cache, and a 206 is never stored.
  Kept across reloads, cold after a restart (index not persisted), and
  `Vary` selects independent variants by request header. GET and HEAD share
  entries, only GET populates them, and `Vary: *` is never cached.
- **stream (L4)**: TCP and UDP proxying with upstream load balancing and
  failover; UDP keeps a session per client address, `proxy_responses` controls
  early session teardown
- **error_page**: intercepts crest-generated errors (404/502/503 …), internally
  redirects to a custom page keeping the original status. A status without an
  `error_page`, or whose page is missing, gets crest's built-in HTML error page
  (self-contained, light/dark, signed according to `server_tokens`). A `return`
  with its own text, such as `return 403 "text"`, is sent as written
- **proxy_intercept_errors**: off by default, so an upstream's 4xx/5xx passes
  through untouched and a backend's JSON error is never replaced with HTML. When
  on (http, server or location; nearest scope wins), an upstream status of 400 or
  above, including one replayed from `proxy_cache`, is replaced by the matching
  `error_page` or the built-in page, and the upstream's headers are dropped
  except `WWW-Authenticate` on a 401. Unlike nginx, a code without an
  `error_page` is replaced too, and an upstream 3xx is never intercepted
- **client_max_body_size**: 413 over the limit, enforced while reading chunked bodies
- **add_header**: supports `always`; nginx nearest-scope override (a location's
  own headers shadow server/http)
- **allow / deny**: IP / CIDR / `all` access control, first match wins
- **Actuator protection**: HTTP listeners automatically return `403 Forbidden`
  for decoded request paths matching `(?i)(^|/)actuator([/;]|$)`, as sent or
  normalized as for location matching (`/%5Cactuator/env`), without an extra
  location rule. It applies to every method and virtual host, before
  location selection, and is checked again after internal URI changes.
  Exact/priority locations and custom error pages cannot override the denial;
  denied requests still count in statistics and access logs. `/actuators` and
  query parameters containing `actuator` are unaffected. This also covers HTTPS
  terminated by crest, but not `stream` TCP/UDP or HTTPS passthrough, where crest
  cannot inspect the HTTP path. Custom backend management paths still require
  their own access controls. Set `block_actuator: false` under `http` to disable
  the built-in check globally, or under an individual server to override that
  site's setting. The default is `true`; a server inherits from `http` unless
  explicitly set. In nginx syntax, use the crest-specific `block_actuator off;`
  or `block_actuator on;` at http/server scope. Existing manual deny/return rules
  are unaffected, so remove a manual actuator 403 rule as well if access is
  intended. Config changes take effect on reload; older binaries need upgrading
  before they recognize this setting.
- **auth_basic**: HTTP Basic auth, htpasswd supports bcrypt / Apache-MD5
  (`$apr1$`) / SHA1 / plaintext
- **autoindex**: directory listing (nginx-style HTML)
- **named location `@name`**: with `try_files $uri @backend` for "static first,
  fall back to proxy"
- **map + `$upstream_addr`**: variable system extended with mapped variables and
  the served backend address, usable in `log_format`. A value can contain
  variables; behind a regex, also its captures, which are only visible there and do
  not replace the request's `$1` (in nginx they do). The first matching regex wins, in YAML as well
- **upstream health**: `max_fails` / `fail_timeout` sliding-window failure count,
  `backup` nodes, `down` manual removal, counter reset on success
- **proxy_redirect / proxy_hide_header / proxy_pass_header**: rewrite the upstream
  `Location` header and control which response headers pass through
- **expires**: `Cache-Control` + `Expires` headers (duration / `off` / `epoch` /
  `max` / negative no-cache)
- **server_tokens**: whether the `Server` header exposes the version
- **string escapes**: like nginx, every argument (quoted or not) resolves
  `\"` `\'` `\\` to the character and `\n` `\t` `\r` to newline, tab and
  carriage return, so `return 200 "ok\n";` ends with a newline and
  `log_format tsv '$status\t$uri';` writes tab-separated fields. Other
  backslashes (regex `\d`, `\.`) are kept. One deliberate difference: the path
  directives `root`, `alias`, `access_log`, `error_log`, `ssl_certificate`,
  `ssl_certificate_key`, `auth_basic_user_file`, `proxy_cache_path`,
  `fastcgi_cache_path`, `fastcgi_pass`, an upstream's `server`, `include` and `pid`
  keep backslashes as written, so Windows paths like `C:\nginx\html` work
  (nginx itself would turn their `\n` into a newline). A quoted path that ends
  in a backslash needs it doubled (`"C:\web\\"`), because `\"` escapes the
  closing quote
- Unknown directives are warned and ignored, so a real nginx.conf mostly runs
  as-is

## Replacing text in responses

`sub_filter` replaces text in response bodies, whether they come from a proxied
backend, PHP or a file. It takes fixed text as in nginx, and also regular expressions:

```nginx
location / {
    proxy_pass http://app;
    sub_filter 'http://internal.local' 'https://$host';               # fixed text, any case
    sub_filter 'https?://([a-z0-9-]+)\.inner\.local' 'https://$1.$host' regex;
    sub_filter '</head>' '<script src="/stats.js"></script></head>' exact;
    subs_filter '\bv(?<ver>\d+)\b' 'version $ver' ri;                # nginx substitutions module
    sub_filter_once off;                                              # default on
    sub_filter_types text/css application/javascript;                 # besides text/html
}
```

```yaml
- path: /
  proxy_pass: http://app
  sub_filters:                      # a list, or a single {from, to}
    - {from: "http://internal.local", to: "https://$host"}
    - {from: 'https?://([a-z0-9-]+)\.inner\.local', to: "https://$1.$host", regex: true}
    - {from: "</head>", to: '<script src="/stats.js"></script></head>', match: exact}
    - {from: '\bv(?<ver>\d+)\b', to: "version $ver", match: regex_i, once: false}
  sub_filter_once: false
  sub_filter_types: [text/css, application/javascript]
```

| Kind | `sub_filter` | `subs_filter` flags | YAML |
|---|---|---|---|
| fixed text, any case | no flag | `i` | default, or `match: sub_i` |
| fixed text, exact case | `exact` (or `case_sensitive`) | none | `match: exact`, or `case_insensitive: false` |
| regular expression | `regex` | `r` | `regex: true`, or `match: regex` |
| regular expression, any case | `regex_i` | `ri` | `match: regex_i`, or `regex: true` with `case_insensitive: true` |

- **Once or all**: `sub_filter_once` applies to every rule without a setting of its
  own. `subs_filter` replaces all occurrences unless it has the flag `o`; `g` is the
  default. In YAML, `once` sets it for one rule.
- **Order**: rules apply one after another, each to the result of the one before.
  A rule does not search its own replacements again.
- **Inheritance**: http → server → location. A scope with a rule of its own drops
  all outer rules, `sub_filter` and `subs_filter` alike. The other three
  settings are inherited one by one.
- **Variables** work in the replacement, not in the pattern. With fixed text,
  `$1` is a capture of the request (`server_name`, `location`, `rewrite`). With a
  regular expression, `$1`-`$9` and named groups are those of its own match, and
  every other name is a request variable. Values are inserted as they are:
  do not put `$arg_*`, `$uri` and other text the client chooses into HTML.
- **Types**: `text/html` always, plus `sub_filter_types` (`*` = every type); there is
  no `subs_filter_types`. "Any case" means ASCII letters for fixed text, as in nginx,
  and all letters for a regular expression.
- **Compression**: compressed text cannot be searched. While a location has a rule,
  the backend therefore gets no `Accept-Encoding` (`HTTP_ACCEPT_ENCODING` for PHP), and
  `gzip on` compresses the result for the client. With a `proxy_set_header
  Accept-Encoding` of your own, that one is sent. A response that is compressed all
  the same, such as a `gzip_static` file, is not changed.
- **Cache**: `proxy_cache` and `fastcgi_cache` keep the original; each hit is
  replaced anew, so the result may depend on `$host`. Entries a backend compressed
  before the first rule was added stay unchanged until they expire.
- **Headers**: a response that is searched loses `Content-Length`, `Accept-Ranges`,
  `ETag` and, unless `sub_filter_last_modified on`, `Last-Modified`.
- **Ranges**: a location with a rule ignores `Range` and `If-Range` and always answers
  with the whole response, whatever its type, since a part of the original would
  get around the replacement. Serve large downloads and videos from another location.
- **Left alone**: 204 and 304 responses, a 206 that a backend sends unasked, WebSocket
  connections, and crest's built-in error pages.
- **Memory**: fixed text is replaced while the response streams through, whatever
  its size. If any rule is a regular expression, the response is held back until
  it is complete, at most 10 MiB. A larger one is sent unchanged and logged as a
  warning, and so is an event stream (`text/event-stream`), which has no end. With `*`
  as a type, keep other endless streams out of such a location.

## Limitations and roadmap

A buffered response uses a per-request memory budget from `proxy_buffers`;
the spooler allows up to twice that budget while handing data to disk, plus
in-flight chunks. Size this deliberately for concurrent large downloads, or
turn buffering off for that location. Cache misses can record at most four
responses across the process (8 MiB body limit each); additional misses stream
uncached. `no-store`, `Vary: *`, HEAD misses and SSE also stream directly.

`GOMEMLIMIT` is a soft Go runtime target, not a hard process RSS limit. Use
`limit_conn` to bound active requests when memory is tight; excess requests
receive 503. Idle sockets, TLS/gzip state, headers, the OS and disk space need
separate headroom. See [the reproducible performance report](docs/performance.md)
for tested workloads and the connection-burst limit; it is not a guarantee for
arbitrary concurrency, payloads or deployment hardware.

Single-process, multi-goroutine model — no master/worker. Requests with a body
are not retried on upstream failure (the body may already be consumed); for
FastCGI see `fastcgi_pass` above. `unix:` backends work with FastCGI only. Single
cached object capped at 8MB (larger ones pass through uncached).

- **TODO**: `proxy_cache` index persistence, TLS termination for stream

## Build

```sh
go build -o dist/crest ./cmd/crest   # native host build
./build.sh                          # Windows amd64 + Linux amd64/arm64 + Win7 amd64/386,
                                    # built with -trimpath so no absolute source
                                    # paths from the build machine get embedded

# regenerate the icon (ico for the exe + png for this README)
go run ./tools/genicon -o cmd/crest/crest.ico -syso cmd/crest/rsrc_windows_amd64.syso \
    -png crest.png -png-size 200
go run ./tools/genicon -o cmd/crest/crest.ico -arch 386 \
    -syso cmd/crest/rsrc_windows_386.syso
```

Every `./build.sh` run includes both Windows 7 targets: `crest-win7-amd64.exe`
(64-bit) and `crest-win7-386.exe` (32-bit, x86 with SSE2). Each embeds the icon
resource for its architecture and uses a separate Go 1.20.14 SDK.
By default the script uses
`$HOME/.local/share/crest-build/go1.20.14/go`; set
`WIN7_GOROOT=/path/to/go1.20.14 ./build.sh` to use another installation.
The other three targets continue using `go` from PATH. No global SDK settings
are changed; a missing or incorrect Win7 SDK stops the script before building.
Build outputs default to `dist/`. Use `OUTPUT_DIR=dist/v1.8.0 ./build.sh` for
a versioned directory. Download packaged binaries from
[GitHub Releases](https://github.com/xy-xxy/crest/releases); release binaries
and checksums are no longer tracked at the repository root.

## Layout

```
cmd/crest/            entry point (-c/-t/-v/-s, graceful shutdown), admin console
internal/config/     nginx.conf lexer/parser → AST → typed config; YAML loader
internal/server/     listen aggregation, vhost & location matching, access logs
internal/handler/    static files (root/alias/index), reverse proxy (with retry),
                     gzip, cache, response buffering (proxy_buffering)
internal/upstream/   load-balancing pools
internal/logging/    access log (custom formats), leveled error log
internal/{limiter,cache,auth,stream,vars}/  rate limiting, proxy cache, htpasswd, L4 proxy, variables
tools/genicon/       draws the icon and emits both crest.ico and the Windows
                     resource object (no external tool needed)
```

## Tests

```sh
go test ./...
```

Covers: config parsing (quotes/comments/error recovery), location & server_name
matching matrices, weighted round-robin distribution and eviction, config
auto-discovery, and end-to-end (static + proxy + URI replacement + upstream
failover + multiple vhosts + TLS/SNI + rate limiting + cache + admin API).

Regression tests guard the failure modes that were hardest to find: WebSocket
upgrades through every middleware combination and through an upstream pool,
`root`/`alias` path mapping against traversal, HEAD not poisoning `proxy_cache`,
query strings surviving an absolute `rewrite`, `error_page` starting from clean
headers, and `proxy_buffering` releasing the backend ahead of a slow client.
Run them with the race detector too — the buffering path is concurrent:

```sh
go test -race ./...
```

`.github/workflows/ci.yml` runs gofmt, vet and the tests on Linux, macOS and
Windows (with `-race` except on Windows), vets and tests with Go 1.20.14 for the
Win7 targets, and runs `./build.sh` for every release target.
