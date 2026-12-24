// Package walk lists directory trees for the local find and grep tools
// (extension/find, grep): depth first in lexical order, skipping .git
// directories, what .gitignore files exclude, and extra ignore patterns.
//
// The .gitignore files of the repository holding the root apply too, with
// .git/info/exclude; a nested repository starts afresh, as in git. The
// global excludes file of git configuration is not read.
//
// Symbolic links below the root are listed but not followed, as by ripgrep
// and fd, so a link cycle cannot loop. Subdirectories that cannot be read
// are skipped.
package walk

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io/fs"
	"iter"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const gitignoreName = ".gitignore"

// Entry is a file or directory below the root.
type Entry struct {
	Path string // relative to the root, slash-separated
	fs.DirEntry
}

// Tree yields the entries below root, an absolute path to a directory.
// Directories are yielded before their contents. ignore holds gitignore
// patterns relative to root, of lowest precedence; nil means
// DefaultIgnore. The walk ends with an error when root cannot be read or
// ctx is done.
func Tree(ctx context.Context, root string, ignore []string) iter.Seq2[Entry, error] {
	return func(yield func(Entry, error) bool) {
		if ignore == nil {
			ignore = DefaultIgnore()
		}
		stack := append([]*ruleSet{parseRules(ignore, "", "")}, ancestorRules(root)...)
		if err := walkDir(ctx, root, "", stack, yield); err != nil && !errors.Is(err, errStop) {
			yield(Entry{}, err)
		}
	}
}

// DefaultIgnore are the directories skipped besides .git when no ignore
// patterns are given: large trees of installed dependencies and caches.
func DefaultIgnore() []string {
	return []string{"node_modules/", ".venv/", "__pycache__/"}
}

// errStop ends a walk the consumer stopped.
var errStop = errors.New("stopped")

// walkDir walks the directory abs, at rel below the root, under the ignore
// rules of its parents.
func walkDir(ctx context.Context, abs, rel string, stack []*ruleSet, yield func(Entry, error) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		if rel == "" {
			return err
		}
		return nil // an unreadable subdirectory is skipped
	}
	stack = dirRules(abs, rel, entries, stack)
	for _, d := range entries {
		name := d.Name()
		if name == ".git" {
			continue
		}
		entryPath := name
		if rel != "" {
			entryPath = rel + "/" + name
		}
		if isIgnored(stack, entryPath, d.IsDir()) {
			continue
		}
		if !yield(Entry{Path: entryPath, DirEntry: d}, nil) {
			return errStop
		}
		if d.IsDir() {
			if err := walkDir(ctx, filepath.Join(abs, name), entryPath, stack, yield); err != nil {
				return err
			}
		}
	}
	return nil
}

// ruleSet holds the patterns of one ignore file.
type ruleSet struct {
	// addPrefix and stripPrefix turn a path relative to the root of the walk
	// into one relative to the directory of the file: stripPrefix for files
	// below the root, addPrefix for those above it.
	addPrefix, stripPrefix string
	rules                  []rule
}

type rule struct {
	match      func(string) bool
	isNameOnly bool // the pattern has no slash: it matches names at any depth
	isDirOnly  bool
	isNegated  bool
}

// isIgnored reports whether the entry at p, relative to the root, is
// excluded. As in git, deeper files take precedence, and within a file the
// last matching pattern decides.
func isIgnored(stack []*ruleSet, p string, isDir bool) bool {
	name := path.Base(p)
	for _, set := range slices.Backward(stack) {
		rel := set.addPrefix + strings.TrimPrefix(p, set.stripPrefix)
		for _, r := range slices.Backward(set.rules) {
			if r.isDirOnly && !isDir {
				continue
			}
			target := rel
			if r.isNameOnly {
				target = name
			}
			if r.match(target) {
				return !r.isNegated
			}
		}
	}
	return false
}

// dirRules returns the rules for the entries of the directory abs, at rel
// below the root: stack, reset at a repository root, and the directory's
// .gitignore. stack[0] holds the extra patterns and is always kept.
func dirRules(abs, rel string, entries []fs.DirEntry, stack []*ruleSet) []*ruleSet {
	var isRepo, hasIgnore bool
	for _, d := range entries {
		switch d.Name() {
		case ".git":
			isRepo = true
		case gitignoreName:
			hasIgnore = d.Type().IsRegular() // git does not follow a linked .gitignore
		}
	}
	var strip string
	if rel != "" {
		strip = rel + "/"
	}
	if isRepo {
		stack = append(stack[:1:1], readIgnoreFile(filepath.Join(abs, ".git", "info", "exclude"), "", strip)...)
	}
	if hasIgnore {
		// Clipped so that append copies: siblings share the parent's stack.
		stack = append(slices.Clip(stack), readIgnoreFile(filepath.Join(abs, gitignoreName), "", strip)...)
	}
	return stack
}

// ancestorRules returns the rules from above root: when root is below the
// top of a git repository, its info/exclude and the .gitignore files from
// the top down to root's parent.
func ancestorRules(root string) []*ruleSet {
	top := root
	for {
		if _, err := os.Lstat(filepath.Join(top, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(top)
		if parent == top {
			return nil // not in a repository
		}
		top = parent
	}
	if top == root {
		return nil // the walk reads them at the root
	}
	below, err := filepath.Rel(top, root)
	if err != nil {
		return nil
	}
	add := filepath.ToSlash(below) + "/"
	stack := readIgnoreFile(filepath.Join(top, ".git", "info", "exclude"), add, "")
	dir := top
	for elem := range strings.SplitSeq(filepath.ToSlash(below), "/") {
		stack = append(stack, readIgnoreFile(filepath.Join(dir, gitignoreName), add, "")...)
		dir = filepath.Join(dir, elem)
		add = strings.TrimPrefix(add, elem+"/")
	}
	return stack
}

// maxIgnoreFile bounds the ignore files read; a larger one is skipped.
const maxIgnoreFile = 1 << 20

// readIgnoreFile returns no rules when the file cannot be read.
func readIgnoreFile(file, add, strip string) []*ruleSet {
	info, err := os.Stat(file)
	if err != nil {
		return nil
	}
	if !info.Mode().IsRegular() || info.Size() > maxIgnoreFile {
		return nil
	}
	data, err := os.ReadFile(file) //nolint:gosec // G304: an ignore file in the tree being walked
	if err != nil {
		return nil
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(nil, maxIgnoreFile)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return []*ruleSet{parseRules(lines, add, strip)}
}

// parseRules skips invalid gitignore lines.
func parseRules(lines []string, add, strip string) *ruleSet {
	set := &ruleSet{addPrefix: add, stripPrefix: strip}
	for _, line := range lines {
		if r, ok := parseLine(line); ok {
			set.rules = append(set.rules, r)
		}
	}
	return set
}

// parseLine compiles one gitignore line (gitignore(5)).
func parseLine(line string) (rule, bool) {
	line = strings.TrimSuffix(line, "\r")
	// Trailing spaces are dropped unless escaped.
	for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, `\ `) {
		line = line[:len(line)-1]
	}
	if line == "" || line[0] == '#' {
		return rule{}, false
	}
	var r rule
	if line[0] == '!' {
		r.isNegated, line = true, line[1:]
	}
	line, r.isDirOnly = strings.CutSuffix(line, "/")
	r.isNameOnly = !strings.Contains(line, "/")
	line = strings.TrimPrefix(line, "/")
	if line == "" {
		return rule{}, false
	}
	m, err := compileGlob(line, false)
	if err != nil {
		return rule{}, false
	}
	r.match = m
	return r, true
}

// Join returns the path the model sees of an entry at rel below dir, the
// root as the model wrote it: "src" and "a/b.go" give "src/a/b.go", and an
// empty dir gives rel. Like the paths ripgrep and fd print, it can be passed
// back to the tools as is.
func Join(dir, rel string) string {
	return path.Join(filepath.ToSlash(strings.TrimPrefix(dir, "@")), rel)
}
