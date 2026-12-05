package skill

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// FileName is the file that makes a directory a skill.
const FileName = "SKILL.md"

// Source provides skills. [FS] and [Dir] read SKILL.md trees; implement
// Source, or use [SourceFunc], for skills kept elsewhere (a database, an
// API). Load may return some skills together with an error describing the
// ones it skipped.
type Source interface {
	Load(ctx context.Context) (Skills, error)
}

// SourceFunc adapts a function to a [Source].
type SourceFunc func(ctx context.Context) (Skills, error)

// Load implements Source.
func (f SourceFunc) Load(ctx context.Context) (Skills, error) { return f(ctx) }

// Load returns the skills of every source, in order. When skills share a
// name, the first one wins, so list the sources that override others
// first (for example project skills before user skills).
//
// Load returns every skill it could load, together with an error
// describing the rest: sources that failed, invalid SKILL.md files and
// names already loaded. Callers usually log the error and use the skills.
func Load(ctx context.Context, sources ...Source) (Skills, error) {
	var (
		out  Skills
		errs []error
	)
	seen := map[string]bool{}
	for i, src := range sources {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if src == nil {
			errs = append(errs, fmt.Errorf("source %d is nil", i))
			continue
		}
		found, err := src.Load(ctx)
		if err != nil {
			errs = append(errs, err)
		}
		for _, sk := range found {
			if seen[sk.Name] {
				errs = append(errs, fmt.Errorf("skill %q already loaded; skipping the one from source %d", sk.Name, i))
				continue
			}
			seen[sk.Name] = true
			out = append(out, sk)
		}
	}
	if len(errs) > 0 {
		return out, fmt.Errorf("skill: %w", errors.Join(errs...))
	}
	return out, nil
}

// FS is a [Source] reading a tree of skills from a file system: a local
// directory ([Dir]), an embed.FS, or any fs.FS (a container, an object
// store).
//
// Every directory under Root holding a SKILL.md is a skill. Directories
// inside a skill are not searched, nor are hidden directories and
// node_modules. Skills are returned in lexical order of their directories;
// a skill without a name is named after its directory. A Root that does
// not exist holds no skills.
//
// The instructions are read with the catalog and kept in memory; the body
// of each skill also implements [FileReader] over its directory in FS, so
// the model can read the files the instructions refer to through the skill
// tool.
type FS struct {
	FS   fs.FS
	Root string // "" means "."
	// Mount is where Root is for the model's own tools (such as
	// read.Tool and bash.Tool), so each skill gets Dir = Mount joined
	// with its directory. Leave it empty when those tools cannot reach FS;
	// the model then reads the skill's files through the skill tool only.
	Mount string
	// Parse parses a SKILL.md; nil means [Parse]. The Body it returns is
	// given the skill's files unless it already implements FileReader.
	Parse func(data []byte) (Skill, error)
}

var _ Source = FS{}

// Dir returns an FS reading the directory path on the local disk, mounted
// at its absolute path.
func Dir(path string) FS {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return FS{FS: os.DirFS(path), Root: ".", Mount: path}
}

// Load implements Source. ctx is checked between directories.
func (f FS) Load(ctx context.Context) (Skills, error) {
	out, err := f.load(ctx)
	if err != nil {
		where := f.Mount
		if where == "" {
			where = f.root()
		}
		err = fmt.Errorf("load %s: %w", where, err)
	}
	return out, err
}

func (f FS) root() string {
	if f.Root == "" {
		return "."
	}
	return f.Root
}

func (f FS) load(ctx context.Context) (Skills, error) {
	if f.FS == nil {
		return nil, errors.New("nil FS")
	}
	root := f.root()
	if _, err := fs.Stat(f.FS, root); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var (
		out  Skills
		errs []error
	)
	seen := map[string]bool{}
	walkErr := fs.WalkDir(f.FS, root, func(dir string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			errs = append(errs, err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if dir != root && isSkippedDir(d.Name()) {
			return fs.SkipDir
		}
		sk, isSkill, err := f.readSkill(root, dir)
		switch {
		case !isSkill:
			return nil // search inside
		case err != nil:
			errs = append(errs, err)
		case seen[sk.Name]:
			errs = append(errs, fmt.Errorf("%s: skill %q already loaded", path.Join(dir, FileName), sk.Name))
		default:
			seen[sk.Name] = true
			out = append(out, sk)
		}
		return fs.SkipDir // files of a skill are not skills
	})
	if walkErr != nil {
		errs = append(errs, walkErr)
	}
	return out, errors.Join(errs...)
}

func isSkippedDir(name string) bool {
	return strings.HasPrefix(name, ".") || name == "node_modules"
}

// readSkill reads the skill in dir; isSkill is false when dir holds no
// SKILL.md.
func (f FS) readSkill(root, dir string) (sk Skill, isSkill bool, err error) {
	parse := f.Parse
	if parse == nil {
		parse = Parse
	}
	file := path.Join(dir, FileName)
	data, err := fs.ReadFile(f.FS, file)
	if errors.Is(err, fs.ErrNotExist) {
		return Skill{}, false, nil
	}
	if err == nil {
		sk, err = parse(data)
	}
	if err == nil {
		err = f.complete(&sk, root, dir)
	}
	if err != nil {
		return Skill{}, true, fmt.Errorf("%s: %w", file, err)
	}
	return sk, true, nil
}

// complete fills in what parsing the SKILL.md in dir left empty (Name and
// Dir) and gives the body the skill's files.
func (f FS) complete(sk *Skill, root, dir string) error {
	if sk.Body == nil {
		return errors.New("no body")
	}
	rel := "."
	if dir != root {
		rel = strings.TrimPrefix(dir, strings.TrimSuffix(root, "/")+"/")
		if root == "." {
			rel = dir
		}
	}
	if sk.Dir == "" && f.Mount != "" {
		sk.Dir = filepath.Join(f.Mount, filepath.FromSlash(rel))
	}
	if sk.Name == "" {
		sk.Name = path.Base(dir)
		if sk.Name == "." && sk.Dir != "" {
			sk.Name = filepath.Base(sk.Dir)
		}
		if sk.Name == "." || sk.Name == "/" {
			return errors.New("no name")
		}
	}
	if _, ok := sk.Body.(FileReader); !ok {
		files, err := fs.Sub(f.FS, dir)
		if err != nil {
			return err
		}
		sk.Body = &fsBody{Body: sk.Body, files: files}
	}
	return nil
}

// fsBody is the body of a skill read by FS: its instructions, and its
// files in FS.
type fsBody struct {
	Body
	files fs.FS
}

// ReadFile implements FileReader.
func (b *fsBody) ReadFile(ctx context.Context, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := fs.Stat(b.files, name)
	switch {
	case err != nil:
		return nil, err
	case info.IsDir():
		return nil, fmt.Errorf("%s is a directory", name)
	case info.Size() > MaxFileBytes:
		return nil, fmt.Errorf("%s is %d bytes, larger than the %d byte limit", name, info.Size(), MaxFileBytes)
	}
	return fs.ReadFile(b.files, name)
}
