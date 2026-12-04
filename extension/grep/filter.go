package grep

import (
	"bytes"
	"regexp/syntax"
	"unicode"
	"unicode/utf8"
)

// literalFilter rejects most lines a pattern cannot match long before the
// regexp would: every match contains its literal. Go's regexp only skips
// ahead to a literal prefix, and not at all when case is ignored, which
// made a (?i) search about 25 times slower per line.
type literalFilter struct {
	literal  []byte // lower case when isFolded
	isFolded bool   // ASCII case is ignored
	lowered  []byte // reused for the line in lower case
}

// maxFilteredLine bounds the lines lowered for a folded literal, so that
// one huge line does not stay held by the search; longer lines go to the
// regexp alone.
const maxFilteredLine = 64 << 10

// newLiteralFilter returns nil when the pattern has no literal that every
// match contains.
func newLiteralFilter(pattern string) *literalFilter {
	re, err := syntax.Parse(pattern, syntax.Perl) // as regexp.Compile does
	if err != nil {
		return nil
	}
	var f literalFilter
	for _, lit := range requiredLiterals(re, nil) {
		for _, run := range exactRuns(lit) {
			if len(run) > len(f.literal) {
				f.literal, f.isFolded = run, lit.Flags&syntax.FoldCase != 0
			}
		}
	}
	if len(f.literal) == 0 {
		return nil
	}
	if f.isFolded {
		f.literal = bytes.ToLower(f.literal)
	}
	return &f
}

// mayMatch is false only for lines the pattern does not match.
func (f *literalFilter) mayMatch(line []byte) bool {
	if !f.isFolded {
		return bytes.Contains(line, f.literal)
	}
	if len(line) > maxFilteredLine {
		return true
	}
	f.lowered = append(f.lowered[:0], line...)
	for i, c := range f.lowered {
		if 'A' <= c && c <= 'Z' {
			f.lowered[i] = c + 'a' - 'A'
		}
	}
	return bytes.Contains(f.lowered, f.literal)
}

// requiredLiterals appends to lits the literals of re that every match of
// it contains.
func requiredLiterals(re *syntax.Regexp, lits []*syntax.Regexp) []*syntax.Regexp {
	switch re.Op {
	case syntax.OpLiteral:
		return append(lits, re)
	case syntax.OpCapture, syntax.OpPlus:
		return requiredLiterals(re.Sub[0], lits)
	case syntax.OpRepeat:
		if re.Min >= 1 {
			return requiredLiterals(re.Sub[0], lits)
		}
	case syntax.OpConcat:
		for _, sub := range re.Sub {
			lits = requiredLiterals(sub, lits)
		}
	}
	return lits
}

// exactRuns splits a literal into the runs of runes that a match holds as
// these very bytes, ASCII case aside when the literal folds case. Other
// runes are left out: U+FFFD also matches an invalid byte, and a folded
// letter such as k also matches the Kelvin sign.
func exactRuns(lit *syntax.Regexp) [][]byte {
	isFolded := lit.Flags&syntax.FoldCase != 0
	var runs [][]byte
	var run []byte
	for _, r := range lit.Rune {
		isExact := utf8.ValidRune(r) && r != utf8.RuneError
		if isFolded {
			isExact = foldsInASCII(r)
		}
		if !isExact {
			runs, run = append(runs, run), nil
			continue
		}
		run = utf8.AppendRune(run, r)
	}
	return append(runs, run)
}

// foldsInASCII reports whether r and every rune it matches when case is
// ignored are ASCII.
func foldsInASCII(r rune) bool {
	for f := r; ; {
		if f >= utf8.RuneSelf {
			return false
		}
		if f = unicode.SimpleFold(f); f == r {
			return true
		}
	}
}
