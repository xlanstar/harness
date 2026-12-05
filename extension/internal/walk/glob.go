package walk

import (
	"path"
	"regexp"
	"strings"
)

// Glob compiles a pattern of the find and grep tools into a matcher of
// paths relative to the root of a walk. A pattern without a slash matches
// names at any depth; one with a slash matches the whole path, and a
// leading "/" or "./" is dropped. Besides the gitignore syntax, {a,b}
// matches either alternative.
func Glob(pattern string) (func(p string) bool, error) {
	pattern = strings.TrimPrefix(strings.TrimPrefix(pattern, "./"), "/")
	m, err := compileGlob(pattern, true)
	if err != nil {
		return nil, err
	}
	if strings.Contains(pattern, "/") {
		return m, nil
	}
	return func(p string) bool { return m(path.Base(p)) }, nil
}

// compileGlob translates a glob into a matcher of slash-separated paths: * and
// ? do not match a slash, ** as a whole path element matches any number of
// directories, [...] is a character class ([!...] negated), and a
// backslash escapes the next character. With braces, {a,b} matches either
// alternative.
func compileGlob(pattern string, allowBraces bool) (func(string) bool, error) {
	meta := `*?[\`
	if allowBraces {
		meta += "{"
	}
	if !strings.ContainsAny(pattern, meta) {
		return func(s string) bool { return s == pattern }, nil
	}
	// The common *.ext as a suffix test.
	if suffix, ok := strings.CutPrefix(pattern, "*"); ok && !strings.ContainsAny(suffix, meta+"/") {
		return func(s string) bool {
			return strings.HasSuffix(s, suffix) && !strings.Contains(s[:len(s)-len(suffix)], "/")
		}, nil
	}
	re, err := regexp.Compile(globRegexp(pattern, allowBraces))
	if err != nil {
		return nil, err
	}
	return re.MatchString, nil
}

// globRegexp returns the regular expression of a glob (see compileGlob).
func globRegexp(p string, allowBraces bool) string {
	var b strings.Builder
	b.WriteString(`^`)
	var depth int // open braces
	for i := 0; i < len(p); i++ {
		c := p[i]
		isOpeningBrace := allowBraces && c == '{'
		isInBraces := allowBraces && depth > 0
		switch {
		case strings.HasPrefix(p[i:], "**"):
			end := i + 2
			isWholeElement := (i == 0 || p[i-1] == '/') && (end == len(p) || p[end] == '/')
			switch {
			case isWholeElement && end == len(p):
				b.WriteString(`.*`)
			case isWholeElement:
				b.WriteString(`(?:.*/)?`)
				end++ // the slash
			default:
				b.WriteString(`[^/]*`)
			}
			i = end - 1
		case c == '*':
			b.WriteString(`[^/]*`)
		case c == '?':
			b.WriteString(`[^/]`)
		case c == '\\' && i+1 < len(p):
			i++
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
		case c == '[':
			class, n := charClass(p[i:])
			if n == 0 {
				b.WriteString(`\[`)
				continue
			}
			b.WriteString(class)
			i += n - 1
		case isOpeningBrace && braceCloses(p[i:]):
			b.WriteString(`(?:`)
			depth++
		case isInBraces && c == ',':
			b.WriteString(`|`)
		case isInBraces && c == '}':
			b.WriteString(`)`)
			depth--
		default:
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
		}
	}
	b.WriteString(`$`)
	return b.String()
}

// charClass translates the character class at the start of p and returns
// it with the length it spans in p; 0 when the bracket is not closed. A
// class never matches a slash.
func charClass(p string) (string, int) {
	i := 1
	var b strings.Builder
	b.WriteString(`[`)
	isNegated := strings.HasPrefix(p[i:], "!") || strings.HasPrefix(p[i:], "^")
	if isNegated {
		b.WriteString(`^/`)
		i++
	}
	for isFirst := true; i < len(p); isFirst = false {
		c := p[i]
		switch {
		case c == ']' && !isFirst:
			b.WriteString(`]`)
			return b.String(), i + 1
		case c == '\\' && i+1 < len(p):
			i++
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
		case c == '-':
			b.WriteByte('-')
		case c < 0x80 && !isAlnum(c):
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
		i++
	}
	return "", 0
}

func isAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

func braceCloses(p string) bool {
	var depth int
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '\\':
			i++
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return true
			}
		}
	}
	return false
}
