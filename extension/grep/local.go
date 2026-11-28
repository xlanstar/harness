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

	"github.com/futurenestit/harness/extension/internal/walk"
	"github.com/futurenestit/harness/extension/internal/workdir"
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
	glob    func(string) bool // nil: every file
	context int
	yield   func(Line, error) bool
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
	s := &searcher{re: re, context: q.ContextLines, yield: yield}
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
	for e, err := range walk.Walk(ctx, root, ignore) {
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
	r := bufio.NewReaderSize(f, 64<<10)
	if head, _ := r.Peek(binaryProbe); bytes.IndexByte(head, 0) >= 0 {
		return errBinary
	}
	var (
		before []Line // context lines kept for the next match
		after  int    // context lines still to yield after a match
		long   []byte // a line longer than the reader's buffer
	)
	emit := func(l Line) error {
		if !s.yield(l, nil) {
			return errStopped
		}
		return nil
	}
	for num := 1; ; num++ {
		if num%4096 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			long = append(long[:0], line...)
			for errors.Is(err, bufio.ErrBufferFull) {
				line, err = r.ReadSlice('\n')
				long = append(long, line...)
			}
			line = long
		}
		if len(line) == 0 && err != nil {
			return nil // end of file; a read error ends the search of this file
		}
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		switch {
		case s.re.Match(line):
			for _, l := range before {
				if err := emit(l); err != nil {
					return err
				}
			}
			before = before[:0]
			if err := emit(Line{Path: name, Num: num, Text: keptText(line)}); err != nil {
				return err
			}
			after = s.context
		case after > 0:
			if err := emit(Line{Path: name, Num: num, Text: keptText(line), IsContext: true}); err != nil {
				return err
			}
			after--
		case s.context > 0:
			if len(before) == s.context {
				before = append(before[:0], before[1:]...)
			}
			before = append(before, Line{Path: name, Num: num, Text: keptText(line), IsContext: true})
		}
		if err != nil {
			return nil
		}
	}
}

// keptText copies a line, without what the tool would not show.
func keptText(line []byte) string {
	return string(line[:min(len(line), maxText)])
}
