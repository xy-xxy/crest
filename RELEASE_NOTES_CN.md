# 更新日志

本项目遵循语义化版本。

## v1.8.0 — 2026-12-31

- 新增正则捕获变量（`$1`～`$9` 与命名捕获组）及 `proxy_pass` 动态变量展开支持（双配置前端兼容，无需配置 `resolver`）：
  - 正则 `server_name`、正则 `location`、`rewrite` 与 `map` 全面支持位置捕获 `$1`～`$9`（含 `${1}` 花括号写法，兼容 `log_format`）以及 PCRE 风格命名捕获组 `(?<name>...)` / `(?P<name>...)`；内置请求变量（如 `$host`、`$arg_*`、`$http_*`、`$cookie_*`）与 `map` 变量具备更高优先级，不会被同名正则捕获遮蔽；修复正则 `server_name` 此前整体转小写影响 `\S`/`\D`/`\W` 元字符的问题，并保持 YAML `map` 正则按书写顺序求值。
  - `proxy_pass` 支持请求期动态变量展开（如 `https://node$1.example.com/$2`、`http://127.0.0.1:900$1`、`http://$backend`）：支持动态解析外部/内部域名或动态命中已配置的 `upstream` 负载均衡池；HTTPS 动态目标与 `upstream` 池统一按展开后的逻辑域名（或 `upstream` 名称，与 nginx 默认一致）发送 TLS SNI 并在 `proxy_ssl_verify on` 时校验证书；并发建连上限按实际后端地址隔离。
  - 动态目标防 SSRF 与注入安全加固：对 `scheme`、`host[:port]`、`path` 与 `query` 分段校验并追踪解码变量来源，拦截通过 `%23`（`#`）、`%3F`（`?`）、`%40`（`@`）、顶级域名后缀续接（含字母 TLD、Punycode 与 Unicode 组合字符）或固定端口续接篡改目标主机的请求；修复 `rewrite` 捕获值含 `%3F` 时误截断路径的问题，并在 `upstream` 重试层预检非法/畸形 IDNA `Host` 防止单次异常请求导致连接池节点误熔断；动态代理缓存键按规范化目标隔离且非法目标不命中预热缓存。
- 新增响应体固定子串与正则表达式替换功能（`sub_filter` / `subs_filter`，`http` / `server` / `location` 三层就近继承，`nginx.conf` 与 YAML 均支持）：
  - 支持固定子串（默认忽略 ASCII 大小写，可选 `exact` 精确大小写）与正则表达式（`regex` / `regex_i` 或 `subs_filter` 的 `r`/`i`/`o`/`g` 标志，YAML `sub_filters`）多规则顺序替换，配合 `sub_filter_once`、`sub_filter_types`、`sub_filter_last_modified`。替换内容支持展开请求变量，正则替换同时支持引用响应体自身捕获组 `$1`～`$9` 及命名捕获组。
  - 纯固定子串规则采用流式重叠滑窗替换（跨分块不断词、常数内存开销）；含正则表达式规则采用 Go RE2 线性引擎与 `10 MiB` 有界缓冲（超限响应或 `text/event-stream` SSE 自动记录告警并原样流式透传，防止大响应占满内存）。
  - 自动处理压缩、缓存与 `Range` 协同：配置替换规则的路由自动抑制发往 HTTP 上游的隐式 `Accept-Encoding`（及 FastCGI 的 `HTTP_ACCEPT_ENCODING`），替换明文后可由外层 `gzip` 重新压缩输出；替换位于缓存层外侧，每次缓存 `HIT` 均按当次请求变量动态替换；替换路由自动忽略客户端 `Range` / `If-Range` 以返回完整替换响应，同时禁止共享缓存存储 `206 Partial Content` 分片响应污染后续完整 `GET`。

## v1.7.0 — 2026-12-29

- 新增原生 FastCGI v1 客户端支持，可直接承载 `php-fpm` / `php-cgi` 等 PHP 站点（纯 Go 实现，零新增外部依赖，兼容 Windows 7 32/64 位与 Linux）：
  - `fastcgi_pass` 同时支持 TCP 地址（如 `127.0.0.1:9000`）、Unix 域套接字（`unix:/run/php/php-fpm.sock`）及 `upstream` 负载均衡池（支持连接失败故障转移、`$upstream_addr` 日志记录与 `fastcgi_keep_conn` 长连接复用池，内置跨平台陈旧空闲连接探测重拨与防 worker 占满机制，且严守已送达 `POST` 不重放）。
  - 双配置前端（`nginx.conf` 与 `YAML`）同步支持 `fastcgi_index`、`fastcgi_param`（YAML `fastcgi_params`，支持 `if_not_empty`）、`fastcgi_split_path_info`、`fastcgi_connect_timeout`、`fastcgi_send_timeout`、`fastcgi_read_timeout`、`fastcgi_buffering`、`fastcgi_buffers`、`fastcgi_max_temp_file_size`、`fastcgi_intercept_errors`（联动自定义 `error_page` 与内置 Crest SVG 错误页）、`fastcgi_hide_header`、`fastcgi_pass_header`、`fastcgi_keep_conn`、`fastcgi_cache_path`、`fastcgi_cache`、`fastcgi_cache_valid`。
  - 默认内置完整标准 CGI/PHP 参数（含 `SCRIPT_FILENAME` 等，YAML 配置仅需 `root` 与 `fastcgi_pass` 即可运行 WordPress / Laravel / Symfony 等主流框架）；`nginx.conf` 引用 `include fastcgi_params;` 或 `include fastcgi.conf;`（含 `.default`）且磁盘无本地文件时自动回退内置标准定义（磁盘文件存在时优先读取本地文件）。
  - 补齐 `$document_root`、`$fastcgi_script_name`、`$fastcgi_path_info`、`$https`、`$content_type`、`$content_length`、`$remote_port`、`$server_name`、`$server_addr`、`$server_port` 等变量；自动丢弃客户端 `Proxy` 请求头防范 `httpoxy`（CVE-2016-5385）漏洞，`REMOTE_USER` 仅传递经 `auth_basic` 实际校验通过的身份，`FCGI_STDERR` 输出统一收口至 `error_log`（单请求 64 KiB 截断保护）。
- 对齐 PHP 路由联动与静态/缓存安全边界：
  - 目录 `index`（如 `index index.php index.html`）与 `try_files`（支持 `/index.php?$query_string` 查询串拆分、`try_files $uri $uri.php =404` 候选脚本重匹配、`location ~ \.php$ { try_files $uri =404; }` 及命中受保护静态 `location` 重匹配）均在执行当前目录访问控制与限流后进行内部重定向，防止泄漏 `.php` 源码或绕过目录权限/限流；跨内部重定向同 zone 限流不重复计费且完整保持 `limit_conn` 生命周期。
  - 拦截 `/a.php/` 尾斜杠请求、大小写不敏感文件系统上的 `/index.PHP` 变体（含 `@named` FastCGI 场景）以及 Windows 尾点、尾空格与 NTFS `::$DATA` 数据流路径，防止落入静态文件处理器泄漏源码。
  - 修复共享缓存（`proxy_cache` / `fastcgi_cache`）在多行 `Set-Cookie`（如首行为空、次行有效）或多行 `Cache-Control`（任意行含 `private` / `no-store` / `no-cache` 或最小 `max-age<=0`）下的缓存排除判定，避免会话响应写入共享缓存。

## v1.6.1 — 2026-12-25

- 修复 YAML 配置解析空节点（`null`、`~` 或空列表项 `-`）时的空指针 panic 与空条目静默忽略问题：
  `http.upstreams`、`http.servers`、`server.locations`、`stream.upstreams`、`stream.servers`
  以及 `access`、`add_headers`、`proxy_redirect`、`proxy_cookie_path` 中出现空条目，或同一
  `access` 规则同时配置 `allow` 与 `deny` 时，现均返回指明位置的明确配置错误，防止管理台在
  线编辑校验触发进程崩溃或注释规则后静默放宽访问控制。
- 修复 `location` 路由匹配与默认 `/actuator` 安全拦截前的路径归一化问题：匹配前统一将反斜杠
  `\` 折算为 `/`、合并重复斜杠 `//`、解析 `.` 与 `..` 点段并保留目录尾斜杠语义，防止通过
  `//admin/panel`、`/%5Cadmin/panel`、`/a/../admin/panel` 或 `/%5Cactuator/env`、
  `/%5Cactuator/../public` 等变体路径绕过 `location` 访问控制与 Actuator 默认保护。
- 对齐 `proxy_pass` 与静态目录重定向的路径安全边界：`proxy_pass` 带 URI 时支持剥离经归一化命
  中的前缀，并对含 `..` 段的请求转发归一化路径防止上游解析越出所匹配的 `location`（其余无
  `..` 请求与访问日志仍保持原始请求 URI）；静态目录 `301` 补尾斜杠重定向统一清理前导多斜杠与
  反斜杠（如 `GET //docs` 重定向至 `/docs/` 而非 `//docs/`），消除协议相对 URL 错误跳转风险。

## v1.6.0 — 2026-12-23

- 新增 `crest upgrade` 在线自更新子命令：支持直接从 GitHub Releases 检查并升级自身（支持
  `--check` 仅检查版本、`--version <tag>` 指定版本、`--force` 强制重装或降级、`--no-restart`
  仅替换不重启服务、`-c <path>` 指定预检配置）。
- 自动识别运行平台与 Windows 7 专属构建：`linux/amd64`、`linux/arm64`、`windows/386`
  （`crest-win7-386.exe`）及 `windows/amd64`（若当前程序由 Go 1.20 编译或运行在 Windows 10
  以下内核，自动匹配 `crest-win7-amd64.exe`，避免误装新版 Go 运行时导致 Win7 无法启动）。
- 强制完整性与替换前干跑自检：全程禁止 HTTPS 降级跳转，强制核对 `SHA256SUMS.txt` 声明体积与
  目标二进制 SHA-256 校验和；替换前自动对新二进制执行 `-v` 版本核验与 `-t` 配置干跑校验（优先
  读取已注册系统服务的 `-c` 配置文件，其次默认配置），校验不通过绝不覆盖原程序。
- 跨平台运行中替换、服务自动重启与故障回滚：Linux/Unix 保留原有受限权限（如 `0750`/`0700` 不被
  放宽）并原子替换；Windows 支持在进程运行中将自身移至 `.bak`（旧 `.bak` 被占用时自动退避带时
  间戳备份名）后写入新 `.exe`，兼容杀毒软件短暂锁文件重试。若当前二进制对应的系统服务（`systemd`
  或 Windows 服务）正在运行，默认自动平滑重启生效；重启失败时自动停止并恢复 `.bak` 旧版本重新
  拉起服务（注意：`v1.5.0` 及更早版本尚无此命令，首次升级到 `v1.6.0` 仍需手动替换一次）。

## v1.5.0 — 2026-12-23

- 新增内置 Crest 专属现代卡片风 HTML 错误页：自包含 HTML5 与内联语义化 SVG 线性矢量图标
  （区分 `4xx` 告警与 `5xx` 异常柔和配色，单页约 3.6 KB，零外部网络请求，自适应浅色/深色系统
  主题与移动端窄屏；页脚署名严格遵循 `server_tokens` 控制是否展示版本号）。默认接管 Crest 自身
  产生的错误（路由与静态资源 `403/404/405`、认证 `401`、限流 `503`、请求体超限 `413`、上游不
  可达 `502`、无正文的 `return 4xx/5xx` 等），并完整保留 `WWW-Authenticate`、`Allow` 及
  `add_header ... always` 响应头。用户显式配置的 `error_page` 优先（目标文件缺失时自动回退至内
  置页且保留原错误码）；带显式文本的 `return <code> "text"`、默认 `/actuator` 安全拦截及管理台
  控制通道接口仍保持原有纯文本行为不变。
- 新增 `proxy_intercept_errors` 指令（`http` / `server` / `location` 三层按就近原则继承，
  nginx 语法与 YAML 均支持，默认关闭以保护后端业务接口返回的 JSON 错误）：开启后，上游后端返
  回的 `>= 400` 错误响应也会统一替换为自定义 `error_page` 或内置 Crest 错误页，并自动剥离上游
  `Set-Cookie` 等响应头。
- 自定义 `error_page` 内部重定向现将非 `HEAD` 请求方法转为 `GET`，并剥离 `Range` 与 `If-*`
  条件请求头（与 nginx 一致，修复 `POST` 请求出错跳转静态错误页时返回 `405` 的问题）；
  `try_files` 跳转 `@named` 代理路由时上游错误现按 `proxy_intercept_errors` 控制，不再被默认
  误拦。
- 修复代理、缓冲与缓存边界问题：① 无 `Content-Length` 的 Chunked 请求体超
  `client_max_body_size` 在代理路由上现准确返回 `413`（此前误报 `502` 且会误计入 `upstream`
  节点故障熔断）；② 修复上游发送 `103 Early Hints` 临时响应时干扰 `proxy_buffering` 错误拦截、
  `Server` 响应头、访问日志与状态统计的问题；③ 禁止 `proxy_cache_valid any` 将 Crest 自身产生
  的代理错误（`502` / `413`）写入共享缓存。

## v1.4.2 — 2026-12-17

- 消除 `log/console.log` 重复双写与轮转后旧备份残留写入：当外部守护进程（如配置了
  `StandardError=append:...` 的 systemd 服务、运维 Agent 或命令行重定向）已将
  crest 的 `stderr` 指向 `<程序目录>/log/console.log` 时，启动时通过 `os.SameFile`
  自动跳过向 `os.Stderr` 的重复输出，确保每条控制台日志仅写入一次，且在 `console.log`
  按大小轮转重命名后不再经旧句柄向历史备份文件追加日志。
- 统一接管 Go 标准库 HTTP / 反向代理内部错误日志：业务监听 `http.Server`（如异常
  TLS 握手 `http: TLS handshake error`、HTTP/2 帧错误与 handler panic）、反向代理
  `httputil.ReverseProxy`（如响应头已发出后的 SSE / 大文件流式传输中途断流报错）现已
  按 `error` 级别统一写入配置的 `error_log`（受级别过滤、内置按大小轮转与 `-s reopen`
  管辖，配置独立 `error_log` 文件时不再向裸 `stderr` 泄漏）；管理控制通道
  `http.Server` 的内部错误同样统一收口至 `console`。
- 注意：未显式配置 `error_log` 时，上述 TLS 握手失败与流式代理中断错误现在会一并记录到
  `log/console.log`（此前在 Windows 无窗后台、系统服务或 `stderr` 重定向至 `/dev/null`
  时会直接丢失；公网 HTTPS 端口被扫描时 `console.log` 中的握手错误记录会相应增多，可通
  过 `error_log` 调整路径或级别）。
- 修复 `crest -s stop`（控制通道 `/stop`）偶发报 `EOF` 的竞态：服务空闲、退出很快时，
  控制连接可能在 `/stop` 的响应发完之前就被强制断开，服务其实已正常停止，客户端却报错。
  现在退出时会先等处理中的控制请求发完响应再断开连接，最多等 2 秒，超时才强制断开。

## v1.4.1 — 2026-12-17

- 修复 Linux / Unix 下通过远程终端或运维 Agent 管道启动 crest 后，一旦父会话退出导致
  `stdout` / `stderr` 管道读端关闭，后续执行 `crest -s reload`（在 `console.log`
  写出 `crest: configuration reloaded` 后紧接着写 `stderr`）、输出配置警告或错误
  日志、`access_log stdout` 以及标准库 `net/http` 输出 TLS 握手错误时，会触发 Go
  运行时默认 `SIGPIPE` 直接终止服务进程（导致 `-s reload` 客户端收到 `EOF`）的问题。
- 服务端运行模式（前台常驻与 systemd 服务）现已在启动最前端忽略 `SIGPIPE`：管道断开后
  向 `stdout` / `stderr` 写入仅返回 `EPIPE` 并被安全忽略，`log/console.log` 与各业务
  日志文件照常落盘，服务进程持续运行。`-v`、`-t`、`-s` 等短生命周期命令行子命令仍保持
  原有的管道退出行为。

## v1.4.0 — 2026-12-08

- Windows 上双击 `crest.exe`（或它的快捷方式）现在会转入后台运行：窗口先显示
  启动信息（含管理页面地址），crest 就绪约 3 秒后自动关闭，crest 在后台继续运行。
- 启动失败时窗口不再立即消失，而是显示错误，按回车后才关闭。此前只能去
  `log/console.log` 里找原因。
- 从 cmd 或 PowerShell 运行时不变，仍在前台运行。停止后台的 crest 用
  `crest -s stop` 或管理页面的“停止服务”；输出照常写入 `log/console.log`。
- 后台运行时，管理通道起不来（比如 `ui.listen` 固定的端口被占用）会按启动失败
  处理：没有窗口时，它是正常停止 crest 的唯一途径。前台运行时仍然只是警告。
- 新增单端口同时监听 HTTP 与 HTTPS：同一端口可同时声明明文 `listen` 与 `ssl`
  `listen`（支持单个 `server` 同时开启双协议，或多个 `server` 共享同一端口并按
  明文 / TLS 协议组严格隔离虚拟主机）。连接通过异步首字节协议嗅探自动分流
  HTTP/1.1、TLS（含 ALPN HTTP/2）、SSE 流式响应及 `ws://` / `wss://`
  WebSocket；慢连接占满嗅探槽位时按 FIFO 淘汰最老空闲连接以避免阻塞正常请求，
  热重载时已嗅探及首包在途连接无损回推交接给新实例。
- 新增 nginx `include` 指令支持：可在任意作用域引入字面文件或通配符模式（按字典序
  展开，通配符 0 匹配静默跳过，自动忽略目录），相对路径始终锚定主配置文件所在
  目录；支持检测循环引用（含软链接解析），语法与加载期错误/警告精确定位到子文件
  及行号。管理台会展示当前引入的子文件列表（在线编辑器仅修改主配置文件）。
- 新增内置按大小日志轮转并统一 `-s reopen`：文件日志（默认 `log/success.log`、
  `log/error.log`、`log/console.log` 及显式配置的 `access_log` / `error_log`
  文件）默认启用单文件 `50m`、保留 `10` 份、`30d` 自动轮转；轮转前先关闭句柄再
  重命名，兼容 Windows / Win7 文件锁。可通过顶层 `log_rotate`（nginx 语法与
  YAML 均支持）调整阈值，或用 `log_rotate off;` / `log_rotate: {off: true}`
  关闭。`crest -s reopen` 现同时重开 `console.log` 与 `access_log` /
  `error_log`。
- 新增构建级无副作用配置校验与管理台原子保存：`crest -t` 与管理台保存均在主配置
  所在目录执行完整构建级干跑校验（覆盖正则表达式、`limit_req` / `limit_conn` /
  `proxy_cache` 区域与 `log_format` 引用、CIDR、`htpasswd`、SSL 证书与私钥匹配、
  HTTP / stream 监听端口冲突等），全程不创建目录或文件、不绑定端口。管理台保存
  通过同目录临时文件原子替换主配置、继承原文件权限，并保留最近 10 份时间戳备份
  `<conf>.bak.<timestamp>`。

升级注意：双击启动的 crest 不能再靠关闭窗口来停止，请用 `crest -s stop` 或管理
页面；想留在前台，就从 cmd 运行。凡是让 crest 单独开一个窗口的启动方式都会转入
后台，包括直接启动 `crest.exe` 的计划任务：这类任务在 crest 就绪后就算结束，
结束任务也不会再停止 crest。此外：① 此前 nginx 配置中的 `include` 仅警告并忽略，
升级后会实际加载子文件（字面文件缺失或子文件有误会导致加载失败，升级前请先用
`crest -t` 检查）；② 文件日志现默认开启 50 MiB 内置轮转，若已使用外部
`logrotate` 管理，可配置 `log_rotate off` 关闭内置轮转；③ 管理台保存产生的备份
文件名由单一 `.bak` 改为 `<conf>.bak.<timestamp>`（自动保留最近 10 份）。

## v1.3.0 — 2026-11-24

- 新增真实客户端 IP（对应 nginx 的 realip 模块）：`set_real_ip_from` 列出受信
  代理（IP 或 CIDR），`real_ip_header` 指定请求头（默认 `X-Real-IP`），
  `real_ip_recursive` 用于多级代理。可写在 http / server / location，三项各自
  独立继承；nginx 语法与 YAML 均支持，YAML 写空列表表示不信任任何代理。
- 请求来自受信代理时，整个请求的客户端地址都会替换：访问日志、`allow`/`deny`、
  `limit_req`/`limit_conn`、`ip_hash`、`$remote_addr`，以及传给后端的
  `X-Real-IP` / `X-Forwarded-For`。默认不信任任何代理，不配置时行为不变。
- 新增变量 `$realip_remote_addr`、`$realip_remote_port`，保留替换前的连接地址
  和端口。管理页面的 `ui.allow` 始终按实际连接地址判断，不受影响。
- 与 nginx 的差异：受信代理不支持域名（报错）和 `unix:`（nginx 语法警告，YAML
  报错）；不支持 `proxy_protocol`（nginx 语法警告且不替换地址，YAML 报错）；
  IPv4 映射的 IPv6 地址按 IPv4 处理，写成受信代理会报错，请直接写 IPv4。
- 示例 `crest.yml` 不再写固定的 `ui.token`，改为每次启动随机生成。如果直接使用过
  示例里的 token，请更换。

升级注意：此前 `set_real_ip_from`、`real_ip_header`、`real_ip_recursive` 在 nginx
配置中作为未知指令被警告并忽略，升级后会生效。请确认受信列表里只有会自行设置或
追加该请求头的代理；写 `0.0.0.0/0` 会让任何客户端都能伪造地址。含域名等不支持的
地址现在会使配置加载失败，升级前请先用 `crest -t` 检查。

## v1.2.0 — 2026-11-22

- HTTP 默认拦截匹配 `(?i)(^|/)actuator([/;]|$)` 的已解码请求路径，返回
  `403 Forbidden`，无需逐站点配置。覆盖内部重写、try_files 和错误页跳转，
  保留访问日志及统计；适用于 crest 终止的 HTTPS，不适用于 stream HTTPS 直通。
- 新增 `block_actuator` 开关，默认开启；可在 http 级统一设置、在 server 级覆盖，
  支持配置重载。YAML 使用 `true/false`，nginx 语法使用 `on/off`；关闭内置检查
  不会取消手写的拒绝规则。
- 默认构建增加 Windows 7 32 位版本 `crest-win7-386.exe`，使用独立的
  Go 1.20.14 工具链（x86/SSE2），保留原有四个构建目标和主机 SDK。
- Windows 图标资源按 amd64/386 分开，图标生成工具新增 `-arch` 参数。
- 修复：reload 新增的监听端口绑定失败（如端口被占用）时，原先会先回复
  “reloaded”，随后整个进程退出，未改动的端口也一起停止服务。现在 reload
  直接返回错误，正在运行的配置继续服务。
- 修复：reload 期间不再拒绝连接。新旧配置共有的监听地址（HTTP、stream
  TCP/UDP）在进程内直接交接已绑定的 socket；旧实例立即停止接收新连接，
  在后台最多用 5 秒处理完在途请求，reload 不再等它（原先端口最多关闭 5 秒）。
  `80`、`*:80`、`0.0.0.0:80` 视为同一地址。
- 修复：reload 不再清空 `proxy_cache`，也不再重置限流状态。与 nginx 一致，
  定义未变的 zone 保留状态：缓存索引和文件、`limit_req` 计数（改了 `rate`
  时沿用现有计数、按新速率计算）、`limit_conn` 计数（包含旧实例尚未处理完的
  请求，排空期间实际并发不再超过上限）。key 或缓存目录变化的 zone 从零开始；
  被拒绝的 reload 不会影响正在运行的缓存。上游被动健康状态（`max_fails`）
  仍会重置，与 nginx 按 worker 保存的行为相同。
- reload 后，旧实例处理完在途请求即主动关闭上游空闲长连接，不再保留到 90 秒
  空闲超时，频繁 reload 时上游连接不会成倍堆积。
- 修复：nginx 配置字符串的转义与 nginx 对齐。所有参数（无论是否加引号）中的
  `\n` `\t` `\r` 转为换行、制表符、回车，`\"` `\'` `\\` 转为对应字符；
  原先它们按字面输出，例如 `return 200 "ok\n"` 返回 `ok\n` 四个字符，
  `log_format` 中以 `\t` 分隔的日志写成字面 `\t`。正则中的 `\d`、`\.` 不受影响。
  路径类指令（`root`、`alias`、`access_log`、`error_log`、证书、
  `auth_basic_user_file`、`proxy_cache_path`）保持原样，`C:\nginx\html`
  这类 Windows 路径照常可用。

## v1.1.0 — 2026-10-30

- 新增 `install / start / stop / restart / status / uninstall` 服务管理命令。
  Windows 使用原生 SCM（含独立 Win7 构建），Linux 使用 systemd。
- `install` 验证配置后注册并设置开机自启；`install --start` 注册后立即启动，
  `install --dry-run` 只显示计划。Windows 需管理员终端，Linux 注册需 root。
- 固定 exe、配置和工作目录的绝对路径，支持空格/中文路径；拒绝覆盖已有服务。
  卸载会停止并注销服务，保留程序、配置和业务文件。
- 服务启动/停止接入原有服务器生命周期，启动失败会报告给服务管理器；systemd
  在实际启动后接收 READY 通知。服务模式不自动打开浏览器，日志优先写入文件。
- 构建默认输出至 `dist/`，移除仓库根目录的旧二进制和校验文件；从 GitHub Release
  获取发行包，源码仓库保留配置、证书示例和图标资源。

验证：全量及 race 测试；Linux 隔离 VM 的真实安装、启动、重载、重启、停止、
卸载流程与特殊路径；Windows/Win7 的程序和测试代码交叉编译。尚未在 Windows
真机注册验证。v1.0.0 记录的性能边界与已知限制继续适用。

## v1.0.0 — 2026-10-30

- 修复突发反代请求中的建连压力：后端每主机默认空闲池从 100 增至 512；
  每个代理 Transport 最多同时发起 16 个 TCP 建连，排队遵守请求取消及
  `proxy_connect_timeout`。不限制已建立的流式连接，显式 `keepalive` 仍优先。
- 每个 HTTP 监听增加固定容量 512 的 TCP 接收队列，将接收连接与 HTTP/TLS
  初始化分离；关闭时清理未分发连接，活跃请求仍走正常优雅关闭流程。
- 限制整个进程最多同时录制 4 个缓存对象，每个响应体上限 8 MiB；预算用尽时
  直接流式透传并返回 `X-Cache-Status: BYPASS`。不可缓存响应、SSE、HEAD
  未命中不再积攒完整响应体，HEAD 未命中正确保留状态码和响应头。
- 缓存文件采用不可变的独立版本，避免并发替换时旧响应头搭配新响应体；最后
  一个读者关闭后才清理旧文件，正常停机清理本实例的缓存文件。完善 Vary 多值
  请求头与策略顺序规范化。
- 修复代理缓冲器等待下一段响应数据时的空转；继续保证可缓存响应在发送给
  客户端前完成缓存发布，避免紧随请求抢在写入前未命中。
- 增加可复现并发/RSS 压测工具、回归测试和[完整报告](docs/performance.md)，
  保留修复前的失败数据。
- 构建脚本增加独立 Go 1.20.14 的 Win7 目标和 `OUTPUT_DIR`，可在独立目录
  打包，保留现有可执行文件和 SDK。

已知限制：macOS 冷启动回环突发仍偶有连接重置；Linux 额外重复测试的 P99
延迟曾达 4.2 秒，不作低延迟 SLO 保证。压测结果只覆盖报告中的负载和环境，
不保证无限并发或固定 RSS；`GOMEMLIMIT`
为软限制，部署时仍需配置并发上限并预留系统资源。压测平台为 macOS ARM64 与隔离 Linux ARM64 虚拟机，
Windows/Win7/Linux 产物为交叉编译，未进行对应真机压测；Win7 使用旧版工具链。
缓存索引持久化、FastCGI、stream TLS 终止仍为后续工作。

## v0.7.0

新增与修复：

- 新增令牌保护的 JSON `/healthz`、`/readyz`；只有 HTTP 或 stream listener
  成功绑定后才就绪，Shutdown 开始时立即变为未就绪。
- `/status` 保留兼容的一行文本格式，并支持 `Accept: application/json` 或
  `/status?format=json` 返回结构化状态。
- `proxy_cache` 正式支持 Vary 变体和常数时间索引；`Vary: *` 不缓存，GET
  写入共享条目，HEAD 可读取但不会用空 body 污染 GET。
- 反代处理结束后恢复原始请求的 Host 和 URL，避免复用 request 对象时改变
  缓存键；可缓存响应在释放给客户端前先完成写盘和索引更新，避免紧随其后的
  请求与缓存写入竞态。

缓存索引仍只在内存中，重启后冷启动；FastCGI 与 stream TLS 终止仍属于后续工作。

## v0.6.0

**项目更名：gonx → crest。** 原名带着 nginx 的影子，而这个项目早已不只是「Go 写的 nginx」。crest 取「堰顶」之意 —— 水流越过堰坝的那道脊线，正是流量被引导、分流、限速的位置。

升级需要手动调整（以下标识全部改变）：

| 项 | 旧 | 新 |
|---|---|---|
| 可执行文件 | `gonx.exe` / `gonx-linux-*` | `crest.exe` / `crest-linux-*` |
| 默认配置文件 | `gonx.conf` | `crest.conf` |
| 控制文件 | `<conf>.ctl` | 不变 |
| 管理令牌请求头 | `X-Gonx-Token` | `X-Crest-Token` |
| 管理台 Cookie | `gonx_token` | `crest_token` |
| pprof 环境变量 | `GONX_PPROF` | `CREST_PPROF` |
| `Server` 响应头 | `gonx/<版本>` | `crest/<版本>` |
| Go 模块路径 | `gonx` | `crest` |

配置文件内容本身**无需改动** —— 指令语法、YAML 字段名一律不变，把 `gonx.yml` 改名为 `crest.yml`（或沿用任意文件名，用 `-c` 指定）即可。运维命令从 `gonx -s reload` 变成 `crest -s reload`。

**省略 `-c` 时自动探测配置文件。** 此前默认值固定为 `crest.conf`，而推荐格式是 YAML，于是在 Windows 上双击 exe 往往直接失败、控制台一闪而过。现在省略 `-c` 时依次查找工作目录、再查可执行文件所在目录下的 `crest.yml` / `crest.yaml` / `crest.conf`，`-s reload` 等运维命令同样适用。找不到时会列出全部找过的路径而不只说一句"找不到配置"，并且这条错误会写进 `log/console.log` —— 双击窗口关掉之后仍可追查。显式 `-c` 的行为不变。

图标一并重做：旧图标是 nginx 绿配白色字母 G，两个元素都属于旧身份。新图标为深蓝到青的渐变底 + 两道白色水线（上为浪峰、下为余波），呼应 crest 本义。`genicon` 现在还能直接生成 Windows 资源对象 `rsrc_windows.syso`（此前需要 rsrc/goversioninfo 这类外部工具），因此 exe 的图标可随项目一起重建。

构建产物新增 `-trimpath`：二进制里不再嵌入开发机的绝对源码路径（此前会泄漏构建者的用户名与目录结构）。

## v0.5.0

新增：

- **`proxy_buffering` / `proxy_buffers` / `proxy_max_temp_file_size`** —— 补齐 nginx 最后一块实质性缺失的机制：缓冲后端响应，让慢客户端不再占住上游连接。此前 crest 只做直通转发，一个慢速客户端下载大文件会把后端连接一直占着（实测 4MB 响应、12MB/s 客户端，后端被占用 ~150ms）；开启缓冲后同样场景后端占用降到 **1–9ms**。默认开启，与 nginx 一致，http/server/location 就近覆盖。

  两处刻意与 nginx 不同：**（1）有数据立即转发**，不等缓冲区填满，所以 SSE、长轮询等增量响应在缓冲开启状态下延迟不变（nginx 这种场景必须手动关缓冲）；**（2）转存临时文件在独立 goroutine 上异步进行**，不占用上游的关键路径 —— 早期同步写盘的版本实测和不缓冲一样慢（50–183ms），改异步后才降到个位数毫秒。

  `proxy_buffers: {count, size}` 设定单个响应的内存预算（默认 8×32k），超出异步落盘；`proxy_max_temp_file_size: 0` 表示只用内存、不落盘（超出即退化为直通背压）；`proxy_buffering: false` 完全关闭。`proxy_buffer_size` / `proxy_busy_buffers_size` / `proxy_request_buffering` / `proxy_temp_file_write_size` 在 crest 中无对应机制，静默接受不再告警。

## v0.4.7

新增：

- **管理页日志区新增「清空」按钮** —— 一键清空当前查看的 `success.log` / `error.log` / `console.log`（带二次确认）。写入方以 `O_APPEND` 持有文件，故采用原地截断，无需重开文件、也不会留下空洞；对应接口 `POST /api/logs/clear?name=<success|error|console>`，同样受令牌与 `ui.allow` 保护。

安全修复：

- **管理台保存配置时生成的 `.bak` 备份是全局可读的**。备份是配置文件的完整副本，通常含 `ui.token`（管理令牌）。控制文件 `.ctl` 一直很谨慎地用 0600，备份却固定用 0644 —— Linux 上任何本地用户都能从 `crest.yml.bak` 读到管理令牌。现在备份沿用原配置文件的权限位（取不到则退回 0600）。
- **Windows 上 `..\` 可穿越 `root` 目录**。URI 里的反斜杠对 `path.Clean` 是普通字符，但 `filepath.Join` 在 Windows 上会把它当作真正的路径分隔符并处理 `..`，于是形如 `/..%5C..%5Ccrest.yml` 的请求可以读到 root 之外的文件（包括含管理令牌的配置文件本身）。Linux 不受影响（反斜杠是合法文件名字符）。现在映射前先将反斜杠归一为 URI 分隔符，并对结果做一次「是否仍在 base 目录内」的兜底校验；两条防线在所有平台生效。浏览器本就会按 WHATWG URL 规范把 `\` 转成 `/`，故正常访问不受影响。

修复：

- **WebSocket 经 `upstream` 负载均衡池时必定 502**。走 upstream 时响应体会被包一层，以便连接关闭时把后端归还给连接池（least_conn 计数需要），但这层包装只保留了 `io.ReadCloser`，丢掉了 `Write`。而 Go 的反向代理在处理 101 时要把响应体断言成 `io.ReadWriteCloser` 来搭建双向隧道，断言失败即报 `101 switching protocols response with non-writable body` 并返回 502。直连 `proxy_pass http://host:port` 不受影响，只有写成 `proxy_pass http://<upstream名>` 才会触发。包装层现在透传 `Write`，归还逻辑保持不变。
- **`error_page` 拦截后，被拦截响应的响应头会串到自定义错误页上**。502 自带的 `Content-Type: text/plain` 会盖住错误页的真实类型，导致自定义的 HTML 错误页在浏览器里**显示成源码**；内部拦截标记 `X-Crest-Internal` 也会一并泄漏给客户端。现在拦截时清空已暂存的响应头，让错误页像 nginx 那样以全新响应开始。
- **只有反代 location、没有 `root` 的 server，未匹配请求返回 500 而非 404**。这类「纯反代虚拟主机」很常见（如只挂了几个 `proxy_pass` 的后台端口），此前每个走丢的 `/favicon.ico`、每次扫描器探测 `/` 都会被记成 500，既不符合 nginx 行为（nginx 用内置默认 root 兜底并返回 404），也把 `error.log` 和监控告警搅乱。现在返回 404，并以 warn 级别记录一行提示（默认 error 级别下不输出）。
- **`proxy_cache` 会被 HEAD 请求毒化**。HEAD 与 GET 共用同一缓存键，但 HEAD 没有响应体；先前 HEAD 的空响应会被写入缓存，导致之后所有 GET 都返回 `200` 加**空 body**。现在只有 GET 能写入缓存条目，HEAD 仍可命中 GET 建立的条目。
- **`rewrite` 跳转到绝对 URL 时丢失原始查询串**。nginx 会把原请求的参数追加到替换串上（除非替换串以 `?` 结尾），crest 此前只对本地替换串这么做，绝对 URL 直接原样跳转 —— 于是 `rewrite ^/x/(.*)$ http://host/$1 redirect;` 会把客户端的 `?a=1` 整个丢掉。同时修正了以 `?` 结尾时 `Location` 残留一个裸 `?` 的问题。
- **WebSocket 在配了 `add_header` 或 `expires` 的路由上必定 502**。这两个指令的响应包装器（`headerAdder` / `expiresWriter`）没有透传 `Hijack()`，导致反代拿不到底层连接、无法完成 101 协议升级，Go 反代直接报 `can't switch protocols using non-Hijacker ResponseWriter type`，最终返回 `502 Bad Gateway`。由于 `add_header` / `expires` 可以在 http / server 层继承下来，只要外层配了一条，该 server 下所有 WebSocket 都会挂 —— 而 location 本身看不出任何问题，排查起来很隐蔽。现已补齐透传，与 `gzip` / `proxy_cache` / `limit_rate` 等其它包装器保持一致。
- **`error_log: {path: stderr}` 会静默吞掉所有运行时错误**。此前只有不写 `error_log` 时错误才进 `log/console.log`，显式写 `stderr` 则直写进程原始 stderr —— 而以 Windows 服务 / 双击 exe / 后台方式启动时那份 stderr 没人接收，`proxy error for ...` 这类关键诊断信息全部丢失，排查 502 时只能看到访问日志里干巴巴的状态码。现在 `stderr`（以及 `/dev/stderr`）与留空一样走 console 汇流，同时输出到终端和 `log/console.log`，与文档中「console.log 记录进程消息和运行时错误」的定义一致。
- 新增 WebSocket 升级回归测试，覆盖裸反代与叠加 `add_header` / `expires` / `gzip` / `error_page` 的组合。

## v0.4.6

- `rewrites` —— 现在既接受单条规则的 map 写法 `rewrites: {pattern: ..., replacement: ..., flag: redirect}`，也接受多条规则的列表写法 `rewrites: [{...}, {...}]`。此前只收列表，单条也得写成列表，容易踩坑。注意：`replacement` 里含 `:` 的 URL（如 `http://$host:9022/...`）在 YAML 流式 `{...}` 中必须加引号。

## v0.4.5

- `proxy_ssl_verify` —— 反代到 HTTPS 上游时是否校验上游证书。**默认 off（对齐 nginx）**：反代自签证书的 HTTPS 后端（如内网两级反代）开箱即用，不再因证书校验失败返回 502。想强制校验可显式 `proxy_ssl_verify: on`（http/server/location 就近覆盖）。

## v0.4.4

性能修复：

- **到后端的空闲连接池默认值 16 → 100**。压测发现旧默认值在中高并发下严重不足：每请求被迫新建/关闭到后端的 TCP 连接（connect/close 系统调用风暴 + TIME_WAIT 堆积），导致吞吐腰斩、长尾延迟飙到秒级。修复后同等压测吞吐翻倍、p100 长尾从 ~2900ms 降到 ~40ms。超高并发场景仍建议用 upstream `keepalive` 显式匹配并发数（不宜盲目配过大）。
- 反代到后端时不再探测 HTTP/2（`ForceAttemptHTTP2: false`），后端为明文 HTTP/1.1 时省去无谓开销。
- 新增诊断特性：环境变量 `CREST_PPROF=127.0.0.1:6060` 启动可开启 Go pprof（默认关闭），方便压测排查。

## v0.4.3

- `proxy_send_timeout` —— 写后端请求的超时（两次写操作之间的最大间隔），http/server/location 就近覆盖。补齐 nginx 三个 proxy 超时的最后一个。

## v0.4.2

对齐 nginx 的功能补齐（第二批）：

- `limit_rate` / `limit_rate_after` —— 响应带宽限速；前 N 字节全速、之后按速率节流。
- `valid_referers` —— 防盗链：非法 `Referer` 返回 403；规则支持 `none` / `blocked` / `server_names` / 域名（`*.foo.com`）/ `~正则`。
- upstream `keepalive` —— 到后端的空闲长连接池（连接复用，降低高并发下的握手开销）。
- `gzip_static` —— 存在 `<文件>.gz` 且客户端支持 gzip 时，直接发送预压缩文件，省去实时压缩。

## v0.4.1

对齐 nginx 的功能补齐（第一批）：

- `expires` —— 响应缓存头（时长 / `off` / `epoch` / `max` / 负值 no-cache），http/server/location 就近覆盖。
- `proxy_redirect` —— 改写后端 3xx 的 `Location` 头；`off` 关闭，缺省按 `proxy_pass` → location 前缀自动改写。
- `proxy_hide_header` / `proxy_pass_header` —— 控制后端响应头透传；默认隐藏 `Date` / `Server` / `X-Accel-*`。
- `server_tokens` —— 控制 `Server` 响应头是否带版本号（安全加固）。
- `ssl_protocols` —— 可配置允许的 TLS 版本（http/server 层），缺省最低 TLS 1.2。

安全：

- **默认最低 TLS 1.2** —— TLS 1.0/1.1 已被 RFC 8996 弃用，现默认拒绝；可用 `ssl_protocols` 覆盖。

管理页面：

- `ui.allow` —— 管理页面 IP 白名单（IP / CIDR）。绑 `0.0.0.0` 时只放行名单内的客户端；回环或具体本机 IP 已限制访问面，无需配置。
- `-s reload` 检测到 `ui` 段变更时，在命令行和管理页面均提示"需完全重启才生效"（控制通道在进程启动时固定）。
- 修复：管理页面自动打开的地址在通配监听（`0.0.0.0` / `::`）下换成 `127.0.0.1`，浏览器可直接访问。

## v0.4.0

首个正式发布版本。crest 是一个用 Go 编写的 nginx 替代品：单文件、无外部依赖，
配置文件直接兼容 nginx.conf，同时提供更清爽的原生 YAML 格式和内置的浏览器管理控制台。

### 亮点

- **原生 YAML 配置** —— 除 nginx.conf 语法外新增 YAML 格式，按扩展名 / 内容自动识别；
  未知字段在校验时直接报错，避免拼写错误被静默忽略。
- **浏览器管理控制台** —— `crest -s ui` 或配置 `ui` 段一键打开：
  - 请求统计（总数 / 2xx / 3xx / 4xx / 5xx，支持按监听端口筛选）
  - 一键重载配置 / 重开日志 / 优雅停止
  - 日志查看（success / error / console，带行号、自动刷新、粘底滚动）
  - 在线配置编辑器（VS Code 风格语法高亮 + 行号，保存前经真实解析器校验并自动备份）
  - 右侧配置帮助抽屉：完整配置示例（含全部指令，带注释）+ 分组速查 + 关键字搜索
- **三路运行时日志分流** —— 未显式配置 access_log 时，自动按可执行文件同级 `log/` 目录分流：
  成功请求 → `success.log`，失败请求（≥400）→ `error.log`，进程消息 → `console.log`。
- **跨平台一键构建** —— `build.sh` 同时产出 Windows(带图标) + Linux amd64/arm64 静态二进制。

### 配置增强

- `listen` 支持三种写法：端口、nginx 风格字符串简写（`"443 ssl default"`）、
  映射（`{port: 443, ssl: true}`，旧的 `{address: ...}` 仍兼容）。
- 配置内的相对路径（root/alias/证书/htpasswd/日志/缓存目录）按**配置文件所在目录**解析，
  不再受启动工作目录影响；加载时对不存在的 root/证书等目录发出警告，`-t` 即可发现。
- 运维命令新增 `crest -s ui`（打开控制台）、`crest -s reopen`（配合日志轮转）。

### 修复

- **默认 IPv4-only 监听**（对齐 nginx）：修复 dual-stack 下 `localhost` 客户端以 `::1`
  到达、并被原样通过 `X-Real-IP` 转发给后端、导致仅识别 IPv4 的后端崩溃的问题。
  显式 IPv6 字面量（`[::]:port`）仍监听 IPv6。
- 配置高亮 / 页面布局若干细节修复。

### 完整功能

HTTP 服务、反向代理、负载均衡（加权轮询 / least_conn / ip_hash，含 max_fails / fail_timeout /
backup / down 健康检查）、限流（limit_req / limit_conn）、代理缓存（proxy_cache）、
TLS + SNI + 自动 HTTP/2、L4 代理（stream，TCP / UDP）、rewrite、try_files（含命名 location
`@name`）、gzip、error_page、add_header、allow/deny、auth_basic（bcrypt/apr1/SHA1/明文）、
autoindex、map、proxy_set_header / proxy_cookie_path、变量系统（`$uri` `$host` `$upstream_addr`
`$proxy_add_x_forwarded_for` 等）、热重载（`-s reload`，坏配置不影响运行中的服务）。

### 已知限制

- 无自动 HTTPS（ACME/Let's Encrypt），需手动提供证书。
- 无服务发现（Docker/Kubernetes）。
- reload 端口交接存在毫秒级窗口，非零停机。
- proxy_cache 重启后冷启动、不处理 Vary；单缓存对象上限 8MB。
- Windows 上日志轮转受文件锁限制（Linux 无此问题）。

### 环境

- 构建需 Go 1.20+；运行为单文件静态二进制，无运行时依赖。
- 依赖：`golang.org/x/crypto`（bcrypt）、`gopkg.in/yaml.v3`，均为纯 Go。
- 测试：11 个包，63 个测试函数，全部通过。
