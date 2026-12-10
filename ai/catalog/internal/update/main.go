// Command update regenerates the model table of package catalog
// (models.go) from pi's model catalog: the data files of the latest
// @earendil-works/pi-ai npm package. Run it with go generate in package
// catalog.
//
// It prints a Markdown summary of the changes on stdout, for the pull
// request the scheduled workflow (.github/workflows/catalog.yml) opens:
// the table is updated through review, not pushed, because a wrong price
// is harder to notice than a missing one.
package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/xlanstar/harness/ai"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
		os.Exit(1)
	}
}

func run() error {
	dataDir := flag.String("data", "", "read pi's data files from `dir` instead of the npm registry")
	tablePath := flag.String("out", "models.go", "the model table to update")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	src, err := loadSource(ctx, *dataDir)
	if err != nil {
		return err
	}
	fresh, skipped, err := src.models()
	if err != nil {
		return err
	}
	path := filepath.Clean(*tablePath)
	code, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	old, err := parseTable(code)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	entries, rep, err := merge(old, fresh)
	if err != nil {
		return err
	}
	rep.version, rep.skipped = src.version, skipped
	updated, err := renderTable(entries)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, updated, 0o600); err != nil {
		return err
	}
	return rep.write(os.Stdout)
}

type key struct {
	provider string
	typ      ai.ModelType
	id       string
}

func keyOf(m ai.ModelInfo) key {
	return key{provider: m.Provider, typ: m.Type, id: m.ID}
}

func (k key) String() string {
	if k.typ == ai.ModelTypeChat {
		return k.provider + " " + k.id
	}
	return fmt.Sprintf("%s %s (%s)", k.provider, k.id, k.typ)
}

// merge takes fresh's entries and keeps the old ones fresh lacks: pi
// dropping a model says nothing about its price, and the model may still
// be served.
func merge(old, fresh []ai.ModelInfo) ([]ai.ModelInfo, report, error) {
	var rep report
	byKey := map[key]ai.ModelInfo{}
	for _, m := range old {
		byKey[keyOf(m)] = m
	}
	entries := make([]ai.ModelInfo, 0, len(old)+len(fresh))
	for _, m := range fresh {
		k := keyOf(m)
		before, known := byKey[k]
		delete(byKey, k)
		switch {
		case !known:
			rep.added = append(rep.added, k)
		case entryLiteral(before) != entryLiteral(m):
			rep.changed = append(rep.changed, k)
		}
		entries = append(entries, m)
	}
	for _, m := range old {
		if _, isLeft := byKey[keyOf(m)]; isLeft {
			rep.kept = append(rep.kept, keyOf(m))
			entries = append(entries, m)
		}
	}
	for _, m := range entries {
		if providerRank(m.Provider) < 0 {
			return nil, report{}, fmt.Errorf("%v: no origin has provider %q", keyOf(m), m.Provider)
		}
	}
	slices.SortFunc(entries, func(a, b ai.ModelInfo) int {
		return cmp.Or(
			cmp.Compare(providerRank(a.Provider), providerRank(b.Provider)),
			cmp.Compare(a.Type, b.Type),
			cmp.Compare(a.ID, b.ID),
		)
	})
	return entries, rep, nil
}

type report struct {
	version              string
	added, changed, kept []key
	skipped              []string
}

func (r report) write(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Models from @earendil-works/pi-ai %s.\n", r.version)
	writeKeys := func(title string, keys []key) {
		if len(keys) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s (%d):\n\n", title, len(keys))
		for _, k := range keys {
			fmt.Fprintf(&b, "- `%v`\n", k)
		}
	}
	writeKeys("Added", r.added)
	writeKeys("Changed", r.changed)
	writeKeys("No longer in pi's data, kept as they were", r.kept)
	if len(r.skipped) > 0 {
		fmt.Fprintf(&b, "\nLeft out (%d):\n\n", len(r.skipped))
		for _, s := range r.skipped {
			fmt.Fprintf(&b, "- %s\n", s)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
