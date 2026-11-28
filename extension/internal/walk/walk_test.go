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

// tree creates files under dir: a name ending in "/" is a directory, others
// are files with their content.
func tree(t *testing.T, dir string, files map[string]string) {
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
	for e, err := range Walk(t.Context(), root, ignore) {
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

func TestWalk(t *testing.T) {
	dir := t.TempDir()
	tree(t, dir, map[string]string{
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

// TestWalkBelowTop checks that the ignore files above the root apply, from
// the top of the repository.
func TestWalkBelowTop(t *testing.T) {
	dir := t.TempDir()
	tree(t, dir, map[string]string{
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

func TestWalkSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}
	dir := t.TempDir()
	tree(t, dir, map[string]string{"d/f": ""})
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

func TestWalkUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs Unix permissions and a non-root user")
	}
	dir := t.TempDir()
	tree(t, dir, map[string]string{"locked/f": "", "open/f": ""})
	locked := filepath.Join(dir, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o750) })
	if got, want := paths(t, dir, nil), []string{"locked/", "open/", "open/f"}; !slices.Equal(got, want) {
		t.Fatalf("walk = %q, want %q", got, want)
	}
	for _, err := range Walk(t.Context(), locked, nil) {
		if err == nil {
			t.Fatal("unreadable root walked")
		}
	}
}

func TestWalkStops(t *testing.T) {
	dir := t.TempDir()
	tree(t, dir, map[string]string{"a/1": "", "a/2": "", "b": ""})
	n := 0
	for _, err := range Walk(t.Context(), dir, nil) {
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
	for _, err := range Walk(ctx, dir, nil) {
		last = err
	}
	if !errors.Is(last, context.Canceled) {
		t.Fatalf("err = %v, want canceled", last)
	}
	last = nil
	for _, err := range Walk(t.Context(), filepath.Join(dir, "missing"), nil) {
		last = err
	}
	if !errors.Is(last, fs.ErrNotExist) {
		t.Fatalf("err = %v, want not exist", last)
	}
}

func TestGlob(t *testing.T) {
	tests := []struct {
		pattern, path string
		want          bool
	}{
		{"*.go", "a.go", true},
		{"*.go", "x/y/a.go", true},
		{"*.go", "a.golden", false},
		{"Makefile", "x/Makefile", true},
		{"a?c", "abc", true},
		{"a?c", "a/c", false},
		{"*_test.go", "pkg/a_test.go", true},
		{"src/*.ts", "src/a.ts", true},
		{"src/*.ts", "src/x/a.ts", false},
		{"src/*.ts", "lib/src/a.ts", false},
		{"./src/*.ts", "src/a.ts", true},
		{"/src/*.ts", "src/a.ts", true},
		{"src/**/*.ts", "src/a.ts", true},
		{"src/**/*.ts", "src/x/y/a.ts", true},
		{"**/*.json", "a.json", true},
		{"**/*.json", "x/a.json", true},
		{"**/testdata", "a/testdata", true},
		{"src/**", "src/a/b", true},
		{"src/**", "src", false},
		{"a**b", "axxb", true},
		{"a**b", "ax/xb", false},
		{"*.{ts,tsx}", "a.tsx", true},
		{"*.{ts,tsx}", "a.js", false},
		{"{src,lib}/*.go", "lib/a.go", true},
		{"{a,{b,c}}.go", "c.go", true},
		{"{a.go", "{a.go", true},
		{"[abc].go", "b.go", true},
		{"[!abc].go", "d.go", true},
		{"[!abc].go", "a.go", false},
		{"[a-c]x", "bx", true},
		{"[]]", "]", true},
		{"[a", "[a", true},
		{`\*.go`, "*.go", true},
		{`\*.go`, "a.go", false},
		{"a.b", "axb", false},
		{"(x)+", "(x)+", true},
		{"é*", "été", true},
	}
	for _, tt := range tests {
		m, err := Glob(tt.pattern)
		if err != nil {
			t.Errorf("Glob(%q): %v", tt.pattern, err)
			continue
		}
		if got := m(tt.path); got != tt.want {
			t.Errorf("Glob(%q)(%q) = %v, want %v", tt.pattern, tt.path, got, tt.want)
		}
	}
}

func TestJoin(t *testing.T) {
	tests := []struct{ dir, rel, want string }{
		{"", "a.go", "a.go"},
		{".", "a.go", "a.go"},
		{"src/", "a.go", "src/a.go"},
		{"@src", "a.go", "src/a.go"},
		{"~/x", "a.go", "~/x/a.go"},
		{"/abs", "a.go", "/abs/a.go"},
		{"../up", "a.go", "../up/a.go"},
		{"./f.go", "", "f.go"},
	}
	for _, tt := range tests {
		if got := Join(tt.dir, tt.rel); got != tt.want {
			t.Errorf("Join(%q, %q) = %q, want %q", tt.dir, tt.rel, got, tt.want)
		}
	}
}
