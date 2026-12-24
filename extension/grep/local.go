package grep

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"regexp"

	"github.com/xlanstar/harness/extension/internal/walk"
	"github.com/xlanstar/harness/extension/internal/workdir"
)

type local struct {
	dir    string
	ignore []string
}

// binaryProbe is how much of a file is checked for a NUL byte, as git does.
const binaryProbe = 8000

// maxText is the longest line text kept: enough for cutLine to see that a
// line is longer than maxLineLength characters, whatever their encoding.
const maxText = 4*maxLineLength + 1

var (
	errBinary  = errors.New("binary file")
	errStopped = errors.New("stopped")
)

func (l local) Grep(ctx context.Context, q Query) iter.Seq2[Line, error] {
	return func(yield func(Line, error) bool) {
		s, err := newSearcher(q, yield)
		if err != nil {
			yield(Line{}, err)
			return
		}
		root, err := workdir.Resolve(l.dir, q.Path)
		if err != nil {
			yield(Line{}, err)
			return
		}
		info, err := os.Stat(root)
		if err != nil {
			yield(Line{}, err)
			return
		}
		if info.IsDir() {
			err = s.searchTree(ctx, root, q.Path, l.ignore)
		} else {
			err = s.searchNamedFile(ctx, root, q.Path, info.Mode())
		}
		if err != nil {
			yield(Line{}, err)
		}
	}
}

type searcher struct {
	re      *regexp.Regexp
	filter  *literalFilter    // nil: every line goes to re
	glob    func(string) bool // nil: every file
	context int
	yield   func(Line, error) bool

	// Reused from file to file, as is before: a reader per file allocated
	// its 64KB buffer for every file of a tree.
	reader *bufio.Reader

	// The context lines around a match in the file being searched.
	before heldLines // kept for the next match
	after  int       // still to yield after the last one
}

func newSearcher(q Query, yield func(Line, error) bool) (*searcher, error) {
	pattern := q.Pattern
	if q.Literal {
		pattern = regexp.QuoteMeta(pattern)
	}
	if q.IgnoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("%w (set literal to search for plain text)", err)
	}
	s := &searcher{
		re:      re,
		filter:  newLiteralFilter(pattern),
		context: q.ContextLines,
		yield:   yield,
		reader:  bufio.NewReaderSize(nil, 64<<10),
		before:  heldLines{max: q.ContextLines},
	}
	if q.Glob != "" {
		if s.glob, err = walk.Glob(q.Glob); err != nil {
			return nil, fmt.Errorf("invalid glob %q: %w", q.Glob, err)
		}
	}
	return s, nil
}

func (s *searcher) matchesGlob(path string) bool {
	return s.glob == nil || s.glob(path)
}

func (s *searcher) matches(line []byte) bool {
	return (s.filter == nil || s.filter.mayMatch(line)) && s.re.Match(line)
}

// searchNamedFile searches the file the model named, at root. Unlike a
// file found in a tree, one that cannot be searched is an error.
func (s *searcher) searchNamedFile(ctx context.Context, root, path string, mode fs.FileMode) error {
	// Only regular files: a FIFO would block past ctx.
	if !mode.IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	err := s.searchFile(ctx, root, walk.Join(path, ""))
	switch {
	case errors.Is(err, errBinary):
		return fmt.Errorf("%s is a binary file", path)
	case errors.Is(err, errStopped):
		return nil
	}
	return err
}

// searchTree searches the files below the directory root, which the model
// named path.
func (s *searcher) searchTree(ctx context.Context, root, path string, ignore []string) error {
	for e, err := range walk.Tree(ctx, root, ignore) {
		if err != nil {
			return err
		}
		if !e.Type().IsRegular() || !s.matchesGlob(e.Path) {
			continue
		}
		// Files that cannot be read and binary files are skipped.
		err := s.searchFile(ctx, filepath.Join(root, filepath.FromSlash(e.Path)), walk.Join(path, e.Path))
		switch {
		case errors.Is(err, errStopped):
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		}
	}
	return nil
}

// searchFile searches the regular file at abs, shown as name. It returns
// errStopped when the consumer stopped.
func (s *searcher) searchFile(ctx context.Context, abs, name string) error {
	f, err := os.Open(abs) //nolint:gosec // G304: searching the model's path is this tool's purpose
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // only read
	s.reader.Reset(f)
	if head, _ := s.reader.Peek(binaryProbe); bytes.IndexByte(head, 0) >= 0 {
		return errBinary
	}
	s.before.clear()
	s.after = 0
	lines := lineReader{r: s.reader}
	for num := 1; ; num++ {
		if num%4096 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		line, readErr := lines.next()
		if len(line) == 0 && readErr != nil {
			return nil // end of file; a read error ends the search of this file
		}
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if err := s.searchLine(name, num, line); err != nil {
			return err
		}
		if readErr != nil {
			return nil
		}
	}
}

// searchLine yields line num of the file shown as name when it matches,
// after the context lines before it, or when it is context itself.
func (s *searcher) searchLine(name string, num int, line []byte) error {
	switch {
	case s.matches(line):
		for held := range s.before.all() {
			if err := s.emit(Line{Path: name, Num: held.num, Text: string(held.text), IsContext: true}); err != nil {
				return err
			}
		}
		s.before.clear()
		s.after = s.context
		return s.emit(Line{Path: name, Num: num, Text: keptText(line)})
	case s.after > 0:
		s.after--
		return s.emit(Line{Path: name, Num: num, Text: keptText(line), IsContext: true})
	case s.context > 0:
		s.before.add(num, line[:min(len(line), maxText)])
	}
	return nil
}

func (s *searcher) emit(l Line) error {
	if !s.yield(l, nil) {
		return errStopped
	}
	return nil
}

// lineReader reads lines of any length.
type lineReader struct {
	r    *bufio.Reader
	long []byte // a line longer than the buffer of r
}

// next returns the next line with its line ending; it is valid until the
// next call. An error may come with the last line.
func (l *lineReader) next() ([]byte, error) {
	line, err := l.r.ReadSlice('\n')
	if !errors.Is(err, bufio.ErrBufferFull) {
		return line, err
	}
	l.long = append(l.long[:0], line...)
	for errors.Is(err, bufio.ErrBufferFull) {
		line, err = l.r.ReadSlice('\n')
		l.long = append(l.long, line...)
	}
	return l.long, err
}

// keptText copies a line, without what the tool would not show.
func keptText(line []byte) string {
	return string(line[:min(len(line), maxText)])
}

// heldLines keeps the last lines of a file before a possible match in a
// ring of buffers reused from line to line: a string per line searched cost
// an allocation for every line when context lines are asked for.
type heldLines struct {
	max   int
	ring  []heldLine // grows up to max, as lines come
	start int        // the oldest line
	n     int
}

type heldLine struct {
	num  int
	text []byte
}

func (h *heldLines) clear() { h.start, h.n = 0, 0 }

// add keeps a copy of text, dropping the oldest line when the ring is full.
func (h *heldLines) add(num int, text []byte) {
	if h.n == len(h.ring) && h.n < h.max {
		h.ring = append(h.ring, heldLine{})
	}
	i := (h.start + h.n) % len(h.ring)
	if h.n == len(h.ring) {
		h.start = (h.start + 1) % len(h.ring)
	} else {
		h.n++
	}
	h.ring[i].num = num
	h.ring[i].text = append(h.ring[i].text[:0], text...)
}

// all yields the lines kept, oldest first.
func (h *heldLines) all() iter.Seq[heldLine] {
	return func(yield func(heldLine) bool) {
		for k := range h.n {
			if !yield(h.ring[(h.start+k)%len(h.ring)]) {
				return
			}
		}
	}
}
