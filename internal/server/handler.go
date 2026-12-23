package server

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"

	"crest/internal/handler"
	"crest/internal/vars"
)

// respWriter captures status and byte count for access logging, and stamps
// the Server header (server_tokens) unless the response already carries one.
type respWriter struct {
	http.ResponseWriter
	status       int
	bytes        int64
	serverHeader string
}

func (w *respWriter) ensureHeaders() {
	if w.serverHeader != "" && w.Header().Get("Server") == "" {
		w.Header().Set("Server", w.serverHeader)
	}
}

func (w *respWriter) WriteHeader(code int) {
	if w.status == 0 && !handler.IsInformational(code) {
		w.status = code
		w.ensureHeaders()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *respWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
		w.ensureHeaders()
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *respWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack passthrough keeps Upgrade (websocket) proxying working.
func (w *respWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, errors.New("hijacking not supported")
}

// errorPageWriter holds back error responses so ServeHTTP can answer with an
// error page instead: every status from 400 up, plus redirects that have an
// error_page of their own. A response errorOriginWriter marked with
// PassErrorHeader (an upstream's, or a return with its own text) goes through
// unchanged.
type errorPageWriter struct {
	http.ResponseWriter
	pages       map[int]string
	intercepted int
	started     bool
}

func (w *errorPageWriter) WriteHeader(code int) {
	if w.intercepted != 0 {
		return
	}
	h := w.Header()
	if handler.IsInformational(code) {
		handler.DelMarkers(h) // the backend's: nothing has filtered these headers
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if !w.started && h.Get(handler.PassErrorHeader) == "" &&
		(code >= 400 || code >= 300 && w.pages[code] != "") {
		// The staged headers stay for now: which of them survive depends on
		// the page that replaces this response.
		w.intercepted = code
		return
	}
	w.started = true
	handler.DelMarkers(h)
	w.ResponseWriter.WriteHeader(code)
}

func (w *errorPageWriter) Write(b []byte) (int, error) {
	if w.intercepted != 0 {
		return len(b), nil // discard the original error body
	}
	w.started = true
	return w.ResponseWriter.Write(b)
}

func (w *errorPageWriter) Flush() {
	if w.intercepted != 0 {
		return
	}
	w.started = true // flushing sends the header
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *errorPageWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, errors.New("hijacking not supported")
}

// statusOverrideWriter forces the original error status onto whatever the
// error page handler writes.
type statusOverrideWriter struct {
	http.ResponseWriter
	code  int
	wrote bool
}

func (w *statusOverrideWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	if handler.IsInformational(code) {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.wrote = true
	w.ResponseWriter.WriteHeader(w.code)
}

func (w *statusOverrideWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK) // replaced by w.code
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusOverrideWriter) Flush() {
	if !w.wrote {
		w.WriteHeader(http.StatusOK) // flushing sends the header; without this, a 200
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

type returnHandler struct {
	code int
	arg  *vars.Template // nil when return has no text/URL argument
}

func (h *returnHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	arg := ""
	if h.arg != nil {
		arg = h.arg.Expand(vars.Request(r))
	}
	switch h.code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if arg != "" {
			http.Redirect(w, r, arg, h.code)
			return
		}
	}
	if arg != "" || (h.arg != nil && h.code >= 400) {
		// the configured text is the response; no error page may replace it
		w.Header().Set(handler.PassErrorHeader, "1")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(h.code)
		io.WriteString(w, arg)
		return
	}
	w.WriteHeader(h.code) // from 400 up an error page supplies the body
}
