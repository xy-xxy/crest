package server

import (
	"crypto/tls"
	"fmt"
	"net"
	"regexp"
	"strings"

	"crest/internal/config"
	"crest/internal/logging"
	"crest/internal/vars"
)

type vhost struct {
	cfg           *config.Server
	locs          *locationSet
	names         []nameMatcher
	accessLog     logging.AccessLogger
	accessSet     bool // server-level access_log present (incl. "off")
	rewrites      []*rewriteRule
	cert          *tls.Certificate
	errorPages    map[int]string
	serverName    string  // $server_name
	serverHeader  string  // Server header value per server_tokens
	blockActuator bool    // resolved http/server setting, default on
	realIP        *realIP // resolved http/server setting, nil = no trusted proxies
}

type nameKind int

const (
	nameExact      nameKind = iota
	nameWildPrefix          // *.example.com or .example.com
	nameWildSuffix          // www.*
	nameRegex               // ~pattern
)

type nameMatcher struct {
	kind  nameKind
	value string // exact: full name; wildPrefix: ".example.com"; wildSuffix: "www."
	exact string // ".example.com" form also matches the bare domain
	re    *regexp.Regexp
}

func buildNameMatchers(names []string) ([]nameMatcher, error) {
	var ms []nameMatcher
	for _, n := range names {
		if strings.HasPrefix(n, "~") {
			// not lowercased: that would turn \S into \s and rename its groups
			re, err := vars.CompileRegexp(n[1:], true)
			if err != nil {
				return nil, fmt.Errorf("invalid server_name regex %q: %v", n, err)
			}
			ms = append(ms, nameMatcher{kind: nameRegex, re: re})
			continue
		}
		n = strings.ToLower(n)
		switch {
		case strings.HasPrefix(n, "*."):
			ms = append(ms, nameMatcher{kind: nameWildPrefix, value: n[1:]})
		case strings.HasPrefix(n, "."):
			ms = append(ms, nameMatcher{kind: nameWildPrefix, value: n, exact: n[1:]})
		case strings.HasSuffix(n, ".*"):
			ms = append(ms, nameMatcher{kind: nameWildSuffix, value: n[:len(n)-1]})
		default:
			ms = append(ms, nameMatcher{kind: nameExact, value: n})
		}
	}
	return ms, nil
}

type hostGroup struct {
	vhosts []*vhost
	def    *vhost
}

// match follows nginx server selection: exact name, longest leading-wildcard,
// longest trailing-wildcard, first matching regex, then the default server.
func (g *hostGroup) match(host string) *vhost {
	v, _, _ := g.find(host)
	return v
}

// find is match, also returning the regex that selected the server, if one did,
// and its groups.
func (g *hostGroup) find(host string) (v *vhost, re *regexp.Regexp, groups []string) {
	host = strings.ToLower(hostOnly(host))

	for _, v := range g.vhosts {
		for _, m := range v.names {
			if m.kind == nameExact && m.value == host {
				return v, nil, nil
			}
			if m.kind == nameWildPrefix && m.exact != "" && m.exact == host {
				return v, nil, nil
			}
		}
	}
	var best *vhost
	bestLen := 0
	for _, v := range g.vhosts {
		for _, m := range v.names {
			if m.kind == nameWildPrefix && strings.HasSuffix(host, m.value) && len(m.value) > bestLen {
				best, bestLen = v, len(m.value)
			}
		}
	}
	if best != nil {
		return best, nil, nil
	}
	best, bestLen = nil, 0
	for _, v := range g.vhosts {
		for _, m := range v.names {
			if m.kind == nameWildSuffix && strings.HasPrefix(host, m.value) && len(m.value) > bestLen {
				best, bestLen = v, len(m.value)
			}
		}
	}
	if best != nil {
		return best, nil, nil
	}
	for _, v := range g.vhosts {
		for _, m := range v.names {
			if m.kind != nameRegex {
				continue
			}
			if groups := vars.FindGroups(m.re, host); groups != nil {
				return v, m.re, groups
			}
		}
	}
	return g.def, nil, nil
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}
