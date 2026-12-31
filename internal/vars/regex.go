package vars

import (
	"regexp"
	"strings"
)

// CompileRegexp compiles a regular expression from a configuration. nginx uses
// PCRE, whose named groups are usually written (?<name>...); Go only accepts
// (?P<name>...) up to version 1.21, so they are translated first.
func CompileRegexp(expr string, ignoreCase bool) (*regexp.Regexp, error) {
	expr = translateNamedGroups(expr)
	if ignoreCase {
		expr = "(?i)" + expr
	}
	return regexp.Compile(expr)
}

// translateNamedGroups rewrites (?<name> and (?'name' to (?P<name>. Escaped
// characters, \Q...\E and character classes are copied as they are, and so are
// the lookbehinds (?<= and (?<!, which Go then rejects.
func translateNamedGroups(expr string) string {
	if !strings.Contains(expr, "(?<") && !strings.Contains(expr, "(?'") {
		return expr
	}
	var b strings.Builder
	for i := 0; i < len(expr); {
		n := 1 // bytes to copy
		switch expr[i] {
		case '\\':
			n = 2
			if strings.HasPrefix(expr[i:], `\Q`) {
				n = len(expr) - i
				if end := strings.Index(expr[i:], `\E`); end >= 0 {
					n = end + 2
				}
			}
		case '[':
			n = classLen(expr[i:])
		case '(':
			if name := groupName(expr[i:]); name != "" {
				b.WriteString("(?P<" + name + ">")
				i += len(name) + len("(?<>")
				continue
			}
		}
		if n > len(expr)-i {
			n = len(expr) - i
		}
		b.WriteString(expr[i : i+n])
		i += n
	}
	return b.String()
}

// groupName returns the name of the PCRE named group s starts with, or "".
func groupName(s string) string {
	end := ">"
	switch {
	case strings.HasPrefix(s, "(?<"):
	case strings.HasPrefix(s, "(?'"):
		end = "'"
	default:
		return ""
	}
	name, _, ok := strings.Cut(s[3:], end)
	if !ok || name == "" || name[0] >= '0' && name[0] <= '9' {
		return ""
	}
	for i := 0; i < len(name); i++ {
		if !isNameChar(name[i]) {
			return ""
		}
	}
	return name
}

// classLen returns the length of the character class s starts with. A "]" right
// after the opening bracket is a member, and [:alpha:] may be nested.
func classLen(s string) int {
	i := 1
	if i < len(s) && s[i] == '^' {
		i++
	}
	if i < len(s) && s[i] == ']' {
		i++
	}
	for i < len(s) {
		switch {
		case s[i] == '\\':
			i += 2
			continue
		case s[i] == ']':
			return i + 1
		case strings.HasPrefix(s[i:], "[:"):
			if end := strings.Index(s[i:], ":]"); end >= 0 {
				i += end + 2
				continue
			}
		}
		i++
	}
	return len(s)
}
