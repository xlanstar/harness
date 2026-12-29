package skill_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/xlanstar/harness/ai"
	. "github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/skill"
	"github.com/xlanstar/harness/session"
	"github.com/xlanstar/harness/session/memstore"
	. "github.com/xlanstar/harness/session/sessiontest"
)

type ext func(b *session.Builder) error

func (f ext) Install(b *session.Builder) error { return f(b) }

func open(t *testing.T, m *Model, exts ...session.Extension) (*session.Session, error) {
	t.Helper()
	base := ext(func(b *session.Builder) error {
		b.AddModel("m", m)
		b.AddSection("persona", "You are a test agent.")
		return nil
	})
	return session.Open(t.Context(), memstore.New(), "", append([]session.Extension{base}, exts...)...)
}

func send(t *testing.T, sess *session.Session, text string) {
	t.Helper()
	ctx := context.Background()
	if err := sess.Do(ctx, session.Send{ID: text, Msg: ai.UserText(text)}); err != nil {
		t.Fatal(err)
	}
	if _, err := Drain(ctx, sess); err != nil {
		t.Fatal(err)
	}
}

// toolResults returns the tool results in the last request m received.
func toolResults(m *Model) []ai.Message {
	reqs := m.Requests()
	var out []ai.Message
	for _, msg := range reqs[len(reqs)-1].Messages {
		if msg.Role == ai.RoleTool {
			out = append(out, msg)
		}
	}
	return out
}

func loadCall(id, name, file string) ai.ToolCall {
	args := map[string]string{"name": name}
	if file != "" {
		args["file"] = file
	}
	return Call(id, skill.ToolName, args)
}

func TestSectionAndTool(t *testing.T) {
	skills := skill.Skills{
		{Name: "pdf", Description: "Fill <PDF> forms\n  & more.", Body: skill.Text("\nUse pdftk.\n"), Dir: "/skills/pdf"},
		{Name: "csv", Description: "Clean CSV files.", Body: skill.Text("Use csvkit.")},
		{Name: "deploy", Description: "Deploy.", Body: skill.Text("Ship it."), DisableModelInvocation: true},
	}
	m := Script(Calls("", loadCall("c1", "pdf", ""), loadCall("c2", "deploy", "")), Reply("done"))
	sess, err := open(t, m, skills)
	if err != nil {
		t.Fatal(err)
	}
	send(t, sess, "fill the form")

	reqs := m.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d", len(reqs))
	}
	sys := reqs[0].Messages[0].Text()
	want := "You are a test agent.\n\n" +
		"The following skills provide specialized instructions for specific tasks.\n" +
		"When a task matches a skill's description, call the skill tool with the skill's name " +
		"to load its full instructions before doing the task.\n\n" +
		"<available_skills>\n" +
		"  <skill>\n    <name>pdf</name>\n    <description>Fill &lt;PDF&gt; forms &amp; more.</description>\n  </skill>\n" +
		"  <skill>\n    <name>csv</name>\n    <description>Clean CSV files.</description>\n  </skill>\n" +
		"</available_skills>"
	if sys != want {
		t.Fatalf("system =\n%s\nwant\n%s", sys, want)
	}
	if tools := reqs[0].Tools; len(tools) != 1 || tools[0].Name != skill.ToolName {
		t.Fatalf("tools = %+v", tools)
	}

	results := toolResults(m)
	if len(results) != 2 {
		t.Fatalf("tool results = %+v", results)
	}
	wantPDF := "<skill name=\"pdf\" location=\"/skills/pdf\">\n" +
		"Relative paths in this skill are relative to /skills/pdf.\n\nUse pdftk.\n</skill>"
	if results[0].IsError || results[0].Text() != wantPDF {
		t.Fatalf("pdf result = %q", results[0].Text())
	}
	if !results[1].IsError || !strings.Contains(results[1].Text(), `unknown skill "deploy"; available skills: pdf, csv`) {
		t.Fatalf("deploy result = %+v", results[1])
	}
}

func TestFormat(t *testing.T) {
	inMemory := skill.Text("ignored")
	withFiles := dbBody{}
	tests := []struct {
		name  string
		skill skill.Skill
		text  string
		want  string
	}{
		{
			name:  "no files",
			skill: skill.Skill{Name: "csv", Body: inMemory},
			text:  "Use csvkit.",
			want:  "<skill name=\"csv\">\nUse csvkit.\n</skill>",
		},
		{
			name:  "only the attributes are escaped, the text is trimmed",
			skill: skill.Skill{Name: `a&"b"`, Dir: "/s/<a> & b", Body: withFiles},
			text:  "\n Run <cmd> 100% & \"stop\".\n\n",
			want: "<skill name=\"a&amp;&quot;b&quot;\" location=\"/s/&lt;a&gt; &amp; b\">\n" +
				"Relative paths in this skill are relative to /s/<a> & b.\n\n" +
				"Run <cmd> 100% & \"stop\".\n</skill>",
		},
		{
			name:  "files read through the tool",
			skill: skill.Skill{Name: `a&"b"`, Body: withFiles},
			want: "<skill name=\"a&amp;&quot;b&quot;\">\n" +
				"Read the files this skill refers to with the skill tool: name \"a&\"b\"\" and file set to their relative path.\n\n" +
				"\n</skill>",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := skill.Format(tt.skill, tt.text); got != tt.want {
				t.Fatalf("Format =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

func TestNothingToShow(t *testing.T) {
	hidden := skill.Skills{{Name: "deploy", Description: "Deploy.", Body: skill.Text("x"), DisableModelInvocation: true}}
	for _, s := range []skill.Skills{nil, hidden} {
		m := Script(Reply("ok"))
		sess, err := open(t, m, s)
		if err != nil {
			t.Fatal(err)
		}
		send(t, sess, "hi")
		req := m.Requests()[0]
		if len(req.Tools) != 0 || req.Messages[0].Text() != "You are a test agent." {
			t.Fatalf("request = %+v", req)
		}
	}
}

func TestInvalidSkills(t *testing.T) {
	body := skill.Text("x")
	tests := map[string]skill.Skills{
		"no name":        {{Description: "x", Body: body}},
		"no description": {{Name: "x", Body: body}},
		"no body":        {{Name: "x", Description: "x"}},
		"duplicate": {
			{Name: "x", Description: "a", Body: body},
			{Name: "x", Description: "b", Body: body, DisableModelInvocation: true},
		},
	}
	for name, s := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := open(t, Script(), s); err == nil {
				t.Fatal("Open succeeded")
			}
		})
	}
}

func TestRender(t *testing.T) {
	if got := skill.Render(nil); got != "" {
		t.Fatalf("Render(nil) = %q", got)
	}
	got := skill.Render([]skill.Skill{
		{Name: `a & "b"`, Description: "\n Use <a>\t100%\u3000of\n\n the \"time\" & more. "},
		{Name: " c  d ", Description: " \n"},
	})
	want := "The following skills provide specialized instructions for specific tasks.\n" +
		"When a task matches a skill's description, call the skill tool with the skill's name " +
		"to load its full instructions before doing the task.\n\n" +
		"<available_skills>\n" +
		"  <skill>\n    <name>a &amp; &quot;b&quot;</name>\n" +
		"    <description>Use &lt;a&gt; 100% of the &quot;time&quot; &amp; more.</description>\n  </skill>\n" +
		"  <skill>\n    <name> c  d </name>\n    <description></description>\n  </skill>\n" +
		"</available_skills>"
	if got != want {
		t.Fatalf("Render =\n%s\nwant\n%s", got, want)
	}
}

func TestFiles(t *testing.T) {
	fsys := fstest.MapFS{
		"pdf/SKILL.md":            {Data: []byte("---\ndescription: PDF.\n---\nRead references/forms.md.")},
		"pdf/references/forms.md": {Data: []byte("Form fields.")},
		"pdf/big.txt":             {Data: make([]byte, skill.MaxFileBytes+1)},
		"pdf/bin":                 {Data: []byte{'a', 0, 'b'}},
	}
	loaded, err := skill.FS{FS: fsys}.Load(t.Context())
	if err != nil || len(loaded) != 1 {
		t.Fatalf("load = %v, %v", loaded, err)
	}
	pdf := loaded[0]
	skills := skill.Skills{
		pdf,
		// The same files, also reachable by the model's own tools.
		{Name: "disk", Description: "On disk.", Dir: "/skills/disk", Body: pdf.Body},
		{Name: "bare", Description: "No files.", Body: skill.Text("Nothing.")},
	}
	calls := []struct {
		name, file string
		want       string
		isError    bool
	}{
		{
			name: "pdf",
			file: "",
			want: "<skill name=\"pdf\">\n" +
				"Read the files this skill refers to with the skill tool: name \"pdf\" and file set to their relative path.\n\n" +
				"Read references/forms.md.\n</skill>",
		},
		{name: "pdf", file: "references/forms.md", want: "Form fields."},
		{name: "pdf", file: "./references/../references/forms.md", want: "Form fields."},
		{name: "disk", file: "/skills/disk/references/forms.md", want: "Form fields."},
		{name: "pdf", file: "../secret", want: "is not a file inside skill", isError: true},
		{name: "pdf", file: "/etc/passwd", want: "is not a file inside skill", isError: true},
		{name: "pdf", file: `references\forms.md`, want: "is not a file inside skill", isError: true},
		{name: "pdf", file: "references", want: "is a directory", isError: true},
		{name: "pdf", file: "missing.md", want: "file does not exist", isError: true},
		{name: "pdf", file: "big.txt", want: "larger than", isError: true},
		{name: "pdf", file: "bin", want: "binary file", isError: true},
		{name: "bare", file: "x.md", want: `skill "bare" has no files`, isError: true},
	}
	var tcs []ai.ToolCall
	for i, c := range calls {
		tcs = append(tcs, loadCall(fmt.Sprint("c", i), c.name, c.file))
	}
	m := Script(Calls("", tcs...), Reply("done"))
	sess, err := open(t, m, skills)
	if err != nil {
		t.Fatal(err)
	}
	send(t, sess, "go")

	results := toolResults(m)
	if len(results) != len(calls) {
		t.Fatalf("results = %d, want %d", len(results), len(calls))
	}
	for i, c := range calls {
		got := results[i]
		var isMatch bool
		if c.isError {
			isMatch = strings.Contains(got.Text(), c.want)
		} else {
			isMatch = got.Text() == c.want
		}
		if got.IsError != c.isError || !isMatch {
			t.Errorf("%s %q: error=%v %q, want error=%v %q", c.name, c.file, got.IsError, got.Text(), c.isError, c.want)
		}
	}
}

// dbBody stands for a skill kept in a database: the catalog pins a version,
// and the instructions and files are fetched only when the model asks.
type dbBody struct {
	version string
	loads   *atomic.Int32
	err     error
	files   map[string][]byte
}

func (b dbBody) Load(ctx context.Context) (string, error) {
	b.loads.Add(1)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if b.err != nil {
		return "", b.err
	}
	return "Use version " + b.version + ".", nil
}

func (b dbBody) ReadFile(_ context.Context, name string) ([]byte, error) {
	data, ok := b.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return data, nil
}

func TestLazyBody(t *testing.T) {
	var loads atomic.Int32
	files := map[string][]byte{"ref.md": []byte("Reference."), "huge.md": make([]byte, skill.MaxFileBytes+1)}
	skills := skill.Skills{
		{Name: "sql", Description: "Write SQL.", Body: dbBody{version: "v3", loads: &loads, files: files}},
		{Name: "broken", Description: "Broken.", Body: dbBody{loads: &loads, err: errors.New("db timeout")}},
	}
	m := Script(
		Reply("hello"),
		Calls("",
			loadCall("c1", "sql", ""),
			loadCall("c2", "broken", ""),
			loadCall("c3", "sql", "ref.md"),
			loadCall("c4", "sql", "huge.md"),
		),
		Reply("done"),
	)
	sess, err := open(t, m, skills)
	if err != nil {
		t.Fatal(err)
	}
	send(t, sess, "hi")
	if n := loads.Load(); n != 0 {
		t.Fatalf("bodies loaded %d times before the model asked", n)
	}

	send(t, sess, "write a query")
	if n := loads.Load(); n != 2 {
		t.Fatalf("loads = %d, want 2", n)
	}
	results := toolResults(m)
	if len(results) != 4 {
		t.Fatalf("results = %+v", results)
	}
	wantSQL := "<skill name=\"sql\">\n" +
		"Read the files this skill refers to with the skill tool: name \"sql\" and file set to their relative path.\n\n" +
		"Use version v3.\n</skill>"
	if results[0].IsError || results[0].Text() != wantSQL {
		t.Fatalf("sql = %q", results[0].Text())
	}
	if !results[1].IsError || !strings.Contains(results[1].Text(), `load skill "broken": db timeout`) {
		t.Fatalf("broken = %+v", results[1])
	}
	if results[2].IsError || results[2].Text() != "Reference." {
		t.Fatalf("ref.md = %+v", results[2])
	}
	// The limit holds even when the FileReader does not check it.
	if !results[3].IsError || !strings.Contains(results[3].Text(), "larger than") {
		t.Fatalf("huge.md = %+v", results[3])
	}
}
