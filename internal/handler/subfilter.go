package handler

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"crest/internal/logging"
	"crest/internal/vars"
)

const (
	// maxRegexSubBodySize bounds what one response may hold in memory for a
	// regular expression, which needs the whole text. Larger ones are sent
	// unchanged. Fixed text is replaced in the stream and needs no limit.
	maxRegexSubBodySize = 10 << 20
	// maxRegexSubMatches bounds the positions kept for one rule: an expression
	// that matches every byte would need many times the memory of the body.
	maxRegexSubMatches = 1 << 20
	subFilterBuffer    = 16 << 10
)

// SubFilterConfig holds the resolved sub_filter settings of one location.
type SubFilterConfig struct {
	Rules        []*SubRule
	Types        map[string]bool // lower case; "*" = all. text/html always.
	LastModified bool            // keep Last-Modified
	ErrLog       *logging.ErrorLog
}

// SubRule is one compiled sub_filter or subs_filter directive.
type SubRule struct {
	re   *regexp.Regexp // nil for fixed text
	text []byte         // the fixed text, in lower case if fold
	// fail is the Knuth-Morris-Pratt table of text: with n+1 bytes matched,
	// fail[n] of them can be the start of the next match.
	fail []int
	fold bool
	once bool
	to   *vars.Template
	vars bool // to contains variables
}

// NewSubRule compiles one replacement. Fixed text ignores the case of ASCII
// letters only, as nginx does. That also keeps offsets valid: Unicode case
// mapping can change the length of a character.
func NewSubRule(from, to string, regex, ignoreCase, once bool) (*SubRule, error) {
	if from == "" {
		return nil, errors.New("empty pattern")
	}
	r := &SubRule{once: once, to: vars.Parse(to)}
	for _, s := range r.to.Segments() {
		r.vars = r.vars || s.Var != ""
	}
	if regex {
		re, err := vars.CompileRegexp(from, ignoreCase)
		if err != nil {
			return nil, fmt.Errorf("invalid regex %q: %v", from, err)
		}
		r.re = re
		return r, nil
	}
	r.text, r.fold = []byte(from), ignoreCase
	if r.fold {
		for i, c := range r.text {
			r.text[i] = lowerASCII(c)
		}
	}
	r.fail = make([]int, len(r.text))
	for i, k := 1, 0; i < len(r.text); i++ {
		for k > 0 && r.text[i] != r.text[k] {
			k = r.fail[k-1]
		}
		if r.text[i] == r.text[k] {
			k++
		}
		r.fail[i] = k
	}
	return r, nil
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		c += 'a' - 'A'
	}
	return c
}

// first returns the index of the first byte of p a match can start at, or -1.
func (r *SubRule) first(p []byte) int {
	c := r.text[0]
	if !r.fold || c < 'a' || c > 'z' {
		return bytes.IndexByte(p, c)
	}
	for i, b := range p {
		if b|0x20 == c {
			return i
		}
	}
	return -1
}

// WrapSubFilter replaces text in response bodies like ngx_http_sub_module. It
// belongs outside the cache, which then keeps the original for replacements that
// depend on the request, and inside gzip, which would hide the text. A nil config
// disables it.
//
// h does not see a Range or If-Range: a part of the original would be sent without
// replacements, and its offsets are not those of the text the client knows. That
// needs no exception for WebSocket handshakes, which have no use for a Range, whereas
// anyone can add an Upgrade header to a request for a file.
func WrapSubFilter(h http.Handler, cfg *SubFilterConfig) http.Handler {
	if cfg == nil || len(cfg.Rules) == 0 {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &subFilterWriter{ResponseWriter: w, cfg: cfg, req: r}
		if r.Header.Get("Range") != "" || r.Header.Get("If-Range") != "" {
			r = r.WithContext(r.Context()) // a copy: the access log may name them
			r.Header = r.Header.Clone()
			r.Header.Del("Range")
			r.Header.Del("If-Range")
		}
		h.ServeHTTP(sw, r)
		// Not deferred: a handler panics to abort the connection when the upstream
		// breaks off, and half a text need not be searched any more.
		sw.close()
	})
}

type subFilterMode int

const (
	subUndecided subFilterMode = iota // no status yet
	subSniff                          // status held back: the first bytes tell the Content-Type
	subBuffer                         // status and body held back for a regular expression
	subStream                         // fixed text only: replaced as it passes
	subDiscard                        // HEAD: the header of a replaced body, but no body
	subPass                           // unchanged
)

type subFilterWriter struct {
	http.ResponseWriter
	cfg  *SubFilterConfig
	req  *http.Request
	mode subFilterMode
	code int // the status held back
	// flushed is a Flush that came while the status was held back. It is made up
	// for in the end: it also makes net/http send trailers it was not told of.
	flushed bool
	// late takes what the handler adds to the header after a status that is held
	// back. These are trailers, which must not end up in the header.
	late http.Header
	buf  bytes.Buffer // subBuffer
	pipe *subPipe     // subStream, writes to out
	out  *bufio.Writer
}

func (w *subFilterWriter) Header() http.Header {
	if w.late != nil {
		return w.late
	}
	return w.ResponseWriter.Header()
}

func (w *subFilterWriter) WriteHeader(code int) {
	if w.mode != subUndecided {
		return
	}
	if IsInformational(code) {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.code = code
	h := w.ResponseWriter.Header()
	switch code {
	case http.StatusSwitchingProtocols, http.StatusNoContent, http.StatusPartialContent, http.StatusNotModified:
		w.pass()
		return
	}
	// compressed, or an error whose body an error page replaces
	if h.Get("Content-Encoding") != "" || h.Get(InternalErrorHeader) != "" {
		w.pass()
		return
	}
	if _, known := h["Content-Type"]; !known && w.req.Method != http.MethodHead {
		w.mode, w.late = subSniff, http.Header{}
		return
	}
	w.start(h.Get("Content-Type"))
}

// start chooses how to treat the body, now that its type is known.
func (w *subFilterWriter) start(contentType string) {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType != "text/html" && !w.cfg.Types["*"] && !w.cfg.Types[mediaType] {
		w.pass()
		return
	}
	h := w.ResponseWriter.Header()
	regex := false
	for _, r := range w.cfg.Rules {
		regex = regex || r.re != nil
	}
	if regex {
		if mediaType == "text/event-stream" {
			w.warn("an event stream cannot be held back for a regular expression")
			w.pass()
			return
		}
		if n, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64); err == nil && n > maxRegexSubBodySize {
			w.warnTooLarge()
			w.pass()
			return
		}
	}
	if w.mode == subSniff && contentType != "" {
		h.Set("Content-Type", contentType)
	}
	switch {
	case w.req.Method == http.MethodHead:
		w.mode = subDiscard
		w.sendReplacedHeader()
	case regex:
		w.mode = subBuffer
		if w.late == nil {
			w.late = http.Header{}
		}
	default:
		w.mode = subStream
		w.sendReplacedHeader()
		w.out = bufio.NewWriterSize(w.ResponseWriter, subFilterBuffer)
		w.pipe = newSubPipe(w.cfg.Rules, vars.Request(w.req), w.out)
	}
}

// pass sends the response as it is from here on.
func (w *subFilterWriter) pass() {
	w.mode = subPass
	w.sendHeader()
}

func (w *subFilterWriter) sendHeader() {
	h := w.ResponseWriter.Header()
	w.ResponseWriter.WriteHeader(w.code)
	for k, vv := range w.late {
		h[k] = vv
	}
	w.late = nil
}

// sendReplacedHeader sends the header without what describes the original body.
func (w *subFilterWriter) sendReplacedHeader() {
	h := w.ResponseWriter.Header()
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	h.Del("ETag")
	if !w.cfg.LastModified {
		h.Del("Last-Modified")
	}
	w.sendHeader()
}

func (w *subFilterWriter) Write(b []byte) (int, error) {
	if w.mode == subUndecided {
		w.WriteHeader(http.StatusOK)
	}
	if w.mode == subSniff && len(b) > 0 {
		w.start(http.DetectContentType(b))
	}
	switch w.mode {
	case subSniff, subDiscard:
		return len(b), nil
	case subBuffer:
		if len(b) <= maxRegexSubBodySize-w.buf.Len() {
			return w.buf.Write(b)
		}
		w.warnTooLarge()
		if err := w.passBuffered(); err != nil {
			return 0, err
		}
	case subStream:
		w.pipe.Write(b)
		if err := w.out.Flush(); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

// passBuffered gives up on a regular expression and sends the original.
func (w *subFilterWriter) passBuffered() error {
	w.pass()
	_, err := w.ResponseWriter.Write(w.buf.Bytes())
	w.buf = bytes.Buffer{}
	return err
}

func (w *subFilterWriter) warnTooLarge() {
	w.warn(fmt.Sprintf("it exceeds the %d MiB a regular expression can be applied to", maxRegexSubBodySize>>20))
}

func (w *subFilterWriter) warn(why string) {
	w.cfg.ErrLog.Logf(logging.LevelWarn, "sub_filter: response to %s %q is sent without replacements: %s", w.req.Method, w.req.URL.Path, why)
}

// close sends what is still held back once the handler has returned.
func (w *subFilterWriter) close() {
	if w.mode == subUndecided {
		// what the server does for a handler that has written nothing. An empty text
		// can match, too: "^" or "$".
		w.WriteHeader(http.StatusOK)
	}
	if w.mode == subSniff {
		// there was no body to tell the type from, so only "*" includes it
		if w.cfg.Types["*"] {
			w.start("")
		} else {
			w.pass()
		}
	}
	switch w.mode {
	case subStream:
		w.pipe.close()
		w.out.Flush()
	case subBuffer:
		w.replaceBuffered()
	}
	if w.flushed {
		w.mode = subPass
		w.Flush()
	}
}

// replaceBuffered applies the rules to the complete body. Each regular expression
// needs the whole result of the rules before it, so there is one pass for each,
// which includes the fixed texts that follow. Only the last pass writes to the
// client. Until then the original can still be sent instead.
func (w *subFilterWriter) replaceBuffered() {
	body, rules := w.buf.Bytes(), w.cfg.Rules
	resolve := resolveOnce(w.req)
	for {
		n := 1 // rules in this pass
		for n < len(rules) && rules[n].re == nil {
			n++
		}
		rule, pass := rules[0], rules[:n]
		var matches [][]int
		if rule.re != nil {
			pass = rules[1:n]
			matches = rule.find(body)
			if len(matches) > maxRegexSubMatches {
				w.warn(fmt.Sprintf("%q matches too often", rule.re))
				w.passBuffered()
				return
			}
		}
		rules = rules[n:]
		var next cappedBuffer
		var out io.Writer = &next
		if len(rules) == 0 {
			w.sendReplacedHeader()
			w.out = bufio.NewWriterSize(w.ResponseWriter, subFilterBuffer)
			out = w.out
		}
		pipe := newSubPipe(pass, resolve, out)
		if rule.re != nil {
			rule.replace(body, matches, resolve, pipe)
		} else {
			pipe.Write(body)
		}
		pipe.close()
		if len(rules) == 0 {
			w.out.Flush()
			return
		}
		if next.full {
			w.warnTooLarge()
			w.passBuffered()
			return
		}
		body = next.Bytes()
	}
}

// Flush sends what is ready. The start of a possible match stays back until the
// next bytes decide on it: the proxy flushes after every piece it forwards, and
// text split between two of them must still be found.
func (w *subFilterWriter) Flush() {
	if w.mode == subUndecided {
		w.WriteHeader(http.StatusOK) // flushing sends the header
	}
	if w.mode == subSniff || w.mode == subBuffer {
		w.flushed = true
		return
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *subFilterWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking not supported")
	}
	c, brw, err := hj.Hijack()
	if err == nil {
		w.mode = subPass // nothing left to send
	}
	return c, brw, err
}

// resolveOnce is vars.Request for a template that is expanded for every match.
func resolveOnce(r *http.Request) func(string) string {
	known := map[string]string{}
	return func(name string) string {
		v, ok := known[name]
		if !ok {
			v = vars.Value(r, name)
			known[name] = v
		}
		return v
	}
}

// find returns the positions of the matches to replace, or more than
// maxRegexSubMatches if there are too many.
func (r *SubRule) find(body []byte) [][]int {
	limit := maxRegexSubMatches + 1
	if r.once {
		limit = 1
	}
	return r.re.FindAllSubmatchIndex(body, limit)
}

// replace writes body to out with matches replaced. The groups of a match hide
// request variables of the same name.
func (r *SubRule) replace(body []byte, matches [][]int, resolve func(string) string, out io.Writer) {
	to := []byte(r.to.Raw())
	pos := 0
	for _, m := range matches {
		if r.vars {
			groups := make([]string, len(m)/2) // groups[0], the whole match, has no name
			for i := 1; i < len(groups); i++ {
				if m[2*i] >= 0 {
					groups[i] = string(body[m[2*i]:m[2*i+1]])
				}
			}
			to = []byte(r.to.Expand(vars.Match(r.re, groups, resolve)))
		}
		out.Write(body[pos:m[0]])
		out.Write(to)
		pos = m[1]
	}
	out.Write(body[pos:])
}

// cappedBuffer stops growing at maxRegexSubBodySize.
type cappedBuffer struct {
	bytes.Buffer
	full bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.full || len(p) > maxRegexSubBodySize-b.Len() {
		b.full = true
		return 0, io.ErrShortWrite
	}
	return b.Buffer.Write(p)
}

// subPipe applies fixed-text rules one after another to a stream. Write errors are
// left to the writer at its end, which remembers them.
type subPipe struct {
	io.Writer // the first stage
	stages    []*subText
}

func newSubPipe(rules []*SubRule, resolve func(string) string, out io.Writer) *subPipe {
	p := &subPipe{Writer: out, stages: make([]*subText, len(rules))}
	for i := len(rules) - 1; i >= 0; i-- {
		p.stages[i] = &subText{rule: rules[i], to: []byte(rules[i].to.Expand(resolve)), next: p.Writer}
		p.Writer = p.stages[i]
	}
	return p
}

// close passes on the starts of matches that were never completed.
func (p *subPipe) close() {
	for _, s := range p.stages {
		s.next.Write(s.held)
		s.held = nil
	}
}

// subText replaces one fixed text in what is written to it. The replacement is not
// searched again. Everything that cannot be part of a match is passed on at once,
// so at most len(rule.text)-1 bytes are held back.
type subText struct {
	rule *SubRule
	to   []byte
	next io.Writer
	held []byte // equals the start of rule.text, apart from case
	join []byte // held and the bytes behind it
	done bool   // the only replacement of a "once" rule is made
}

func (s *subText) Write(p []byte) (int, error) {
	if s.done {
		return s.next.Write(p)
	}
	r, b := s.rule, p
	n := len(s.held) // bytes of r.text matched up to b[i]
	if n > 0 {
		s.join = append(append(s.join[:0], s.held...), p...)
		b = s.join
	}
	sent := 0
	for i := n; i < len(b); i++ {
		if n == 0 {
			skip := r.first(b[i:])
			if skip < 0 {
				break
			}
			i += skip
		}
		c := b[i]
		if r.fold {
			c = lowerASCII(c)
		}
		for n > 0 && c != r.text[n] {
			n = r.fail[n-1]
		}
		if c == r.text[n] {
			n++
		}
		if n == len(r.text) {
			s.next.Write(b[sent : i+1-n])
			s.next.Write(s.to)
			sent, n = i+1, 0
			if r.once {
				s.done = true
				break
			}
		}
	}
	s.next.Write(b[sent : len(b)-n])
	s.held = append(s.held[:0], b[len(b)-n:]...)
	return len(p), nil
}
