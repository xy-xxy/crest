package server

import (
	"bufio"
	"errors"
	"html"
	"io"
	"net"
	"net/http"
	"strconv"

	"crest/internal/handler"
)

// Status icons, drawn on a 24x24 grid as strokes only; each page embeds the
// one that matches its status.
const (
	iconAlert     = `<path d="M10.3 4.5 2.9 17.2A2 2 0 0 0 4.6 20.2h14.8a2 2 0 0 0 1.7-3L13.7 4.5a2 2 0 0 0-3.4 0zM12 9.5v4M12 16.8v.01"/>`
	iconLock      = `<rect x="4.5" y="10.5" width="15" height="10" rx="2.5"/><path d="M8 10.5v-3a4 4 0 0 1 8 0v3M12 14.5v2"/>`
	iconShield    = `<path d="M12 3l7.5 2.8v5.4c0 4.6-3 8-7.5 9.8-4.5-1.8-7.5-5.2-7.5-9.8V5.8zM9.7 9.5l4.6 4.6M14.3 9.5l-4.6 4.6"/>`
	iconSearch    = `<circle cx="10.5" cy="10.5" r="7"/><path d="M15.6 15.6l5 5M8.6 9a2 2 0 1 1 2.9 1.8c-.7.4-1 .7-1 1.3M10.5 14.2v.01"/>`
	iconBan       = `<circle cx="12" cy="12" r="8.5"/><path d="M6 6l12 12"/>`
	iconClock     = `<circle cx="12" cy="12" r="8.5"/><path d="M12 7v5l3.3 2"/>`
	iconHourglass = `<path d="M6 3.5h12M6 20.5h12M8 3.5v3C8 9 12 10 12 12s-4 3-4 5.5v3M16 3.5v3C16 9 12 10 12 12s4 3 4 5.5v3"/>`
	iconUpload    = `<path d="M4.5 3.5h15M12 16V7.5M8.3 11.2 12 7.5l3.7 3.7M4.5 15.5v3a2 2 0 0 0 2 2h11a2 2 0 0 0 2-2v-3"/>`
	iconGauge     = `<path d="M4.6 18.3a8.5 8.5 0 1 1 14.8 0M13.1 12.9l3.1-3.1"/><circle cx="12" cy="14" r="1.5"/>`
	iconServer    = `<rect x="3.5" y="4" width="17" height="6.5" rx="2"/><path d="M13 20H5.5a2 2 0 0 1-2-2v-2.5a2 2 0 0 1 2-2H13M7 7.2v.01M7 16.8v.01M18 13.8v3.4M18 20v.01"/>`
	iconUnlinked  = `<rect x="2" y="13" width="7" height="7" rx="1.8"/><rect x="15" y="13" width="7" height="7" rx="1.8"/><path d="M5.5 13v-2.5a3 3 0 0 1 1.8-2.7M18.5 13v-2.5a3 3 0 0 0-1.8-2.7M10 4.5l4 4M14 4.5l-4 4"/>`
	iconWrench    = `<path d="M17.4 3.9l-3.6 3.6 2.7 2.7 3.6-3.6a5.1 5.1 0 0 1-6.9 6.6L7 19.4A1.7 1.7 0 0 1 4.6 17l6.2-6.2a5.1 5.1 0 0 1 6.6-6.9z"/>`
	iconInfo      = `<circle cx="12" cy="12" r="9"/><path d="M12 11v5.5M12 7.5v.01"/>`

	iconAttrs = ` viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">`
)

// errorText is the icon and the Chinese explanation that go with a status.
type errorText struct {
	icon, title, hint string
}

var errorTexts = map[int]errorText{
	http.StatusBadRequest:            {iconAlert, "请求无法识别", "请检查网址和提交的内容是否正确，也可以清除本站 Cookie 后再试一次。"},
	http.StatusUnauthorized:          {iconLock, "需要登录验证", "请使用正确的用户名和密码重新访问。如无账号，请联系站点管理员。"},
	http.StatusForbidden:             {iconShield, "没有访问权限", "服务器拒绝了这次访问。如需访问，请联系站点管理员。"},
	http.StatusNotFound:              {iconSearch, "页面不存在", "请检查网址是否正确，内容可能已被移动或删除。"},
	http.StatusMethodNotAllowed:      {iconBan, "不支持的请求方法", "这个地址不接受当前的请求方法，请核对调用方式。"},
	http.StatusRequestTimeout:        {iconClock, "请求超时", "服务器没有及时收到完整的请求。请检查网络连接后重试。"},
	http.StatusRequestEntityTooLarge: {iconUpload, "提交的内容过大", "请缩小文件或分批上传。站点管理员可以调整请求体大小上限。"},
	http.StatusRequestURITooLong:     {iconAlert, "网址过长", "请减少网址中的参数后重试，较多的数据应通过请求体提交。"},
	http.StatusTooManyRequests:       {iconGauge, "请求过于频繁", "请稍等片刻再试。"},
	http.StatusInternalServerError:   {iconServer, "服务器内部错误", "请稍后重试。如果问题持续出现，请联系站点管理员查看错误日志。"},
	http.StatusNotImplemented:        {iconServer, "功能尚未支持", "服务器不支持完成这次请求所需的功能。"},
	http.StatusBadGateway:            {iconUnlinked, "后端服务无法访问", "请稍后重试。站点管理员可以检查后端服务是否已启动、地址和端口是否正确。"},
	http.StatusServiceUnavailable:    {iconWrench, "服务暂时不可用", "服务器可能正忙、正在维护，或限制了访问频率。请稍后重试。"},
	http.StatusGatewayTimeout:        {iconHourglass, "后端服务响应超时", "请稍后重试。站点管理员可以检查后端服务的负载和超时设置。"},
}

func errorTextFor(code int) errorText {
	if t, ok := errorTexts[code]; ok {
		return t
	}
	if code >= 500 {
		return errorText{iconServer, "服务器无法完成请求", "请稍后重试。如果问题持续出现，请联系站点管理员。"}
	}
	return errorText{iconAlert, "请求未能完成", "请检查请求的地址和内容后重试。"}
}

// The page is self-contained: no script and no external request, so it still
// renders when everything else on the site is failing. Colours and the wave
// mark follow the admin console (cmd/crest/ui.go) and the program icon.
const (
	errorPageHead = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<link rel="icon" href="data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 24 24'%3E%3Crect width='24' height='24' rx='5' fill='%23009639'/%3E%3Cpath d='M3 11.5c4.5 0 5-4.5 8.5-4.5s4 4.5 9.5 4.5M5 17c3.5 0 4.5-1.8 7.5-1.8S16 17 19 17' fill='none' stroke='%23fff' stroke-width='2.4' stroke-linecap='round'/%3E%3C/svg%3E">
<style>
:root{color-scheme:light dark;--bg:#f6f7f9;--surface:#ffffff;--border:#e3e6ea;--ink:#1c2733;--ink-2:#5b6b7b;--ink-3:#8a97a5;--accent:#009639;--warn:#b26a00;--warn-soft:rgba(178,106,0,.1);--danger:#c62828;--danger-soft:rgba(198,40,40,.1)}
@media (prefers-color-scheme:dark){:root{--bg:#14181d;--surface:#1d232b;--border:#2c353f;--ink:#e4e9ee;--ink-2:#9aa8b6;--ink-3:#6b7885;--accent:#23b35c;--warn:#ffb74d;--warn-soft:rgba(255,183,77,.13);--danger:#ef5350;--danger-soft:rgba(239,83,80,.13)}}
*{box-sizing:border-box;margin:0}
body{min-height:100vh;display:grid;place-items:center;padding:24px 16px;background:var(--bg);color:var(--ink);font:15px/1.7 "Segoe UI",system-ui,"PingFang SC","Microsoft YaHei",sans-serif}
main{width:100%;max-width:440px;background:var(--surface);border:1px solid var(--border);border-radius:12px;overflow:hidden}
header,section,footer{padding:16px 28px}
header{display:flex;align-items:center;gap:9px;font-size:16px;font-weight:650;color:var(--accent)}
section{padding-top:20px;padding-bottom:28px}
.status{display:flex;align-items:center;justify-content:space-between}
.code{font-size:76px;line-height:1;font-weight:700;letter-spacing:-2px;font-variant-numeric:tabular-nums}
.phrase{margin-top:8px;font-size:17px;color:var(--ink-2)}
.badge{display:grid;place-items:center;width:52px;height:52px;border:1px solid;border-radius:14px}
.warn{color:var(--warn);background:var(--warn-soft);border-color:var(--warn-soft)}
.danger{color:var(--danger);background:var(--danger-soft);border-color:var(--danger-soft)}
h1{margin:24px 0 10px;font-size:18px}
.hint{display:flex;gap:9px;padding:10px 12px;border-radius:8px;background:var(--bg);font-size:14px;color:var(--ink-2)}
.hint svg{flex:none;margin-top:4px;color:var(--ink-3)}
footer{border-top:1px solid var(--border);font-size:13px;color:var(--ink-3)}
@media (max-width:400px){header,section,footer{padding-left:20px;padding-right:20px}}
</style>
<title>`
	errorPageBrand = `</title>
</head>
<body>
<main>
<header><svg width="24" height="24" viewBox="0 0 24 24" aria-hidden="true"><rect width="24" height="24" rx="5" fill="var(--accent)"/><path d="M3 11.5c4.5 0 5-4.5 8.5-4.5s4 4.5 9.5 4.5M5 17c3.5 0 4.5-1.8 7.5-1.8S16 17 19 17" fill="none" stroke="#fff" stroke-width="2.4" stroke-linecap="round"/></svg>crest</header>
<section>
<div class="status"><p class="code">`
	errorPageHint = `</h1>
<p class="hint"><svg width="16" height="16" stroke-width="2"` + iconAttrs + iconInfo + `</svg>`
	errorPageFoot = `</p>
</section>
<footer>`
	errorPageTail = `</footer>
</main>
</body>
</html>
`
)

// RenderErrorPage returns crest's built-in HTML page for an error status.
// serverHeader is the Server header value, already resolved from
// server_tokens; it signs the page, so the version shows only when the header
// shows it too.
func RenderErrorPage(code int, serverHeader string) string {
	num := strconv.Itoa(code)
	phrase := http.StatusText(code)
	if phrase == "" {
		phrase = "Error"
	}
	if serverHeader == "" {
		serverHeader = "crest"
	}
	tone := "warn"
	if code >= 500 {
		tone = "danger"
	}
	t := errorTextFor(code)
	return errorPageHead + num + " " + phrase + errorPageBrand + num +
		"</p><span class=\"badge " + tone + "\"><svg width=\"28\" height=\"28\" stroke-width=\"1.75\"" + iconAttrs + t.icon +
		"</svg></span></div>\n<p class=\"phrase\">" + phrase +
		"</p>\n<h1>" + t.title + errorPageHint + t.hint +
		errorPageFoot + html.EscapeString(serverHeader) + errorPageTail
}

// writeErrorPage answers with the built-in page. Headers already staged stay,
// because they belong to the error (WWW-Authenticate, Allow, Retry-After) or
// come from "add_header ... always"; only those describing the replaced body go.
func writeErrorPage(w http.ResponseWriter, r *http.Request, code int, serverHeader string) {
	h := w.Header()
	if h.Get(handler.InternalErrorHeader) == "" {
		// Raised outside the location's handler, e.g. by allow/deny: add_header
		// has not run, so this can only be http.Error's own nosniff. Inside a
		// location errorOriginWriter has removed it before add_header ran.
		h.Del("X-Content-Type-Options")
	}
	h.Del(handler.InternalErrorHeader)
	h.Del("Content-Encoding")
	page := RenderErrorPage(code, serverHeader)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(page)))
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		io.WriteString(w, page)
	}
}

// errorBodyHeaders describe the body of an error response, so they are
// meaningless once that body is replaced.
var errorBodyHeaders = []string{
	"Content-Type", "Content-Length", "Content-Encoding", "X-Content-Type-Options",
	"Etag", "Last-Modified", "Accept-Ranges", "Vary",
}

// clearForErrorPage drops every staged header except the challenge a 401
// needs for the browser to prompt for credentials.
func clearForErrorPage(h http.Header, code int) {
	for k := range h {
		if code == http.StatusUnauthorized && k == "Www-Authenticate" {
			continue
		}
		delete(h, k)
	}
}

// wrapErrorOrigin tells crest's own errors apart from upstream responses. It
// has to sit directly around a location's handler and its proxy cache, because
// further out the two look the same: a 403 may come from the backend or from
// allow/deny. upstream says the handler proxies; intercept is
// proxy_intercept_errors.
func wrapErrorOrigin(h http.Handler, upstream, intercept bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ow := &errorOriginWriter{ResponseWriter: w, upstream: upstream, intercept: intercept}
		defer func() {
			// ReverseProxy aborts the connection when the upstream body breaks
			// off midway. That body is being discarded, so still send the page.
			if ow.discarded != nil {
				if p := recover(); p != nil && p != http.ErrAbortHandler {
					panic(p)
				}
			}
		}()
		h.ServeHTTP(ow, r)
	})
}

// errorOriginWriter marks each error response for errorPageWriter: with
// InternalErrorHeader when an error page is to replace it, with
// PassErrorHeader when it must reach the client unchanged. A response to be
// replaced loses its headers here, before gzip and add_header act on it, so
// what those add afterwards survives.
type errorOriginWriter struct {
	http.ResponseWriter
	upstream  bool
	intercept bool
	decided   bool
	// discarded, once non-nil, takes the headers (trailers) the handler sets
	// after its response was given up
	discarded http.Header
}

func (w *errorOriginWriter) Header() http.Header {
	if w.discarded != nil {
		return w.discarded
	}
	return w.ResponseWriter.Header()
}

func (w *errorOriginWriter) WriteHeader(code int) {
	if w.discarded != nil {
		return
	}
	if w.decided || code < 300 {
		w.decided = w.decided || !handler.IsInformational(code)
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.decided = true
	h := w.ResponseWriter.Header()
	fromUpstream := w.upstream && h.Get(handler.InternalErrorHeader) == ""
	switch {
	case fromUpstream && (code < 400 || !w.intercept):
		h.Set(handler.PassErrorHeader, "1")
	case fromUpstream:
		clearForErrorPage(h, code)
		w.discard(h)
	case code >= 400 && h.Get(handler.PassErrorHeader) == "":
		for _, k := range errorBodyHeaders {
			h.Del(k)
		}
		w.discard(h)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *errorOriginWriter) discard(h http.Header) {
	h.Set(handler.InternalErrorHeader, "1")
	w.discarded = http.Header{}
}

func (w *errorOriginWriter) Write(b []byte) (int, error) {
	if w.discarded != nil {
		return len(b), nil
	}
	w.decided = true
	return w.ResponseWriter.Write(b)
}

func (w *errorOriginWriter) Flush() {
	if w.discarded != nil {
		return
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *errorOriginWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, errors.New("hijacking not supported")
}
