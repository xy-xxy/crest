package handler

import (
	"regexp"
	"strings"
	"testing"
)

func TestSubFilterOverlapAcrossFlush(t *testing.T) {
	for _, tc := range []struct {
		name          string
		rules, chunks []string
		want          string
	}{
		{"fallback", []string{"ababac", "X", ""}, []string{"ab", "aba", "bac"}, "abX"},
		{"once", []string{"ababac", "X", "io"}, []string{"İ", "aB", "AbA", "baC", "Ⱥab", "abac", "İaba"}, "İaBXȺababacİaba"},
		// "ab" from the fallback, "aba" from the replacement and a
		// following "c" together complete the second rule.
		{"chain", []string{"ababac", "aba", "i", "ababac", "done", "i"},
			[]string{"Ⱥab", "aba", "bac", "cİ", "Ⱥababa", "bac", "cİ"}, "ȺdoneİȺdoneİ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := subRules(t, tc.rules...)
			for _, chunks := range [][]string{tc.chunks, eachByte(strings.Join(tc.chunks, ""))} {
				if got := runSub(cfg, chunks...).Body.String(); got != tc.want {
					t.Errorf("chunks %q: got %q, want %q", chunks, got, tc.want)
				}
			}
		})
	}
}

func TestSubFilterZeroWidthRegexp(t *testing.T) {
	for _, pattern := range []string{"^", "$", `\b`, "a*", "(?m)^", "(?m)$"} {
		re := regexp.MustCompile(pattern)
		for _, flags := range []string{"r", "ro"} {
			t.Run(pattern+"/"+flags, func(t *testing.T) {
				cfg := subRules(t, pattern, "|", flags)
				for _, body := range []string{"", "aa", "aab a\n", "汉aȺb\na中", "İ\xffa a"} {
					first := true
					want := re.ReplaceAllStringFunc(body, func(s string) string {
						if flags == "ro" && !first {
							return s
						}
						first = false
						return "|"
					})
					// For the empty body these are an explicit Write of
					// zero bytes and returning with an implicit 200.
					for _, chunks := range [][]string{{body}, eachByte(body)} {
						if got := runSub(cfg, chunks...).Body.String(); got != want {
							t.Errorf("%q (%d writes): got %q, want %q", body, len(chunks), got, want)
						}
					}
				}
			})
		}
	}
}
