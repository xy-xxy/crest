package vars

import (
	"net/http"
	"regexp"
)

// captures holds the groups of the regular expressions a request has matched.
type captures struct {
	groups []string          // of the last match: groups[n] is $n
	named  map[string]string // of all matches so far
	// The match of a regex location replaces the groups of server_name and of
	// the rewrites before it. They are kept in outer while inLocation is set.
	outer      []string
	inLocation bool
}

func (c *captures) set(re *regexp.Regexp, groups []string) {
	c.groups = groups
	for i, name := range re.SubexpNames() {
		if name == "" || i >= len(groups) {
			continue
		}
		if c.named == nil {
			c.named = map[string]string{}
		}
		c.named[name] = groups[i]
	}
}

// noGroups is what a match without capture groups leaves: $1 is empty.
var noGroups = []string{""}

// FindGroups returns the groups of the first match of re in s, or nil.
func FindGroups(re *regexp.Regexp, s string) []string {
	if re.NumSubexp() > 0 {
		return re.FindStringSubmatch(s)
	}
	if re.MatchString(s) {
		return noGroups // spares the common case the slower submatch search
	}
	return nil
}

// SetCaptures stores the groups of a server_name or rewrite match (nil = no
// match). As in nginx they replace $1-$9 as a whole, so that no $2 of an earlier
// match is left behind one with a single group; named groups accumulate.
func SetCaptures(r *http.Request, re *regexp.Regexp, groups []string) {
	if s := slotOf(r); s != nil && groups != nil {
		s.captures.set(re, groups)
		s.captures.outer, s.captures.inLocation = nil, false
	}
}

// SetLocationCaptures is called when r enters a location, with the match of its
// regex, or nil groups if it has none. Matching a prefix or exact location
// leaves $1-$9 alone, so "server_name ~^(.+)\.example\.com$" can be used in
// "location /". It even brings them back when the request comes from a regex
// location by an internal redirect. Without any to bring back, the groups of that
// location stay, as in nginx.
func SetLocationCaptures(r *http.Request, re *regexp.Regexp, groups []string) {
	s := slotOf(r)
	if s == nil {
		return
	}
	c := &s.captures
	switch {
	case groups != nil:
		if !c.inLocation {
			c.outer, c.inLocation = c.groups, true
		}
		c.set(re, groups)
	case c.inLocation && len(c.outer) > 1:
		c.groups, c.outer, c.inLocation = c.outer, nil, false
	}
}

// Match returns a resolver for a template that belongs to one regex match: the
// groups of that match come first, next resolves every other name.
func Match(re *regexp.Regexp, groups []string, next func(string) string) func(string) string {
	return func(name string) string {
		if v, ok := ownGroup(re, groups, name); ok {
			return v
		}
		return next(name)
	}
}

// ownGroup looks up $1-$9 or a named group in the match of re.
func ownGroup(re *regexp.Regexp, groups []string, name string) (value string, ok bool) {
	if n := groupNumber(name); n > 0 {
		return group(groups, n), true
	}
	for i, s := range re.SubexpNames() {
		if s == name && name != "" {
			return group(groups, i), true
		}
	}
	return "", false
}

// capture looks up $1-$9 or a named group of r.
func capture(r *http.Request, name string) (value string, ok bool) {
	s := slotOf(r)
	n := groupNumber(name)
	if s == nil {
		return "", n > 0
	}
	if n > 0 {
		return group(s.captures.groups, n), true
	}
	value, ok = s.captures.named[name]
	return value, ok
}

func group(groups []string, n int) string {
	if n < len(groups) {
		return groups[n]
	}
	return ""
}

// groupNumber returns n for the variable name "n" of a numbered group, else 0.
func groupNumber(name string) int {
	if len(name) == 1 && isGroupDigit(name[0]) {
		return int(name[0] - '0')
	}
	return 0
}

func isGroupDigit(c byte) bool { return c >= '1' && c <= '9' }
