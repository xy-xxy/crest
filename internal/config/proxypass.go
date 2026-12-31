package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"crest/internal/vars"
)

// checkProxyPass validates the URL of an HTTP proxy_pass. Of one with variables
// only the fixed parts are known; whatever could never yield a valid address is
// an error, the rest is checked for each request.
func checkProxyPass(raw string) error {
	invalid := func(why string) error { return fmt.Errorf("invalid proxy_pass URL %q: %s", raw, why) }
	if !strings.Contains(raw, "$") {
		u, err := url.Parse(raw)
		if err != nil {
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err // without the URL, which is in the message already
			}
			return invalid(err.Error())
		}
		if u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
			return invalid("it must be http://host or https://host")
		}
		return nil
	}
	scheme, authority, _, ok := vars.SplitURL(raw)
	if !ok {
		return invalid(`it must contain "://"; a variable cannot stand for the whole URL`)
	}
	if s := strings.ToLower(scheme); s != "http" && s != "https" && !hasVariable(scheme) {
		return invalid("the scheme must be http or https")
	}
	if authority == "" {
		return invalid(`no host after "://"`)
	}
	for _, s := range vars.Parse(authority).Segments() {
		if strings.ContainsAny(s.Lit, "\\#@${} \t\r\n") {
			return invalid(fmt.Sprintf("%q cannot be part of a host", s.Lit))
		}
	}
	return nil
}

func hasVariable(s string) bool {
	for _, seg := range vars.Parse(s).Segments() {
		if seg.Var != "" {
			return true
		}
	}
	return false
}
