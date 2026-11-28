package skill

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Parse parses a SKILL.md: YAML frontmatter between "---" lines, then the
// instructions, which become a [Text] body. It reads name, description and
// disable-model-invocation and ignores other keys. Name may be empty ([FS]
// uses the directory name); a missing description is an error. Wrap it to
// read more keys or another format, and set it as [FS].Parse.
//
// Only the YAML a frontmatter needs is supported: top-level keys with plain,
// quoted or block (| and >) scalar values.
func Parse(data []byte) (Skill, error) {
	head, body, err := split(data)
	if err != nil {
		return Skill{}, err
	}
	fields, err := frontmatter(head)
	if err != nil {
		return Skill{}, err
	}
	var sk Skill
	if sk.Name, err = fields.value("name"); err != nil {
		return Skill{}, err
	}
	if sk.Description, err = fields.value("description"); err != nil {
		return Skill{}, err
	}
	disable, err := fields.value("disable-model-invocation")
	if err != nil {
		return Skill{}, err
	}
	switch {
	case disable == "" || strings.EqualFold(disable, "false"):
	case strings.EqualFold(disable, "true"):
		sk.DisableModelInvocation = true
	default:
		return Skill{}, fmt.Errorf("disable-model-invocation: %q is not a boolean", disable)
	}
	sk.Name = strings.TrimSpace(sk.Name)
	sk.Description = strings.TrimSpace(sk.Description)
	if sk.Description == "" {
		return Skill{}, errors.New("missing description")
	}
	sk.Body = Text(body)
	return sk, nil
}

// split returns the frontmatter lines and the trimmed body of a SKILL.md.
func split(data []byte) (head []string, body string, err error) {
	text := strings.ReplaceAll(strings.TrimPrefix(string(data), "\ufeff"), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if strings.TrimRight(lines[0], " \t") != "---" {
		return nil, "", errors.New("missing frontmatter")
	}
	for i := 1; i < len(lines); i++ {
		if t := strings.TrimRight(lines[i], " \t"); t == "---" || t == "..." {
			return lines[1:i], strings.TrimSpace(strings.Join(lines[i+1:], "\n")), nil
		}
	}
	return nil, "", errors.New("unterminated frontmatter")
}

// raw is the unparsed value of a top-level key: the rest of its line and
// the lines that continue it.
type raw struct {
	first string
	more  []string
}

type fields map[string]raw

func frontmatter(lines []string) (fields, error) {
	out := fields{}
	for i := 0; i < len(lines); {
		line := lines[i]
		i++
		if isBlank(line) || strings.HasPrefix(line, "#") {
			continue
		}
		if continues(line) {
			return nil, fmt.Errorf("frontmatter line %d: unexpected indentation", i)
		}
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("frontmatter line %d: expected \"key: value\"", i)
		}
		r := raw{first: strings.TrimSpace(rest)}
		for i < len(lines) && (isBlank(lines[i]) || continues(lines[i])) {
			r.more = append(r.more, lines[i])
			i++
		}
		for len(r.more) > 0 && isBlank(r.more[len(r.more)-1]) {
			r.more = r.more[:len(r.more)-1]
		}
		out[strings.TrimSpace(key)] = r
	}
	return out, nil
}

// continues reports whether line belongs to the value of the key above it:
// it is indented, or it is a sequence item.
func continues(line string) bool {
	return strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "-")
}

func isBlank(s string) bool { return strings.TrimSpace(s) == "" }

// value returns the scalar value of key, or "" if it is absent.
func (f fields) value(key string) (string, error) {
	r, ok := f[key]
	if !ok {
		return "", nil
	}
	v, err := r.scalar()
	if err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	return v, nil
}

func (r raw) scalar() (string, error) {
	switch {
	case strings.HasPrefix(r.first, "|"), strings.HasPrefix(r.first, ">"):
		return block(r.first[0] == '>', r.more), nil
	case strings.HasPrefix(r.first, `"`), strings.HasPrefix(r.first, "'"):
		return quoted(fold(append([]string{r.first}, r.more...)))
	}
	first, _, _ := strings.Cut(r.first, " #")
	if strings.HasPrefix(first, "#") {
		first = ""
	}
	return fold(append([]string{first}, r.more...)), nil
}

// fold joins the lines of a flow scalar: line breaks become spaces, and
// blank lines become line breaks.
func fold(lines []string) string {
	var sb strings.Builder
	blank := false
	for _, l := range lines {
		l = strings.TrimSpace(l)
		switch {
		case l == "":
			blank = true
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			continue
		case sb.Len() > 0 && !blank:
			sb.WriteByte(' ')
		}
		blank = false
		sb.WriteString(l)
	}
	return strings.TrimSpace(sb.String())
}

// block returns a literal (|) or folded (>) block scalar.
func block(folded bool, lines []string) string {
	indent := -1
	for _, l := range lines {
		if isBlank(l) {
			continue
		}
		if n := len(l) - len(strings.TrimLeft(l, " \t")); indent < 0 || n < indent {
			indent = n
		}
	}
	text := make([]string, len(lines))
	for i, l := range lines {
		if !isBlank(l) {
			text[i] = strings.TrimRight(l[indent:], " \t")
		}
	}
	if folded {
		return fold(text)
	}
	return strings.Join(text, "\n")
}

// quoted returns the value of a single- or double-quoted scalar, which may
// be followed by a comment.
func quoted(s string) (string, error) {
	quote := s[0]
	end := -1
	for i := 1; i < len(s) && end < 0; i++ {
		switch {
		case quote == '"' && s[i] == '\\':
			i++
		case quote == '\'' && s[i] == '\'' && i+1 < len(s) && s[i+1] == '\'':
			i++
		case s[i] == quote:
			end = i
		}
	}
	if end < 0 {
		return "", errors.New("unterminated quoted string")
	}
	if rest := strings.TrimSpace(s[end+1:]); rest != "" && !strings.HasPrefix(rest, "#") {
		return "", fmt.Errorf("unexpected %q after quoted string", rest)
	}
	if quote == '\'' {
		return strings.ReplaceAll(s[1:end], "''", "'"), nil
	}
	v, err := strconv.Unquote(s[:end+1])
	if err != nil {
		return "", fmt.Errorf("invalid double-quoted string: %w", err)
	}
	return v, nil
}
