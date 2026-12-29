package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const maxIncludeDepth = 32

type includeExpander struct {
	baseDir  string
	stack    []string // canonical paths of active ancestors (for cycle detection)
	stackRaw []string // display paths corresponding to stack
	included map[string]bool
}

// expandIncludes resolves all nginx "include" directives across every block
// context (main, http, server, location, upstream, stream, map, ...).
// Relative patterns resolve against baseDir (the main config file's directory,
// matching nginx's conf_prefix semantics). Glob patterns matching zero files
// succeed quietly; literal file paths that do not exist return an error, except
// for nginx's stock FastCGI parameter files (see builtinInclude).
func expandIncludes(ds []Directive, mainPath, baseDir string) ([]Directive, []string, error) {
	exp := &includeExpander{
		baseDir:  baseDir,
		included: map[string]bool{},
	}
	if mainPath != "" {
		exp.stack = append(exp.stack, canonicalPath(mainPath))
		exp.stackRaw = append(exp.stackRaw, mainPath)
	}
	out, err := exp.expandBlock(ds)
	if err != nil {
		return nil, nil, err
	}
	var inc []string
	if len(exp.included) > 0 {
		inc = make([]string, 0, len(exp.included))
		for p := range exp.included {
			inc = append(inc, p)
		}
		sort.Strings(inc)
	}
	return out, inc, nil
}

func (e *includeExpander) expandBlock(ds []Directive) ([]Directive, error) {
	out := make([]Directive, 0, len(ds))
	for i := range ds {
		d := ds[i]
		if d.Name == "include" {
			if d.Block != nil || len(d.Args) != 1 {
				return nil, errDirective(&d, "needs exactly one file or glob pattern")
			}
			rawPat := d.Args[0]
			var matches []string
			if hasGlobMeta(rawPat) {
				globPat := rawPat
				if !filepath.IsAbs(rawPat) {
					globPat = filepath.Join(escapeGlobMeta(e.baseDir), rawPat)
				}
				ms, err := filepath.Glob(globPat)
				if err != nil {
					return nil, errDirective(&d, fmt.Sprintf("invalid glob pattern %q: %v", rawPat, err))
				}
				sort.Strings(ms)
				for _, m := range ms {
					if fi, err := os.Stat(m); err == nil && fi.IsDir() {
						continue
					}
					matches = append(matches, m)
				}
			} else {
				pat := rawPat
				if !filepath.IsAbs(pat) {
					pat = filepath.Join(e.baseDir, pat)
				}
				matches = []string{pat}
			}
			for _, m := range matches {
				sub, err := e.loadOne(&d, m)
				if err != nil {
					return nil, err
				}
				out = append(out, sub...)
			}
			continue
		}
		if d.Block != nil {
			sub, err := e.expandBlock(d.Block)
			if err != nil {
				return nil, err
			}
			d.Block = sub
		}
		out = append(out, d)
	}
	return out, nil
}

func (e *includeExpander) loadOne(incDir *Directive, path string) ([]Directive, error) {
	canon := canonicalPath(path)
	for idx, active := range e.stack {
		if active == canon {
			chain := append(append([]string(nil), e.stackRaw[idx:]...), path)
			return nil, errDirective(incDir, fmt.Sprintf("include cycle detected: %s", strings.Join(chain, " -> ")))
		}
	}
	if len(e.stack) >= maxIncludeDepth {
		return nil, errDirective(incDir, fmt.Sprintf("include nesting exceeds limit (%d)", maxIncludeDepth))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !hasGlobMeta(incDir.Args[0]) {
			if ds, ok, err := builtinInclude(path, err); ok {
				return ds, err
			}
		}
		return nil, errDirective(incDir, err.Error())
	}
	sub, err := Parse(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	stampFile(sub, path)
	e.included[path] = true

	e.stack = append(e.stack, canon)
	e.stackRaw = append(e.stackRaw, path)
	expanded, err := e.expandBlock(sub)
	e.stack = e.stack[:len(e.stack)-1]
	e.stackRaw = e.stackRaw[:len(e.stackRaw)-1]
	if err != nil {
		return nil, err
	}
	return expanded, nil
}

func stampFile(ds []Directive, file string) {
	for i := range ds {
		ds[i].File = file
		if ds[i].Block != nil {
			stampFile(ds[i].Block, file)
		}
	}
}

func hasGlobMeta(p string) bool {
	return strings.ContainsAny(p, "*?[")
}

// escapeGlobMeta escapes filepath.Glob metacharacters in a literal directory
// path so metacharacters in baseDir (e.g. "Downloads/crest[1]", "[prod]", or
// an unclosed "[draft") are matched literally when joined with a relative glob.
func escapeGlobMeta(p string) string {
	return escapeGlobMetaForOS(p, runtime.GOOS)
}

func escapeGlobMetaForOS(p, goos string) string {
	var b strings.Builder
	b.Grow(len(p) + 8)
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '\\':
			if goos != "windows" {
				b.WriteString(`\\`)
			} else {
				b.WriteByte('\\')
			}
		case '[':
			b.WriteString("[[]")
		case '*':
			b.WriteString("[*]")
		case '?':
			b.WriteString("[?]")
		default:
			b.WriteByte(p[i])
		}
	}
	return b.String()
}

func canonicalPath(p string) string {
	abs := p
	if a, err := filepath.Abs(p); err == nil {
		abs = a
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(abs)
}
