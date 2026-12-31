package config

import (
	"errors"
	"fmt"

	"gopkg.in/yaml.v3"
)

// SubFilter holds one scope's response body replacements: the directives of
// ngx_http_sub_module, plus regular expressions and subs_filter.
type SubFilter struct {
	Rules        []SubFilterRule // applied in order; empty = inherit
	Once         *bool           // sub_filter_once; nil = inherit, default on
	Types        []string        // sub_filter_types, besides text/html; empty = inherit
	LastModified *bool           // sub_filter_last_modified; nil = inherit, default off
}

// SubFilterRule is one sub_filter or subs_filter directive.
type SubFilterRule struct {
	From       string // fixed text, or a regular expression
	To         string // variable template
	Regex      bool
	IgnoreCase bool
	Once       *bool // nil = as sub_filter_once says
	Line       int
}

// Inherit fills what f leaves unset from the enclosing scope. A scope with a rule
// of its own replaces all outer ones, like add_header.
func (f SubFilter) Inherit(outer SubFilter) SubFilter {
	if len(f.Rules) == 0 {
		f.Rules = outer.Rules
	}
	if f.Once == nil {
		f.Once = outer.Once
	}
	if len(f.Types) == 0 {
		f.Types = outer.Types
	}
	if f.LastModified == nil {
		f.LastModified = outer.LastModified
	}
	return f
}

// subFilterMatch is the third argument of sub_filter, and "match" in YAML.
type subFilterMatch struct{ regex, ignoreCase bool }

var subFilterMatches = map[string]subFilterMatch{
	"sub_i":   {ignoreCase: true}, // YAML only: what sub_filter does without one
	"exact":   {},
	"regex":   {regex: true},
	"regex_i": {regex: true, ignoreCase: true},
}

// parseSubFilter applies one sub_filter* or subs_filter directive to a scope.
func parseSubFilter(f *SubFilter, d *Directive) error {
	var err error
	switch d.Name {
	case "sub_filter_once":
		f.Once, err = parseOnOff(d)
	case "sub_filter_last_modified":
		f.LastModified, err = parseOnOff(d)
	case "sub_filter_types":
		if len(d.Args) == 0 {
			return errDirective(d, "needs at least one MIME type")
		}
		f.Types = append(f.Types, d.Args...)
	default:
		var r SubFilterRule
		if r, err = parseSubFilterRule(d); err == nil {
			f.Rules = append(f.Rules, r)
		}
	}
	return err
}

func parseSubFilterRule(d *Directive) (SubFilterRule, error) {
	var r SubFilterRule
	if len(d.Args) < 2 || len(d.Args) > 3 {
		return r, errDirective(d, "needs a pattern, a replacement and at most one flag")
	}
	r = SubFilterRule{From: d.Args[0], To: d.Args[1], Line: d.Line}
	if r.From == "" {
		return r, errDirective(d, "has an empty pattern")
	}
	flag := ""
	if len(d.Args) == 3 {
		flag = d.Args[2]
	}
	if d.Name == "subs_filter" {
		// The flags of ngx_http_substitutions_filter_module. Unlike sub_filter,
		// it replaces every occurrence and minds the case unless told otherwise.
		once := false
		for _, c := range flag {
			switch c {
			case 'r':
				r.Regex = true
			case 'i':
				r.IgnoreCase = true
			case 'o':
				once = true
			case 'g':
				once = false
			default:
				return r, errDirective(d, fmt.Sprintf("has an unknown flag %q in %q (use r, i, o and g)", c, flag))
			}
		}
		r.Once = &once
		return r, nil
	}
	m := subFilterMatches["sub_i"]
	if len(d.Args) == 3 {
		if flag == "case_sensitive" {
			flag = "exact"
		}
		var ok bool
		if m, ok = subFilterMatches[flag]; !ok || flag == "sub_i" {
			return r, errDirective(d, fmt.Sprintf("has an unknown flag %q (use regex, regex_i or exact)", flag))
		}
	}
	r.Regex, r.IgnoreCase = m.regex, m.ignoreCase
	return r, nil
}

// ---- YAML -----------------------------------------------------------------

// yamlSubFilter is the sub_filter part of yamlCommon.
type yamlSubFilter struct {
	Rules        yamlSubFilterRules `yaml:"sub_filters"`
	Once         *bool              `yaml:"sub_filter_once"`
	Types        []string           `yaml:"sub_filter_types"`
	LastModified *bool              `yaml:"sub_filter_last_modified"`
}

func (y *yamlSubFilter) convert() SubFilter {
	return SubFilter{Rules: y.Rules, Once: y.Once, Types: y.Types, LastModified: y.LastModified}
}

// yamlSubFilterRules accepts a list of rules, or a single one.
type yamlSubFilterRules []SubFilterRule

func (rs *yamlSubFilterRules) UnmarshalYAML(node *yaml.Node) error {
	*rs = nil
	entries := []*yaml.Node{node}
	switch node.Kind {
	case yaml.MappingNode:
	case yaml.SequenceNode:
		entries = node.Content
	default:
		return fmt.Errorf("line %d: sub_filters must be a list of {from, to}", node.Line)
	}
	for i, n := range entries {
		r, err := subFilterRuleFromYAML(n)
		if err != nil {
			entry := "sub_filters"
			if node.Kind == yaml.SequenceNode {
				entry = fmt.Sprintf("sub_filters[%d]", i)
			}
			if err == errNullEntry {
				err = nullEntryError(entry)
			} else {
				err = fmt.Errorf("%s: %w", entry, err)
			}
			return fmt.Errorf("line %d: %w", n.Line, err)
		}
		*rs = append(*rs, r)
	}
	return nil
}

var errNullEntry = errors.New("null entry")

// subFilterRuleFromYAML reads one rule. A custom unmarshaler is outside the
// decoder's KnownFields check, so unknown keys are rejected here.
func subFilterRuleFromYAML(n *yaml.Node) (SubFilterRule, error) {
	var r SubFilterRule
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	if n.ShortTag() == "!!null" {
		return r, errNullEntry
	}
	if n.Kind != yaml.MappingNode {
		return r, errors.New("must be a mapping with from and to")
	}
	r.Line = n.Line
	fields := map[string]yaml.Node{}
	if err := n.Decode(&fields); err != nil {
		return r, err
	}
	var to, match *string
	var regex, ignoreCase *bool
	for _, key := range sortedKeys(fields) {
		v := fields[key]
		var err error
		switch key {
		case "from":
			err = v.Decode(&r.From)
		case "to":
			err = v.Decode(&to)
		case "match":
			err = v.Decode(&match)
		case "regex":
			err = v.Decode(&regex)
		case "case_insensitive":
			err = v.Decode(&ignoreCase)
		case "once":
			err = v.Decode(&r.Once)
		default:
			err = errors.New("unknown field")
		}
		if err != nil {
			return r, fmt.Errorf("%s: %w", key, err)
		}
	}
	if r.From == "" {
		return r, errors.New("needs a from that is not empty")
	}
	if to == nil {
		return r, errors.New(`needs a to; write to: "" to delete the text`)
	}
	r.To = *to
	if match != nil {
		m, ok := subFilterMatches[*match]
		if !ok {
			return r, fmt.Errorf("unknown match %q (use sub_i, exact, regex or regex_i)", *match)
		}
		if regex != nil && *regex != m.regex || ignoreCase != nil && *ignoreCase != m.ignoreCase {
			return r, fmt.Errorf("match: %s contradicts regex or case_insensitive; leave one of them out", *match)
		}
		r.Regex, r.IgnoreCase = m.regex, m.ignoreCase
		return r, nil
	}
	r.Regex = regex != nil && *regex
	r.IgnoreCase = !r.Regex
	if ignoreCase != nil {
		r.IgnoreCase = *ignoreCase
	}
	return r, nil
}
