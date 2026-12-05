package walk

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// writeTree creates files under dir: a name ending in "/" is a directory, others
// are files with their content.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(p, 0o750); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// paths walks root and returns the paths, directories ending in "/".
func paths(t *testing.T, root string, ignore []string) []string {
	t.Helper()
	got := []string{}
	for e, err := range Tree(t.Context(), root, ignore) {
		if err != nil {
			t.Fatal(err)
		}
		p := e.Path
		if e.IsDir() {
			p += "/"
		}
		got = append(got, p)
	}
	return got
}

func TestTree(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		".git/HEAD":         "",
		".git/info/exclude": "secret\n",
		".gitignore":        "# comment\n*.log\n!keep.log\n/build\ncache/\ndocs/*.tmp\n\\#hash\ntrailing \n",
		".github/ci.yml":    "",
		"a.go":              "",
		"a.log":             "",
		"keep.log":          "",
		"secret":            "",
		"#hash":             "",
		"trailing":          "",
		"build/out":         "",
		"src/build/x.go":    "", // /build is anchored to the root
		"src/cache":         "", // cache/ matches directories only
		"src/b.log":         "",
		"src/.gitignore":    "!b.log\n",
		"pkg/cache/c":       "",
		"docs/a.tmp":        "",
		"docs/sub/b.tmp":    "", // docs/*.tmp does not span directories
		"node_modules/m.js": "",
		"vendor/.git":       "gitdir: elsewhere\n", // a nested repository
		"vendor/v.log":      "",                    // the outer rules stop at it
	})
	got := paths(t, dir, nil)
	want := []string{
		".github/", ".github/ci.yml", ".gitignore", "a.go", "docs/", "docs/sub/", "docs/sub/b.tmp",
		"keep.log", "pkg/", "src/", "src/.gitignore", "src/b.log", "src/build/", "src/build/x.go", "src/cache",
		"vendor/", "vendor/v.log",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("walk:\n got %q\nwant %q", got, want)
	}

	// An empty ignore list skips nothing more; only .git stays hidden.
	if got := paths(t, filepath.Join(dir, "node_modules"), []string{}); !slices.Equal(got, []string{"m.js"}) {
		t.Fatalf("node_modules as the root = %q", got)
	}
	if got := paths(t, dir, []string{}); !slices.Contains(got, "node_modules/m.js") || slices.Contains(got, ".git/") {
		t.Fatalf("empty ignore = %q", got)
	}
	if got := paths(t, dir, []string{"*.go", "src/"}); slices.Contains(got, "a.go") || slices.Contains(got, "src/") {
		t.Fatalf("extra ignore = %q", got)
	}
}

// TestTree_belowTop checks that the ignore files above the root apply, from
// the top of the repository.
func TestTree_belowTop(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		".git/":             "",
		".git/info/exclude": "*.secret\n",
		".gitignore":        "*.log\n/a/b/gen/\n",
		"a/.gitignore":      "*.tmp\n",
		"a/b/x.go":          "",
		"a/b/x.log":         "",
		"a/b/x.tmp":         "",
		"a/b/x.secret":      "",
		"a/b/gen/g.go":      "",
		"a/b/c/gen/g.go":    "",
	})
	got := paths(t, filepath.Join(dir, "a", "b"), nil)
	want := []string{"c/", "c/gen/", "c/gen/g.go", "x.go"}
	if !slices.Equal(got, want) {
		t.Fatalf("walk:\n got %q\nwant %q", got, want)
	}
}

func TestTree_symlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"d/f": ""})
	if err := os.Symlink("..", filepath.Join(dir, "d", "loop")); err != nil {
		t.Fatal(err)
	}
	// A cycle is listed once, not followed.
	if got, want := paths(t, dir, nil), []string{"d/", "d/f", "d/loop"}; !slices.Equal(got, want) {
		t.Fatalf("walk = %q, want %q", got, want)
	}
	// The root itself may be a link.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(dir, "d"), link); err != nil {
		t.Fatal(err)
	}
	if got, want := paths(t, link, nil), []string{"f", "loop"}; !slices.Equal(got, want) {
		t.Fatalf("walk of a link = %q, want %q", got, want)
	}
}

func TestTree_unreadable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"locked/f": "", "open/f": ""})
	locked := filepath.Join(dir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o750) })
	if got, want := paths(t, dir, nil), []string{"locked/", "open/", "open/f"}; !slices.Equal(got, want) {
		t.Fatalf("walk = %q, want %q", got, want)
	}
	for _, err := range Tree(t.Context(), locked, nil) {
		if err == nil {
			t.Fatal("unreadable root walked")
		}
	}
}

func TestTree_stops(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"a/1": "", "a/2": "", "b": ""})
	var n int
	for _, err := range Tree(t.Context(), dir, nil) {
		if err != nil {
			t.Fatal(err)
		}
		n++
		break
	}
	if n != 1 {
		t.Fatalf("%d entries after break", n)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var last error
	for _, err := range Tree(ctx, dir, nil) {
		last = err
	}
	if !errors.Is(last, context.Canceled) {
		t.Fatalf("err = %v, want canceled", last)
	}
	last = nil
	for _, err := range Tree(t.Context(), filepath.Join(dir, "missing"), nil) {
		last = err
	}
	if !errors.Is(last, fs.ErrNotExist) {
		t.Fatalf("err = %v, want not exist", last)
	}
}

func TestGlob(t *testing.T) {
	tests := []struct {
		pattern, path string
		shouldMatch   bool
	}{
		{pattern: "*.go", path: "a.go", shouldMatch: true},
		{pattern: "*.go", path: "x/y/a.go", shouldMatch: true},
		{pattern: "*.go", path: "a.golden"},
		{pattern: "Makefile", path: "x/Makefile", shouldMatch: true},
		{pattern: "a?c", path: "abc", shouldMatch: true},
		{pattern: "a?c", path: "a/c"},
		{pattern: "*_test.go", path: "pkg/a_test.go", shouldMatch: true},
		{pattern: "src/*.ts", path: "src/a.ts", shouldMatch: true},
		{pattern: "src/*.ts", path: "src/x/a.ts"},
		{pattern: "src/*.ts", path: "lib/src/a.ts"},
		{pattern: "./src/*.ts", path: "src/a.ts", shouldMatch: true},
		{pattern: "/src/*.ts", path: "src/a.ts", shouldMatch: true},
		{pattern: "src/**/*.ts", path: "src/a.ts", shouldMatch: true},
		{pattern: "src/**/*.ts", path: "src/x/y/a.ts", shouldMatch: true},
		{pattern: "**/*.json", path: "a.json", shouldMatch: true},
		{pattern: "**/*.json", path: "x/a.json", shouldMatch: true},
		{pattern: "**/testdata", path: "a/testdata", shouldMatch: true},
		{pattern: "src/**", path: "src/a/b", shouldMatch: true},
		{pattern: "src/**", path: "src"},
		{pattern: "a**b", path: "axxb", shouldMatch: true},
		{pattern: "a**b", path: "ax/xb"},
		{pattern: "*.{ts,tsx}", path: "a.tsx", shouldMatch: true},
		{pattern: "*.{ts,tsx}", path: "a.js"},
		{pattern: "{src,lib}/*.go", path: "lib/a.go", shouldMatch: true},
		{pattern: "{a,{b,c}}.go", path: "c.go", shouldMatch: true},
		{pattern: "{a.go", path: "{a.go", shouldMatch: true},
		{pattern: "[abc].go", path: "b.go", shouldMatch: true},
		{pattern: "[!abc].go", path: "d.go", shouldMatch: true},
		{pattern: "[!abc].go", path: "a.go"},
		{pattern: "[a-c]x", path: "bx", shouldMatch: true},
		{pattern: "[]]", path: "]", shouldMatch: true},
		{pattern: "[a", path: "[a", shouldMatch: true},
		{pattern: `\*.go`, path: "*.go", shouldMatch: true},
		{pattern: `\*.go`, path: "a.go"},
		{pattern: "a.b", path: "axb"},
		{pattern: "(x)+", path: "(x)+", shouldMatch: true},
		{pattern: "é*", path: "été", shouldMatch: true},
	}
	for _, tt := range tests {
		m, err := Glob(tt.pattern)
		if err != nil {
			t.Errorf("Glob(%q): %v", tt.pattern, err)
			continue
		}
		if got := m(tt.path); got != tt.shouldMatch {
			t.Errorf("Glob(%q)(%q) = %v, want %v", tt.pattern, tt.path, got, tt.shouldMatch)
		}
	}
}

func TestJoin(t *testing.T) {
	tests := []struct{ dir, rel, want string }{
		{dir: "", rel: "a.go", want: "a.go"},
		{dir: ".", rel: "a.go", want: "a.go"},
		{dir: "src/", rel: "a.go", want: "src/a.go"},
		{dir: "@src", rel: "a.go", want: "src/a.go"},
		{dir: "~/x", rel: "a.go", want: "~/x/a.go"},
		{dir: "/abs", rel: "a.go", want: "/abs/a.go"},
		{dir: "../up", rel: "a.go", want: "../up/a.go"},
		{dir: "./f.go", rel: "", want: "f.go"},
	}
	for _, tt := range tests {
		if got := Join(tt.dir, tt.rel); got != tt.want {
			t.Errorf("Join(%q, %q) = %q, want %q", tt.dir, tt.rel, got, tt.want)
		}
	}
}
