package handler

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"crest/internal/logging"
	"crest/internal/vars"
)

// subRule compiles a rule. kind holds the flags of subs_filter.
func subRule(t testing.TB, from, to, kind string) *SubRule {
	t.Helper()
	has := func(flag string) bool { return strings.Contains(kind, flag) }
	r, err := NewSubRule(from, to, has("r"), has("i"), has("o"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// subRules reads triples of pattern, replacement and flags.
func subRules(t testing.TB, args ...string) *SubFilterConfig {
	t.Helper()
	cfg := &SubFilterConfig{Types: map[string]bool{}}
	for i := 0; i < len(args); i += 3 {
		cfg.Rules = append(cfg.Rules, subRule(t, args[i], args[i+1], args[i+2]))
	}
	return cfg
}

// runSub sends chunks as an HTML response through cfg.
func runSub(cfg *SubFilterConfig, chunks ...string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r := vars.WithExtras(httptest.NewRequest("GET", "http://www.example.com/page?x=1", nil), nil)
	WrapSubFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		for _, c := range chunks {
			w.Write([]byte(c))
			w.(http.Flusher).Flush() // as the proxy does; must not disturb a match
		}
	}), cfg).ServeHTTP(rec, r)
	return rec
}

func eachByte(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		out = append(out, s[i:i+1])
	}
	return out
}

func TestSubFilterFixedText(t *testing.T) {
	for _, c := range []struct {
		name     string
		rules    []string
		in, want string
	}{
		{"every occurrence", []string{"cat", "dog", ""}, "cat Cat concat cat", "dog Cat condog dog"},
		{"once", []string{"cat", "dog", "o"}, "a cat, a cat", "a dog, a cat"},
		{"ignoring case", []string{"</HEAD>", "<x></head>", "i"}, "</head></Head></HEAD>", "<x></head><x></head><x></head>"},
		{"exact case", []string{"</head>", "!", ""}, "</HEAD></head>", "</HEAD>!"},
		{"overlapping start", []string{"abac", "X", ""}, "ababac", "abX"},
		{"overlapping start twice", []string{"aab", "X", ""}, "aaaaab", "aaaX"},
		{"no overlapping matches", []string{"aa", "b", ""}, "aaaaa", "bba"},
		{"replacement is not searched again", []string{"a", "aa", ""}, "aba", "aabaa"},
		{"replacement completes no match", []string{"ab", "a", ""}, "abb", "ab"},
		{"rules in order", []string{"one", "two", "", "two", "three", ""}, "one two", "three three"},
		{"rules in order, the other way", []string{"two", "three", "", "one", "two", ""}, "one two", "two three"},
		{"later rule finds text across a replacement", []string{"-", "", "", "abcd", "X", ""}, "ab-cd a-b-c-d", "X X"},
		{"once for each rule", []string{"a", "1", "o", "b", "2", "o"}, "abab", "12ab"},
		{"delete", []string{"secret ", "", ""}, "a secret b secret c", "a b c"},
		{"incomplete at the end", []string{"</body>", "X", ""}, "text</bod", "text</bod"},
		{"incomplete in two rules", []string{"abc", "X", "", "xab", "Y", ""}, "xxab", "xY"},
		{"no match", []string{"zzz", "X", ""}, "plain", "plain"},
		{"empty body", []string{"a", "X", ""}, "", ""},
		{"variables", []string{"http://internal", "$scheme://$host", "i"}, `<a href="HTTP://internal/x">`, `<a href="http://www.example.com/x">`},
		// Lower case of these has another length, so offsets into a lowered copy
		// would be wrong.
		{"case mapping that changes the length", []string{"end", "X", "i"}, "İİİİEND ȺȺȺȺend", "İİİİX ȺȺȺȺX"},
		{"only ASCII ignores case", []string{"kİ", "X", "i"}, "kİ Kİ \u212aİ ki̇ kı", "X X \u212aİ ki̇ kı"},
		{"not UTF-8", []string{"\xff\xfe", "X", "i"}, "a\xff\xff\xfe\xc3", "a\xffX\xc3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := subRules(t, c.rules...)
			if got := runSub(cfg, c.in).Body.String(); got != c.want {
				t.Errorf("in one piece: %q, want %q", got, c.want)
			}
			if got := runSub(cfg, eachByte(c.in)...).Body.String(); got != c.want {
				t.Errorf("byte by byte: %q, want %q", got, c.want)
			}
			for i := 1; i < len(c.in); i++ {
				if got := runSub(cfg, c.in[:i], c.in[i:]).Body.String(); got != c.want {
					t.Errorf("split at %d: %q, want %q", i, got, c.want)
				}
			}
		})
	}
}

// naiveSub is what a rule for fixed text means, without streaming.
func naiveSub(s, from, to string, fold, once bool) string {
	lower := func(s string) string {
		b := []byte(s)
		for i := range b {
			b[i] = lowerASCII(b[i])
		}
		return string(b)
	}
	var out strings.Builder
	for i := 0; i < len(s); {
		if len(s)-i >= len(from) {
			part := s[i : i+len(from)]
			if part == from || fold && lower(part) == lower(from) {
				out.WriteString(to)
				i += len(from)
				if once {
					out.WriteString(s[i:])
					break
				}
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func TestSubFilterFixedTextRandom(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	text := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = "abAB"[rnd.Intn(4)]
		}
		return string(b)
	}
	for i := 0; i < 20000; i++ {
		in := text(rnd.Intn(40))
		want, desc := in, ""
		var rules []string
		for n := 1 + rnd.Intn(3); n > 0; n-- {
			from, to, kind := text(1+rnd.Intn(5)), text(rnd.Intn(4)), ""
			fold, once := rnd.Intn(2) == 0, rnd.Intn(3) == 0
			if fold {
				kind += "i"
			}
			if once {
				kind += "o"
			}
			rules = append(rules, from, to, kind)
			want = naiveSub(want, from, to, fold, once)
		}
		var chunks []string
		for rest := in; rest != ""; {
			n := 1 + rnd.Intn(len(rest))
			chunks = append(chunks, rest[:n])
			rest = rest[n:]
		}
		desc = fmt.Sprintf("rules %q on %q", rules, chunks)
		if got := runSub(subRules(t, rules...), chunks...).Body.String(); got != want {
			t.Fatalf("%s: %q, want %q", desc, got, want)
		}
	}
}

// chunkRecorder keeps each write apart, to see when data arrives.
type chunkRecorder struct {
	header  http.Header
	code    int
	writes  []string
	flushes int
}

func (c *chunkRecorder) Header() http.Header { return c.header }
func (c *chunkRecorder) WriteHeader(n int)   { c.code = n }
func (c *chunkRecorder) Flush()              { c.flushes++ }
func (c *chunkRecorder) Write(b []byte) (int, error) {
	c.writes = append(c.writes, string(b))
	return len(b), nil
}

// Only the start of a possible match may wait for more data.
func TestSubFilterStreams(t *testing.T) {
	rec := &chunkRecorder{header: http.Header{}}
	step := func(w http.ResponseWriter, in, want string) {
		t.Helper()
		rec.writes = nil
		b := []byte(in)
		if n, err := w.Write(b); n != len(in) || err != nil {
			t.Errorf("Write(%q) = %d, %v", in, n, err)
		}
		if string(b) != in {
			t.Errorf("Write changed its argument from %q to %q", in, b)
		}
		w.(http.Flusher).Flush()
		if got := strings.Join(rec.writes, "|"); got != want {
			t.Errorf("after %q the client got %q, want %q", in, got, want)
		}
	}
	h := WrapSubFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		step(w, "data: 1\n\n", "data: 1\n\n")
		step(w, "ab", "")
		step(w, "abA", "ab")
		step(w, "C-", "X-")
		step(w, "abac", "abac") // the only replacement is made
		step(w, "aba", "aba")
	}), subRules(t, "abac", "X", "io"))
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.flushes != 6 || rec.code != 200 {
		t.Errorf("%d flushes, status %d", rec.flushes, rec.code)
	}
}

func TestSubFilterRegex(t *testing.T) {
	for _, c := range []struct {
		name     string
		rules    []string
		in, want string
	}{
		{"own groups and request variables", []string{`https?://([a-z0-9-]+)\.inner\.local(:\d+)?`, "$scheme://$1.$host$2/", "r"},
			`"http://api.inner.local:81" 'https://cdn.inner.local'`, `"http://api.www.example.com:81/" 'http://cdn.www.example.com/'`},
		{"named group", []string{`(?<sub>\w+)\.inner`, "${sub}-$1.$host", "r"}, "a.inner b.inner", "a-a.www.example.com b-b.www.example.com"},
		{"own group hides a variable", []string{`(?<host>\w+)!`, "<$host>", "r"}, "a! b!", "<a> <b>"},
		{"exact case", []string{"v[0-9]+", "X", "r"}, "v1 V2 v3", "X V2 X"},
		{"ignoring case", []string{"straße|v[0-9]+", "X", "ri"}, "v1 V2 STRAßE", "X X X"},
		{"once", []string{"v([0-9])", "<$1>", "ro"}, "v1 v2", "<1> v2"},
		{"absent group", []string{"a(b)?(c)?", "[$1$2$3]", "r"}, "a ab abc", "[] [b] [bc]"},
		{"anchors and boundaries", []string{`(?m)^\s*(\w+)\b`, "$1:", "r"}, "  a b\n  c d", "a: b\nc: d"},
		{"empty matches", []string{"x*", "-", "r"}, "axb", "-a-b-"},
		{"case folding with other lengths", []string{"(ⱥ+)end", "<$1>", "ri"}, "İȺȺEND", "İ<ȺȺ>"},
		{"not UTF-8", []string{"b(.)c", "<$1>", "r"}, "\xffb\xfec\xff", "\xff<\xfe>\xff"},
		{"with fixed text in order", []string{"one", "2", "", `(\d)`, "<$1>", "r", "<2>", "two", "", "two", "2", "o", `2$`, "end", "r"},
			"one 1 one", "2 <1> two"},
		{"fixed text last", []string{`\d+`, "n", "r", "nn", "m", ""}, "1n 22", "m n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := subRules(t, c.rules...)
			for how, chunks := range map[string][]string{"in one piece": {c.in}, "byte by byte": eachByte(c.in)} {
				if got := runSub(cfg, chunks...).Body.String(); got != c.want {
					t.Errorf("%s: %q, want %q", how, got, c.want)
				}
			}
		})
	}
}

// A rule for fixed text sees the captures of the request, a regular expression its
// own ones.
func TestSubFilterRequestCaptures(t *testing.T) {
	re, err := vars.CompileRegexp(`^/(?<tenant>\w+)/(\w+)$`, false)
	if err != nil {
		t.Fatal(err)
	}
	r := vars.WithExtras(httptest.NewRequest("GET", "/acme/shop", nil), nil)
	vars.SetLocationCaptures(r, re, vars.FindGroups(re, "/acme/shop"))
	rec := httptest.NewRecorder()
	WrapSubFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("@fixed @re7"))
	}), subRules(t, "@fixed", "$tenant/$2", "", `@re(\d)`, "$tenant/$1/$2", "r")).ServeHTTP(rec, r)
	if got := rec.Body.String(); got != "acme/shop acme/7/" {
		t.Errorf("got %q", got)
	}
}

func TestSubFilterInvalidRule(t *testing.T) {
	if _, err := NewSubRule("", "x", false, true, true); err == nil {
		t.Error("empty pattern accepted")
	}
	if _, err := NewSubRule("(", "x", true, false, true); err == nil || !strings.Contains(err.Error(), "invalid regex") {
		t.Errorf("invalid regex: %v", err)
	}
	if h := WrapSubFilter(http.NotFoundHandler(), nil); fmt.Sprintf("%p", h) != fmt.Sprintf("%p", http.NotFoundHandler()) {
		t.Error("wrapped without any rule")
	}
}

func warnLog() (*logging.ErrorLog, func() string) {
	var b bytes.Buffer
	return logging.OpenErrorWriter(&b, logging.LevelWarn), b.String
}

// Beyond the limit a response is sent as it came, header included.
func TestSubFilterRegexLimits(t *testing.T) {
	const max = maxRegexSubBodySize
	header := map[string]string{"Content-Type": "text/html", "ETag": `"1"`, "Last-Modified": "Thu, 01 Jan 2026 00:00:00 GMT"}
	big := func(n int) []byte { return bytes.Repeat([]byte("v1 "), n/3+1)[:n] }
	for _, c := range []struct {
		name     string
		size     int
		length   bool // send Content-Length
		rules    []string
		replaced bool
	}{
		{"at the limit", max, true, []string{"v(1)", "$1", "ro"}, true},
		{"length above", max + 1, true, []string{"v(1)", "$1", "ro"}, false},
		{"unknown length at the limit", max, false, []string{"v(1)", "$1", "ro"}, true},
		{"unknown length above", max + 1, false, []string{"v(1)", "$1", "ro"}, false},
		{"unknown length far above", max + 5<<20, false, []string{"v(1)", "$1", "ro"}, false},
		{"grows before the second expression", max / 2, true, []string{"v", "vvvvvvvv", "", "(1)", "$1", "ro"}, false},
		{"grows at the end", max / 2, true, []string{"(1)", "$1", "ro", "v", "vvvvvvvv", ""}, true},
		{"too many matches", maxRegexSubMatches + 1, true, []string{".", "x", "r"}, false},
		{"fixed text has no limit", max + 1, true, []string{"v1", "1", "o"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := big(c.size)
			cfg := subRules(t, c.rules...)
			var logged func() string
			cfg.ErrLog, logged = warnLog()
			rec := httptest.NewRecorder()
			WrapSubFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range header {
					w.Header().Set(k, v)
				}
				if c.length {
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				}
				w.WriteHeader(200)
				for rest := body; len(rest) > 0; {
					n := 32<<10 - 1
					if n > len(rest) {
						n = len(rest)
					}
					if m, err := w.Write(rest[:n]); m != n || err != nil {
						t.Fatalf("Write = %d, %v", m, err)
					}
					rest = rest[n:]
					if c.length && c.size > max && rec.Body.Len() == 0 {
						t.Fatal("held back although its length is known")
					}
				}
			}), cfg).ServeHTTP(rec, httptest.NewRequest("GET", "/big", nil))
			h := rec.Result().Header
			if c.replaced {
				if bytes.Equal(rec.Body.Bytes(), body) || h.Get("ETag") != "" || h.Get("Content-Length") != "" || logged() != "" {
					t.Errorf("not replaced: header %v, log %q", h, logged())
				}
				return
			}
			if !bytes.Equal(rec.Body.Bytes(), body) {
				t.Errorf("%d bytes were not sent unchanged, got %d", len(body), rec.Body.Len())
			}
			for k, v := range header {
				if h.Get(k) != v {
					t.Errorf("%s = %q, want %q", k, h.Get(k), v)
				}
			}
			if (h.Get("Content-Length") != "") != c.length {
				t.Errorf("Content-Length = %q", h.Get("Content-Length"))
			}
			if n := strings.Count(logged(), "sent without replacements"); n != 1 {
				t.Errorf("%d warnings: %s", n, logged())
			}
		})
	}
}

func TestSubFilterConditions(t *testing.T) {
	const lastMod = "Thu, 01 Jan 2026 00:00:00 GMT"
	html := map[string]string{"Content-Type": "Text/HTML ; charset=utf-8"}
	with := func(k, v string) map[string]string {
		h := map[string]string{"Content-Type": "text/html"}
		h[k] = v
		return h
	}
	for _, c := range []struct {
		name         string
		method       string
		code         int // 0 = none written
		header       map[string]string
		types        string
		lastModified bool
		replaced     bool
	}{
		{name: "html", code: 200, header: html, replaced: true},
		{name: "implicit status", header: html, replaced: true},
		{name: "Last-Modified kept", code: 200, header: html, lastModified: true, replaced: true},
		{name: "error page of the backend", code: 404, header: html, replaced: true},
		{name: "partial content", code: 206, header: html},
		{name: "no content", code: 204, header: html},
		{name: "not modified", code: 304, header: html},
		{name: "switching protocols", code: 101, header: html},
		{name: "compressed", code: 200, header: with("Content-Encoding", "br")},
		{name: "crest's own error", code: 502, header: with(InternalErrorHeader, "1"), types: "*"},
		{name: "other type", code: 200, header: with("Content-Type", "application/json")},
		{name: "listed type", code: 200, header: with("Content-Type", "Application/JSON; charset=utf-8"), types: "application/json", replaced: true},
		{name: "any type", code: 200, header: with("Content-Type", "font/woff"), types: "*", replaced: true},
		{name: "sniffed", header: map[string]string{}, replaced: true},
		{name: "sniffed behind a status", code: 200, header: map[string]string{}, replaced: true},
		{name: "HEAD", method: "HEAD", code: 200, header: html, replaced: true},
		{name: "HEAD other type", method: "HEAD", code: 200, header: with("Content-Type", "image/png")},
		{name: "HEAD without type", method: "HEAD", code: 200, header: map[string]string{}},
		{name: "HEAD compressed", method: "HEAD", code: 200, header: with("Content-Encoding", "gzip")},
	} {
		for kind, flags := range map[string]string{"fixed": "", "regex": "r"} {
			t.Run(c.name+"/"+kind, func(t *testing.T) {
				cfg := subRules(t, "old", "new", flags)
				cfg.LastModified = c.lastModified
				if c.types != "" {
					cfg.Types[c.types] = true
				}
				method := c.method
				if method == "" {
					method = "GET"
				}
				rec := httptest.NewRecorder()
				WrapSubFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					h := w.Header()
					for k, v := range map[string]string{"Content-Length": "16", "Accept-Ranges": "bytes", "ETag": `"1"`, "Last-Modified": lastMod} {
						h.Set(k, v)
					}
					for k, v := range c.header {
						h.Set(k, v)
					}
					if c.code != 0 {
						w.WriteHeader(c.code)
					}
					w.Write([]byte("<html>old</html>"))
				}), cfg).ServeHTTP(rec, httptest.NewRequest(method, "/", nil))

				h := rec.Result().Header
				code := c.code
				if code == 0 {
					code = 200
				}
				wantBody := "<html>old</html>"
				if c.replaced {
					wantBody = "<html>new</html>"
					if method == "HEAD" {
						wantBody = ""
					}
				}
				if rec.Code != code || rec.Body.String() != wantBody {
					t.Errorf("got %d %q, want %d %q", rec.Code, rec.Body, code, wantBody)
				}
				for _, k := range []string{"Content-Length", "Accept-Ranges", "ETag", "Last-Modified"} {
					if gone := h.Get(k) == ""; gone != (c.replaced && !(k == "Last-Modified" && c.lastModified)) {
						t.Errorf("%s = %q", k, h.Get(k))
					}
				}
				if c.replaced && h.Get("Content-Type") == "" {
					t.Error("no Content-Type")
				}
			})
		}
	}
}

func TestSubFilterEventStream(t *testing.T) {
	for flags, want := range map[string]string{"": "data: new\n\n", "r": "data: old\n\n"} {
		cfg := subRules(t, "old", "new", flags)
		cfg.Types["*"] = true
		var logged func() string
		cfg.ErrLog, logged = warnLog()
		rec := &chunkRecorder{header: http.Header{}}
		WrapSubFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("data: old\n\n"))
			w.(http.Flusher).Flush()
			if got := strings.Join(rec.writes, ""); got != want { // while it is still open
				t.Errorf("flags %q: client got %q, want %q", flags, got, want)
			}
		}), cfg).ServeHTTP(rec, httptest.NewRequest("GET", "/events", nil))
		if warned := logged() != ""; warned != (flags == "r") {
			t.Errorf("flags %q: log %q", flags, logged())
		}
	}
}

// Over a real connection: interim responses pass, trailers stay trailers, and a
// response that breaks off is not completed.
func TestSubFilterServer(t *testing.T) {
	for kind, flags := range map[string]string{"fixed": "", "regex": "r"} {
		t.Run(kind, func(t *testing.T) {
			ts := httptest.NewServer(WrapSubFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/hint" {
					w.Header().Set("Link", "</a.css>")
					w.WriteHeader(http.StatusEarlyHints)
				}
				w.Header().Set("Content-Type", "text/html")
				trailer := http.TrailerPrefix + "X-Sum"
				if r.URL.Path != "/unannounced" {
					trailer = "X-Sum"
					w.Header().Set("Trailer", trailer)
				}
				w.WriteHeader(200)
				w.Write([]byte("<p>old</p>"))
				if r.URL.Path == "/broken" {
					panic(http.ErrAbortHandler)
				}
				w.(http.Flusher).Flush()
				w.Header().Set(trailer, "42")
			}), subRules(t, "old", "new", flags)))
			defer ts.Close()
			for _, path := range []string{"/", "/hint", "/unannounced"} {
				resp, err := ts.Client().Get(ts.URL + path)
				if err != nil {
					t.Fatal(err)
				}
				var b bytes.Buffer
				b.ReadFrom(resp.Body)
				resp.Body.Close()
				if b.String() != "<p>new</p>" || resp.StatusCode != 200 {
					t.Errorf("%s: %d %q", path, resp.StatusCode, b.String())
				}
				if resp.Trailer.Get("X-Sum") != "42" || resp.Header.Get("X-Sum") != "" {
					t.Errorf("%s: header %v, trailer %v", path, resp.Header, resp.Trailer)
				}
			}
			resp, err := ts.Client().Get(ts.URL + "/broken")
			if err == nil {
				_, err = new(bytes.Buffer).ReadFrom(resp.Body)
				resp.Body.Close()
			}
			if err == nil {
				t.Error("an aborted response looks complete")
			}
		})
	}
}

// A long text that keeps almost matching must not take quadratic time.
func TestSubFilterLinearTime(t *testing.T) {
	cfg := subRules(t, strings.Repeat("a", 5000)+"b", "X", "i")
	in := strings.Repeat("a", 4<<20)
	start := time.Now()
	if got := runSub(cfg, in[:3<<20], in[3<<20:]).Body.Len(); got != len(in) {
		t.Errorf("got %d bytes", got)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

func BenchmarkSubFilterFixedText(b *testing.B) {
	in := strings.Repeat(`<a href="http://www.example.org/page">some text in between</a>`+"\n", 1000)
	for name, flags := range map[string]string{"exact": "", "ignorecase": "i"} {
		b.Run(name, func(b *testing.B) {
			cfg := subRules(b, "http://internal.local", "https://$host", flags)
			b.SetBytes(int64(len(in)))
			for i := 0; i < b.N; i++ {
				runSub(cfg, in)
			}
		})
	}
}

// A handler that returns without writing sends an empty 200. It is searched like any
// other text, provided its type is known to be one of those replaced.
func TestSubFilterNothingWritten(t *testing.T) {
	for _, c := range []struct {
		name, method, contentType, types string
		code                             int // 0 = no WriteHeader
		want                             string
		changed                          bool
	}{
		{"html", "GET", "text/html", "", 0, "|", true},
		{"html with a status", "GET", "text/html", "", 404, "|", true},
		{"no type", "GET", "", "", 0, "", false},
		{"no type, with a status", "GET", "", "", 200, "", false},
		{"no type, all replaced", "GET", "", "*", 0, "|", true},
		{"no type, all replaced, with a status", "GET", "", "*", 200, "|", true},
		{"another type", "GET", "text/css", "", 0, "", false},
		{"another type, all replaced", "GET", "text/css", "*", 0, "|", true},
		{"HEAD", "HEAD", "text/html", "", 0, "", true},
		{"no body allowed", "GET", "text/html", "*", 204, "", false},
		{"not modified", "GET", "text/html", "*", 304, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := subRules(t, "^", "|", "r")
			cfg.Types[c.types] = true
			ts := httptest.NewServer(WrapSubFilter(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"1"`)
				if c.contentType != "" {
					w.Header().Set("Content-Type", c.contentType)
				}
				if c.code != 0 {
					w.WriteHeader(c.code)
				}
			}), cfg))
			defer ts.Close()
			req, _ := http.NewRequest(c.method, ts.URL, nil)
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			code := c.code
			if code == 0 {
				code = 200
			}
			if err != nil || resp.StatusCode != code || string(body) != c.want || (resp.Header.Get("ETag") == "") != c.changed {
				t.Errorf("got %d %q, %v, %v", resp.StatusCode, body, resp.Header, err)
			}
			if v, ok := resp.Header["Content-Type"]; ok && v[0] == "" {
				t.Error("empty Content-Type")
			}
		})
	}
}
