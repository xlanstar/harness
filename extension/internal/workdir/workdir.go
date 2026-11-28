// Package workdir resolves the paths a model writes, for the local file
// system tools (extension/read, write, edit, bash, grep, ls and find).
package workdir

import (
	"os"
	"path/filepath"
	"strings"
)

// Resolve returns the absolute path of path: a leading @ (a file mention)
// is dropped, ~ is the home directory, and relative paths start at dir. An
// empty dir is the current directory of the process.
func Resolve(dir, path string) (string, error) {
	path = strings.TrimPrefix(path, "@")
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[1:])
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return filepath.Abs(path)
}
