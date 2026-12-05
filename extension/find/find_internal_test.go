package find

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFind(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		".gitignore", "a.go", "a_test.go", "README.md",
		"src/x.ts", "src/y.tsx", "src/deep/z.ts",
		"gen/g.go", "node_modules/m/index.js", ".git/config",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("gen/\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		tool Tool
		in   args
		want string // the whole text
		err  string
	}{
		{name: "name", in: args{Pattern: "*.go"}, want: "a.go\na_test.go"},
		{name: "path", in: args{Pattern: "src/**/*.ts"}, want: "src/deep/z.ts\nsrc/x.ts"},
		{name: "braces", in: args{Pattern: "*.{ts,tsx}", Path: "src"}, want: "src/deep/z.ts\nsrc/x.ts\nsrc/y.tsx"},
		{name: "directories", in: args{Pattern: "*", Path: "src"}, want: "src/deep/\nsrc/deep/z.ts\nsrc/x.ts\nsrc/y.tsx"},
		{
			name: "absolute path", in: args{Pattern: "z.ts", Path: filepath.Join(dir, "src")},
			want: filepath.ToSlash(filepath.Join(dir, "src")) + "/deep/z.ts",
		},
		{name: "ignored", in: args{Pattern: "*.js"}, want: "No files found matching pattern"},
		{name: "ignored path searched", in: args{Pattern: "*.js", Path: "node_modules"}, want: "node_modules/m/index.js"},
		{name: "no ignore", tool: Tool{Ignore: []string{}}, in: args{Pattern: "*.js"}, want: "node_modules/m/index.js"},
		{name: "dotfiles", in: args{Pattern: ".*"}, want: ".gitignore"},
		{
			name: "limit", in: args{Pattern: "*", Limit: 2},
			want: ".gitignore\nREADME.md\n\n[Reached limit=2; more paths match. Use limit=4 for more, or refine the pattern.]",
		},
		{
			name: "default limit", tool: Tool{Limit: 1}, in: args{Pattern: "*.go"},
			want: "a.go\n\n[Reached limit=1; more paths match. Use limit=2 for more, or refine the pattern.]",
		},
		{
			name: "max bytes", tool: Tool{MaxBytes: 10}, in: args{Pattern: "*.go"},
			want: "a.go\n\n[Reached the 10B output limit; more paths match. Refine the pattern or search a subdirectory.]",
		},
		{name: "missing", in: args{Pattern: "*", Path: "nope"}, err: "no such file"},
		{name: "file", in: args{Pattern: "*", Path: "a.go"}, err: "a.go is not a directory"},
		{name: "empty pattern", in: args{}, err: "pattern must not be empty"},
		{name: "negative limit", in: args{Pattern: "*", Limit: -1}, err: "must not be negative"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := run(local{dir: dir, ignore: tt.tool.Ignore}, tt.tool)(t.Context(), tt.in)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err = %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := res.Text(); got != tt.want {
				t.Fatalf("text:\n got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestFind_canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := run(local{dir: t.TempDir()}, Tool{})(ctx, args{Pattern: "*"}); err == nil {
		t.Fatal("no error after cancel")
	}
}
