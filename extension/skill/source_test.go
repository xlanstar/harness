package skill_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/xlanstar/harness/extension/skill"
)

func skillFile(name, desc string) *fstest.MapFile {
	s := "---\n"
	if name != "" {
		s += "name: " + name + "\n"
	}
	return &fstest.MapFile{Data: []byte(s + "description: " + desc + "\n---\nDo " + desc + ".\n")}
}

// text loads the instructions of sk.
func text(t *testing.T, sk skill.Skill) string {
	t.Helper()
	s, err := sk.Body.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func names(skills skill.Skills) string {
	var out []string
	for _, s := range skills {
		out = append(out, s.Name)
	}
	return strings.Join(out, ",")
}

func TestFS(t *testing.T) {
	fsys := fstest.MapFS{
		"skills/pdf/SKILL.md":                skillFile("", "pdf"),
		"skills/pdf/inner/SKILL.md":          skillFile("inner", "not a skill"),
		"skills/pdf/references/forms.md":     &fstest.MapFile{Data: []byte("forms")},
		"skills/group/b/SKILL.md":            skillFile("bee", "b"),
		"skills/group/a/SKILL.md":            skillFile("", "a"),
		"skills/group/notes.md":              &fstest.MapFile{Data: []byte("x")},
		"skills/.hidden/SKILL.md":            skillFile("hidden", "hidden"),
		"skills/node_modules/x/SKILL.md":     skillFile("dep", "dep"),
		"skills/zz/SKILL.md":                 skillFile("pdf", "duplicate"),
		"skills/broken/SKILL.md":             &fstest.MapFile{Data: []byte("no frontmatter")},
		"skills/references/README.md":        &fstest.MapFile{Data: []byte("x")},
		"skills/pdf/references/forms/x.json": &fstest.MapFile{Data: []byte("{}")},
	}
	got, err := skill.FS{FS: fsys, Root: "skills"}.Load(t.Context())
	if g, want := names(got), "a,bee,pdf"; g != want {
		t.Fatalf("names = %q, want %q", g, want)
	}
	pdf := got[2]
	if text(t, pdf) != "Do pdf." || pdf.Description != "pdf" || pdf.Dir != "" {
		t.Fatalf("pdf = %#v", pdf)
	}
	fr, ok := pdf.Body.(skill.FileReader)
	if !ok {
		t.Fatalf("pdf body %T has no files", pdf.Body)
	}
	if data, err := fr.ReadFile(t.Context(), "references/forms.md"); err != nil || string(data) != "forms" {
		t.Fatalf("pdf files: %q, %v", data, err)
	}
	if _, err := fr.ReadFile(t.Context(), "references"); err == nil {
		t.Fatal("read a directory")
	}
	if err == nil || !strings.Contains(err.Error(), "broken/SKILL.md") ||
		!strings.Contains(err.Error(), `"pdf" already loaded`) {
		t.Fatalf("err = %v", err)
	}

	mounted, err := skill.FS{FS: fsys, Root: "skills/group", Mount: "/srv/skills"}.Load(t.Context())
	if err != nil || len(mounted) != 2 || mounted[0].Dir != filepath.Join("/srv/skills", "a") {
		t.Fatalf("mounted = %+v, %v", mounted, err)
	}
	if got, err := (skill.FS{FS: fsys, Root: "missing"}).Load(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("missing root = %v, %v", got, err)
	}
	if got, err := (skill.FS{FS: fsys, Root: "skills/pdf"}).Load(t.Context()); err != nil || names(got) != "pdf" {
		t.Fatalf("root skill = %v, %v", names(got), err)
	}
	if _, err := (skill.FS{}).Load(t.Context()); err == nil {
		t.Fatal("nil FS loaded")
	}
}

func TestFSParse(t *testing.T) {
	fsys := fstest.MapFS{
		"a/SKILL.md": {Data: []byte("A skill\nbody")},
		"b/SKILL.md": {Data: []byte("")},
		"c/SKILL.md": {Data: []byte("no body")},
	}
	// A format without frontmatter: the first line is the description.
	parse := func(data []byte) (skill.Skill, error) {
		desc, body, _ := strings.Cut(string(data), "\n")
		switch {
		case desc == "":
			return skill.Skill{}, errors.New("empty")
		case body == "":
			return skill.Skill{Description: desc}, nil
		}
		return skill.Skill{Description: desc, Body: skill.Text(body)}, nil
	}
	got, err := skill.FS{FS: fsys, Parse: parse}.Load(t.Context())
	if len(got) != 1 || got[0].Name != "a" || got[0].Description != "A skill" || text(t, got[0]) != "body" {
		t.Fatalf("got = %+v", got)
	}
	if err == nil || !strings.Contains(err.Error(), "b/SKILL.md: empty") ||
		!strings.Contains(err.Error(), "c/SKILL.md: no body") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoad(t *testing.T) {
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project, user := t.TempDir(), t.TempDir()
	write(filepath.Join(project, "pdf", "SKILL.md"), "---\ndescription: project pdf\n---\nproject")
	write(filepath.Join(user, "pdf", "SKILL.md"), "---\ndescription: user pdf\n---\nuser")
	write(filepath.Join(user, "csv", "SKILL.md"), "---\ndescription: csv\n---\ncsv")
	builtin := fstest.MapFS{
		"skills/csv/SKILL.md": skillFile("", "builtin csv"),
		"skills/zip/SKILL.md": skillFile("", "zip"),
	}
	db := skill.SourceFunc(func(context.Context) (skill.Skills, error) {
		return skill.Skills{{Name: "sql", Description: "sql", Body: skill.Text("SELECT")}}, errors.New("db partly down")
	})

	got, err := skill.Load(t.Context(),
		skill.Dir(project), skill.Dir(filepath.Join(user, "missing")), skill.Dir(user),
		skill.FS{FS: builtin, Root: "skills"}, db, nil)
	if g, want := names(got), "pdf,csv,zip,sql"; g != want {
		t.Fatalf("names = %q, want %q", g, want)
	}
	if text(t, got[0]) != "project" || got[0].Dir != filepath.Join(project, "pdf") {
		t.Fatalf("pdf = %#v", got[0])
	}
	if got[1].Dir != filepath.Join(user, "csv") || got[2].Dir != "" {
		t.Fatalf("dirs = %q, %q", got[1].Dir, got[2].Dir)
	}
	for _, want := range []string{`"pdf" already loaded`, `"csv" already loaded`, "db partly down", "source 5 is nil"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want %q", err, want)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := skill.Load(ctx, skill.Dir(user)); len(got) != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled = %v, %v", got, err)
	}
}

func TestDirNamesRootSkill(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pdf")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\ndescription: pdf\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := skill.Dir(dir).Load(t.Context())
	if err != nil || names(got) != "pdf" || got[0].Dir != dir {
		t.Fatalf("got = %+v, %v", got, err)
	}
}
