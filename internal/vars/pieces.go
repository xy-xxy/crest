package vars

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Piece is a part of the value of a variable. Most values are one piece; that of a
// map is put together from what the configuration says and what the client has sent.
type Piece struct {
	Text string
	// Decoded marks percent-decoded text from the client's URI. A "?" or "&" in it
	// is not a delimiter: "/a%3Fb" arrives in $1 as "/a?b".
	Decoded bool
}

// Join returns the text of all pieces, and whether any of it is decoded.
func Join(pieces []Piece) (text string, decoded bool) {
	if len(pieces) == 1 {
		return pieces[0].Text, pieces[0].Decoded
	}
	var b strings.Builder
	for _, p := range pieces {
		b.WriteString(p.Text)
		decoded = decoded || p.Decoded
	}
	return b.String(), decoded
}

// Pieces is Value for callers that must know where the text comes from. There is
// always at least one piece.
func Pieces(r *http.Request, name string) []Piece {
	if groupNumber(name) == 0 {
		if pieces, ok := mapped(r, name); ok {
			if len(pieces) == 0 {
				return []Piece{{}}
			}
			return pieces
		}
		if v, ok := builtin(r, name); ok {
			return []Piece{{Text: v, Decoded: decodedBuiltin(name)}}
		}
	}
	v, ok := capture(r, name)
	return []Piece{{Text: v, Decoded: ok}}
}

// decodedBuiltin reports whether a built-in variable holds decoded text. $args and
// $request_uri do not: they are passed on as the client has encoded them.
func decodedBuiltin(name string) bool {
	switch name {
	case "uri", "document_uri", "request_filename", "fastcgi_script_name", "fastcgi_path_info":
		return true
	}
	return strings.HasPrefix(name, "arg_")
}

// Pieces expands the template like Expand. Its own text is not decoded.
func (t *Template) Pieces(resolve func(string) []Piece) []Piece {
	out := make([]Piece, 0, len(t.segs))
	for _, s := range t.segs {
		if s.Var == "" {
			out = append(out, Piece{Text: s.Lit})
		} else {
			out = append(out, resolve(s.Var)...)
		}
	}
	return out
}

// MatchPieces is Match for Template.Pieces, with the variables of r behind the
// groups. decoded says whether the text that re has matched was.
func MatchPieces(re *regexp.Regexp, groups []string, decoded bool, r *http.Request) func(string) []Piece {
	return func(name string) []Piece {
		if v, ok := ownGroup(re, groups, name); ok {
			return []Piece{{Text: v, Decoded: decoded}}
		}
		return Pieces(r, name)
	}
}

// QueryText returns the piece for use in a query string. Decoded text is encoded
// again, so that a client cannot add a parameter with "%26admin=1".
func (p Piece) QueryText() string {
	if p.Decoded {
		return EscapeQuery(p.Text, "#%&+;")
	}
	return p.Text
}

// EscapeQuery encodes the characters in special, and all that would break the
// request line or a header.
func EscapeQuery(s, special string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= ' ' || c >= 0x7f || c == '"' || c == '<' || c == '>' || strings.IndexByte(special, c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}
