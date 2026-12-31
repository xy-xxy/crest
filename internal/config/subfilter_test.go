package config

import (
	"reflect"
	"strings"
	"testing"
)

// withoutLines clears the source lines, the only thing the front-ends may differ in.
func withoutLines(f SubFilter) SubFilter {
	rules := append([]SubFilterRule(nil), f.Rules...)
	for i := range rules {
		rules[i].Line = 0
	}
	f.Rules = rules
	return f
}

func TestSubFilterFrontEndsAgree(t *testing.T) {
	yes, no := true, false
	nginx, err := loadNginx(t, `http {
		sub_filter 'http://a' 'https://$host';
		sub_filter_once off;
		sub_filter_types text/css application/json;
		sub_filter_last_modified on;
		server {
			sub_filter_types *;
			sub_filter A b exact;
			sub_filter A2 b case_sensitive;
			sub_filter '(\d+)\.x' '$1' regex;
			sub_filter '(?<n>a)' '$n' regex_i;
			location / {
				subs_filter a "";
				subs_filter a b i;
				subs_filter a b ro;
				subs_filter a b gir;
				sub_filter_once on;
				sub_filter_last_modified off;
			}
		}
	}`)
	if err != nil {
		t.Fatal(err)
	}
	fromYAML, err := LoadYAML([]byte(`
http:
  sub_filters: {from: 'http://a', to: 'https://$host'}
  sub_filter_once: false
  sub_filter_types: [text/css, application/json]
  sub_filter_last_modified: true
  servers:
    - sub_filter_types: ["*"]
      sub_filters:
        - {from: A, to: b, match: exact}
        - {from: A2, to: b, case_insensitive: false}
        - {from: '(\d+)\.x', to: $1, regex: true}
        - {from: '(?<n>a)', to: $n, match: regex_i}
      locations:
        - path: /
          sub_filters:
            - {from: a, to: "", match: exact, once: false}
            - {from: a, to: b, match: sub_i, once: false}
            - {from: a, to: b, match: regex, regex: true, once: true}
            - {from: a, to: b, regex: true, case_insensitive: true, once: false}
          sub_filter_once: true
          sub_filter_last_modified: false
`))
	if err != nil {
		t.Fatal(err)
	}
	scopes := func(c *Config) []SubFilter {
		sv := c.HTTP.Servers[0]
		return []SubFilter{withoutLines(c.HTTP.SubFilter), withoutLines(sv.SubFilter), withoutLines(sv.Locations[0].SubFilter)}
	}
	want := []SubFilter{
		{Once: &no, Types: []string{"text/css", "application/json"}, LastModified: &yes,
			Rules: []SubFilterRule{{From: "http://a", To: "https://$host", IgnoreCase: true}}},
		{Types: []string{"*"}, Rules: []SubFilterRule{
			{From: "A", To: "b"}, {From: "A2", To: "b"},
			{From: `(\d+)\.x`, To: "$1", Regex: true}, {From: "(?<n>a)", To: "$n", Regex: true, IgnoreCase: true},
		}},
		{Once: &yes, LastModified: &no, Rules: []SubFilterRule{
			{From: "a", To: "", Once: &no}, {From: "a", To: "b", IgnoreCase: true, Once: &no},
			{From: "a", To: "b", Regex: true, Once: &yes}, {From: "a", To: "b", Regex: true, IgnoreCase: true, Once: &no},
		}},
	}
	for i, name := range []string{"http", "server", "location"} {
		if got := scopes(nginx)[i]; !reflect.DeepEqual(got, want[i]) {
			t.Errorf("nginx %s: %+v, want %+v", name, got, want[i])
		}
		if got := scopes(fromYAML)[i]; !reflect.DeepEqual(got, want[i]) {
			t.Errorf("YAML %s: %+v, want %+v", name, got, want[i])
		}
	}
	if len(nginx.Warnings) > 0 {
		t.Errorf("warnings: %q", nginx.Warnings)
	}
	if line := fromYAML.HTTP.Servers[0].SubFilter.Rules[1].Line; line != 11 {
		t.Errorf("line of a YAML rule = %d", line)
	}
}

func TestSubFilterInherit(t *testing.T) {
	yes, no := true, false
	outer := SubFilter{Rules: []SubFilterRule{{From: "a"}, {From: "b"}}, Once: &no, Types: []string{"text/css"}, LastModified: &yes}
	if got := (SubFilter{}).Inherit(outer); !reflect.DeepEqual(got, outer) {
		t.Errorf("an empty scope: %+v", got)
	}
	inner := SubFilter{Rules: []SubFilterRule{{From: "c"}}}
	if got := inner.Inherit(outer); len(got.Rules) != 1 || got.Rules[0].From != "c" || got.Once != &no || got.LastModified != &yes || len(got.Types) != 1 {
		t.Errorf("a scope with a rule: %+v", got)
	}
	inner = SubFilter{Once: &yes, Types: []string{"*"}, LastModified: &no}
	if got := inner.Inherit(outer); len(got.Rules) != 2 || got.Once != &yes || got.Types[0] != "*" || got.LastModified != &no {
		t.Errorf("a scope without rules: %+v", got)
	}

	c, err := loadNginx(t, `http { server { location / { sub_filter a b; sub_filter_once off; location /in/ { sub_filter_types *; } } } }`)
	if err != nil {
		t.Fatal(err)
	}
	if in := c.HTTP.Servers[0].Locations[1]; in.Pattern != "/in/" || len(in.SubFilter.Rules) != 1 || in.SubFilter.Once == nil || in.SubFilter.Types[0] != "*" {
		t.Errorf("nested location: %+v", in.SubFilter)
	}
}

func TestSubFilterErrors(t *testing.T) {
	for _, c := range []struct{ directive, want string }{
		{`sub_filter a;`, "needs a pattern"},
		{`sub_filter a b regex x;`, "needs a pattern"},
		{`sub_filter "" b;`, "empty pattern"},
		{`sub_filter "" b regex;`, "empty pattern"},
		{`subs_filter "" b g;`, "empty pattern"},
		{`sub_filter a b r;`, `unknown flag "r"`},
		{`sub_filter a b sub_i;`, `unknown flag "sub_i"`},
		{`sub_filter a b "";`, `unknown flag ""`},
		{`subs_filter a b rx;`, `unknown flag 'x' in "rx"`},
		{`subs_filter a b regex;`, `unknown flag 'e'`},
		{`sub_filter_once yes;`, `"on" or "off"`},
		{`sub_filter_last_modified;`, `"on" or "off"`},
		{`sub_filter_types;`, "at least one MIME type"},
	} {
		for _, conf := range []string{
			"http { " + c.directive + " server { } }",
			"http { server { " + c.directive + " } }",
			"http { server { location / { " + c.directive + " } } }",
		} {
			if _, err := loadNginx(t, conf); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: error %v, want %q", conf, err, c.want)
			}
		}
	}
	for _, c := range []struct{ rules, want string }{
		{"{to: b}", "sub_filters: needs a from"},
		{"[{from: a, to: b}, {from: '', to: b}]", "sub_filters[1]: needs a from"},
		{"[{from: a}]", "sub_filters[0]: needs a to"},
		{"[{from: a, to: b, flag: r}]", "flag: unknown field"},
		{"[{from: a, to: b, match: r}]", `unknown match "r"`},
		{"[{from: a, to: b, match: regex, regex: false}]", "contradicts"},
		{"[{from: a, to: b, match: exact, regex: true}]", "contradicts"},
		{"[{from: a, to: b, match: regex, case_insensitive: true}]", "contradicts"},
		{"[{from: a, to: b, once: maybe}]", "sub_filters[0]: once"},
		{"[a]", "sub_filters[0]: must be a mapping"},
		{"a", "must be a list"},
	} {
		src := "http:\n  sub_filters: " + c.rules + "\n  servers: [{listen: [80]}]\n"
		if _, err := LoadYAML([]byte(src)); err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("%s: error %v, want %q", c.rules, err, c.want)
		}
	}
}

func TestSubFilterYAMLAlias(t *testing.T) {
	c, err := LoadYAML([]byte("http:\n  sub_filters: &all [&one {from: a, to: b}]\n  servers:\n    - {sub_filters: *all}\n    - {sub_filters: [{from: c, to: d}, *one]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a, b := c.HTTP.Servers[0].SubFilter.Rules, c.HTTP.Servers[1].SubFilter.Rules; len(a) != 1 || len(b) != 2 || b[1].From != "a" {
		t.Errorf("got %+v and %+v", a, b)
	}
}
