// Package skill gives an agent skills: instructions for specific tasks that
// the model loads only when a task needs them (progressive disclosure).
//
// The instruction section lists the name and description of every skill;
// the skill tool returns the full instructions of one skill, or one of its
// files. The section stays small, and it does not change while the skills
// do not, so the prompt cache stays valid.
//
// # Catalog and body
//
// A [Skill] is a catalog entry (name, description) plus a [Body] that
// provides its instructions. The catalog is loaded before the session
// opens, since Install must not do I/O; a body is loaded only when the
// model asks for the skill, and may do I/O then. Skills from files carry
// their instructions in memory; skills in a database can list name,
// description and version, and fetch the instructions on demand.
//
// [Load] reads [Source]s in order, and the first skill with a name wins:
//
//	skills, err := skill.Load(ctx,
//		skill.FS{FS: builtin, Root: "skills"}, // embed.FS, listed first so it cannot be overridden
//		skill.Dir(".agents/skills"),           // project, on disk
//		skill.SourceFunc(func(ctx context.Context) (skill.Skills, error) {
//			return catalog(ctx, db, tenant)   // name, description, version; Body fetches the rest
//		}),
//	)
//	if err != nil {
//		log.Print(err) // what could not be loaded; the rest is usable
//	}
//	sess, err := session.Open(ctx, store, head, assistant{}, skills)
//
// [FS] reads the Agent Skills format, a directory holding a SKILL.md with
// YAML frontmatter, from any fs.FS; set its Parse to read another format.
// Skills is a plain slice, so it can also be built, filtered or sorted
// directly.
//
// # Files of a skill
//
// A skill may refer to files next to its instructions (references,
// scripts). When its Body implements [FileReader], the skill tool reads
// them on request, wherever they are stored. When the model's own tools
// can reach them too (for example to run a script), Dir says where.
package skill

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	"github.com/futurenestit/harness/agent"
	"github.com/futurenestit/harness/agent/tool"
	"github.com/futurenestit/harness/session"
)

// Section is the name of the instruction section listing the skills.
const Section = "skills"

// ToolName is the name of the tool that loads a skill.
const ToolName = "skill"

// MaxFileBytes is the largest file of a skill the skill tool returns.
const MaxFileBytes = 256 << 10

// Skill is one skill: a catalog entry and the Body behind it.
type Skill struct {
	// Name identifies the skill; the model passes it to the skill tool.
	Name string
	// Description says what the skill does and when to use it. Until the
	// skill is loaded, it is all the model knows about the skill.
	Description string
	// Dir is the directory of the skill's files as the model's own tools
	// see it. Empty when they cannot reach the files.
	Dir string
	// Body provides the instructions when the model loads the skill.
	Body Body
	// DisableModelInvocation keeps the skill from the model: it is neither
	// listed nor loadable. The application may still use it, for example
	// for a slash command.
	DisableModelInvocation bool
}

// Body provides the instructions of a skill. The skill tool calls Load each
// time the model loads the skill; it may do I/O and must honor ctx. A
// Body should return the same instructions for as long as its catalog entry
// is listed (pin a version), so that what the model chose by is what it
// gets. Errors are reported to the model as a failed tool call.
type Body interface {
	Load(ctx context.Context) (string, error)
}

// FileReader is implemented by bodies whose skill has files. name is a
// slash-separated path relative to the skill's directory, already checked
// with fs.ValidPath.
type FileReader interface {
	ReadFile(ctx context.Context, name string) ([]byte, error)
}

// Text is a Body held in memory.
type Text string

// Load implements Body.
func (t Text) Load(context.Context) (string, error) { return string(t), nil }

// Skills is an extension that adds the skills section and the skill tool.
// Skills with DisableModelInvocation are left out; when none is left,
// nothing is added. Install fails on a skill without a name, description or
// body, and on repeated names.
type Skills []Skill

var _ session.Extension = Skills(nil)

// Name implements the optional extension name.
func (Skills) Name() string { return "skill" }

// Install implements session.Extension.
func (s Skills) Install(b *session.Builder) error {
	list, err := s.visible()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}
	b.AddSection(Section, Render(list))
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: ToolName,
		Description: "Load the full instructions of a skill listed in <available_skills>. " +
			"Call it as soon as a task matches a skill's description, before doing the task. " +
			"Pass file to read a file of the skill instead, such as a reference its instructions point to.",
		Annotations: agent.Annotations{ReadOnly: true, Idempotent: true},
		Replay:      agent.ReplaySafe,
	}, loadFunc(list)))
	return nil
}

// visible returns the skills the model may use, after checking them.
func (s Skills) visible() ([]Skill, error) {
	var (
		out  []Skill
		errs []error
	)
	seen := map[string]bool{}
	for _, sk := range s {
		if err := check(sk, seen); err != nil {
			errs = append(errs, err)
			continue
		}
		seen[sk.Name] = true
		if !sk.DisableModelInvocation {
			out = append(out, sk)
		}
	}
	return out, errors.Join(errs...)
}

// check reports why sk cannot be installed, given the names already seen.
func check(sk Skill, seen map[string]bool) error {
	switch {
	case strings.TrimSpace(sk.Name) == "":
		return errors.New("skill without a name")
	case seen[sk.Name]:
		return fmt.Errorf("duplicate skill %q", sk.Name)
	case strings.TrimSpace(sk.Description) == "":
		return fmt.Errorf("skill %q has no description", sk.Name)
	case sk.Body == nil:
		return fmt.Errorf("skill %q has no body", sk.Name)
	}
	return nil
}

type loadArgs struct {
	Name string `json:"name" jsonschema:"Name of the skill, as listed in <available_skills>"`
	File string `json:"file,omitempty" jsonschema:"A file of the skill to read instead of its instructions, relative to the skill's directory (for example references/forms.md)"`
}

func loadFunc(list []Skill) func(context.Context, loadArgs) (string, error) {
	return func(ctx context.Context, in loadArgs) (string, error) {
		for _, sk := range list {
			if sk.Name != in.Name {
				continue
			}
			if in.File != "" {
				return readFile(ctx, sk, in.File)
			}
			text, err := sk.Body.Load(ctx)
			if err != nil {
				return "", fmt.Errorf("load skill %q: %w", sk.Name, err)
			}
			return Format(sk, text), nil
		}
		names := make([]string, len(list))
		for i, sk := range list {
			names[i] = sk.Name
		}
		return "", fmt.Errorf("unknown skill %q; available skills: %s", in.Name, strings.Join(names, ", "))
	}
}

// readFile returns a text file of sk. name is relative to the skill's
// directory; a path inside Dir is accepted too.
func readFile(ctx context.Context, sk Skill, name string) (string, error) {
	fr, ok := sk.Body.(FileReader)
	if !ok {
		return "", fmt.Errorf("skill %q has no files", sk.Name)
	}
	if sk.Dir != "" && filepath.IsAbs(name) {
		if rel, err := filepath.Rel(sk.Dir, name); err == nil {
			name = filepath.ToSlash(rel)
		}
	}
	name = path.Clean(strings.TrimPrefix(name, "./"))
	if !validPath(name) {
		return "", fmt.Errorf("%q is not a file inside skill %q; use a path relative to its directory", name, sk.Name)
	}
	data, err := fr.ReadFile(ctx, name)
	switch {
	case err != nil:
		return "", fmt.Errorf("skill %q: %w", sk.Name, err)
	case len(data) > MaxFileBytes:
		return "", fmt.Errorf("skill %q: %s is %d bytes, larger than the %d byte limit",
			sk.Name, name, len(data), MaxFileBytes)
	case bytes.IndexByte(data[:min(len(data), binarySniffLen)], 0) >= 0:
		return "", fmt.Errorf("skill %q: %s is a binary file", sk.Name, name)
	case len(data) == 0:
		return "(empty file)", nil
	}
	return strings.ToValidUTF8(string(data), "\uFFFD"), nil
}

// binarySniffLen is how much of a file is searched for a NUL byte to tell
// binary from text.
const binarySniffLen = 8000

// validPath reports whether name is a file path inside a skill's directory.
// Backslashes are rejected: on Windows, an fs.FS may treat them as
// separators.
func validPath(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.Contains(name, "\\")
}

// Render returns the section text listing skills, in order. It returns ""
// for no skills, which removes the section when sent with SetSection.
func Render(skills []Skill) string {
	if len(skills) == 0 {
		return ""
	}
	const (
		header = "The following skills provide specialized instructions for specific tasks.\n" +
			"When a task matches a skill's description, call the " + ToolName +
			" tool with the skill's name to load its full instructions before doing the task.\n\n" +
			"<available_skills>\n"
		footer    = "</available_skills>"
		skillOpen = "  <skill>\n    <name>"
		skillMid  = "</name>\n    <description>"
		skillEnd  = "</description>\n  </skill>\n"
	)
	// Size the buffer once: unescaped lengths are a close lower bound, so
	// the builder rarely has to regrow.
	n := len(header) + len(footer)
	for _, sk := range skills {
		n += len(skillOpen) + len(sk.Name) + len(skillMid) + len(sk.Description) + len(skillEnd)
	}
	var sb strings.Builder
	sb.Grow(n)
	sb.WriteString(header)
	for _, sk := range skills {
		sb.WriteString(skillOpen)
		writeEscaped(&sb, sk.Name)
		sb.WriteString(skillMid)
		// Collapse whitespace runs to single spaces without building the
		// intermediate slice and string of strings.Join(strings.Fields(...)).
		first := true
		for f := range strings.FieldsSeq(sk.Description) {
			if !first {
				sb.WriteByte(' ')
			}
			first = false
			writeEscaped(&sb, f)
		}
		sb.WriteString(skillEnd)
	}
	sb.WriteString(footer)
	return sb.String()
}

// Format returns what the skill tool answers when sk is loaded with the
// instructions text: the instructions, and how to reach the skill's files
// when it has any. Applications can use it to expand a skill themselves,
// for example for a slash command.
func Format(sk Skill, text string) string {
	const (
		dirNote   = "Relative paths in this skill are relative to "
		filesNote = "Read the files this skill refers to with the " + ToolName + " tool: name \""
		filesTail = "\" and file set to their relative path.\n\n"
	)
	text = strings.TrimSpace(text)
	_, hasFiles := sk.Body.(FileReader)

	// Upper bound of the unescaped size, so the builder allocates once.
	var sb strings.Builder
	sb.Grow(len(`<skill name="" location="">`) + len(sk.Name) + 2*len(sk.Dir) +
		len(filesNote) + len(filesTail) + len(sk.Name) + len(text) + len("\n\n</skill>"))

	sb.WriteString(`<skill name="`)
	writeEscaped(&sb, sk.Name)
	sb.WriteByte('"')
	if sk.Dir != "" {
		sb.WriteString(` location="`)
		writeEscaped(&sb, sk.Dir)
		sb.WriteByte('"')
	}
	sb.WriteString(">\n")
	switch {
	case sk.Dir != "":
		sb.WriteString(dirNote)
		sb.WriteString(sk.Dir)
		sb.WriteString(".\n\n")
	case hasFiles:
		sb.WriteString(filesNote)
		sb.WriteString(sk.Name)
		sb.WriteString(filesTail)
	}
	sb.WriteString(text)
	sb.WriteString("\n</skill>")
	return sb.String()
}

// escaper is built once: NewReplacer constructs a lookup table, which cost
// ~9 KB and a dozen allocations per call when built inside escape. A
// Replacer is immutable and safe for concurrent use.
var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

// writeEscaped writes s to sb with XML special characters escaped, without
// materializing the escaped string.
func writeEscaped(sb *strings.Builder, s string) {
	// Writes to a strings.Builder cannot fail.
	_, _ = escaper.WriteString(sb, s)
}
