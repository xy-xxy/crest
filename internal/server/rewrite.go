package server

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"crest/internal/config"
	"crest/internal/vars"
)

type rewriteRule struct {
	re   *regexp.Regexp
	repl *vars.Template
	flag string
}

func compileRewrites(rs []config.Rewrite) ([]*rewriteRule, error) {
	var out []*rewriteRule
	for _, r := range rs {
		re, err := vars.CompileRegexp(r.Regex, false)
		if err != nil {
			return nil, fmt.Errorf("rewrite (line %d): invalid regex %q: %v", r.Line, r.Regex, err)
		}
		out = append(out, &rewriteRule{re: re, repl: vars.Parse(r.Replacement), flag: r.Flag})
	}
	return out, nil
}

// splitReplacement divides the expanded replacement at its first "?". That must be
// one written in the configuration, here or in the value of a map, or belong to a
// variable that holds an encoded URI or its arguments, such as $request_uri or
// $is_args. In decoded text it is a character of the path: "/a%3Fb" arrives in $1 as
// "/a?b". dropArgs reports a "?" at the very end, which is removed.
func splitReplacement(pieces []vars.Piece) (path, query []vars.Piece, dropArgs bool) {
	if n := len(pieces) - 1; n >= 0 && !pieces[n].Decoded && strings.HasSuffix(pieces[n].Text, "?") {
		pieces[n].Text = strings.TrimSuffix(pieces[n].Text, "?")
		dropArgs = true
	}
	for i, p := range pieces {
		if p.Decoded {
			continue
		}
		if before, after, ok := strings.Cut(p.Text, "?"); ok {
			query = append([]vars.Piece{{Text: after}}, pieces[i+1:]...)
			return append(pieces[:i], vars.Piece{Text: before}), query, dropArgs
		}
	}
	return pieces, nil, dropArgs
}

type rwOutcome int

const (
	rwNone    rwOutcome = iota
	rwChanged           // URI rewritten: re-run location matching
	rwBreak             // stop rewriting, serve in the current location
	rwDone              // response already written (redirect)
)

// applyRewrites runs rules against r.URL.Path in order, mutating the request
// URI in place. The replacement can use the rule's own captures and request
// variables. Unless the rule answers with a redirect, its captures stay with the
// request: "rewrite ^/p/([^/]+)/(.*)$ /$2 break; proxy_pass https://$1.example;".
func applyRewrites(rules []*rewriteRule, w http.ResponseWriter, r *http.Request) rwOutcome {
	changed := false
	for _, rule := range rules {
		m := vars.FindGroups(rule.re, r.URL.Path)
		if m == nil {
			continue
		}
		path, query, dropArgs := splitReplacement(rule.repl.Pieces(vars.MatchPieces(rule.re, m, true, r)))
		uri, _ := vars.Join(path)
		external := strings.HasPrefix(uri, "http://") || strings.HasPrefix(uri, "https://")
		target := "" // the Location of a redirect
		for _, p := range path {
			if p.Decoded {
				p.Text = (&url.URL{Path: p.Text}).EscapedPath()
			}
			target += p.Text
		}
		args := ""
		for _, p := range query {
			args += p.QueryText()
		}
		// nginx appends the previous request arguments to the replacement;
		// a trailing "?" suppresses that. This applies to an absolute
		// replacement (an external redirect) just as it does to a local one.
		if !dropArgs && r.URL.RawQuery != "" {
			if args != "" {
				args += "&"
			}
			args += r.URL.RawQuery
		}
		if args != "" {
			target += "?" + args
		}
		if !external {
			// RawPath is the encoding of the path that has been replaced
			r.URL.Path, r.URL.RawPath, r.URL.RawQuery = uri, "", args
			changed = true
		}
		if external || rule.flag == "redirect" || rule.flag == "permanent" {
			code := http.StatusFound
			if rule.flag == "permanent" {
				code = http.StatusMovedPermanently
			}
			http.Redirect(w, r, target, code)
			return rwDone
		}
		vars.SetCaptures(r, rule.re, m)
		switch rule.flag {
		case "last":
			return rwChanged
		case "break":
			return rwBreak
		}
	}
	if changed {
		return rwChanged
	}
	return rwNone
}
