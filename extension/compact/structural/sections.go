package structural

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/xlanstar/harness/ai"
)

// Default returns the sections of New(): Goals, Preferences, files
// modified by the edit and write tools and read by read, Commits, Errors
// and Transcript.
func Default() []Section {
	return []Section{
		Goals(),
		Preferences(),
		Files("Files Modified", "edit", "write"),
		Files("Files Read", "read"),
		Commits(),
		Errors(),
		Transcript(),
	}
}

var (
	ackPattern        = regexp.MustCompile(`(?i)^(ok|okay|yes|no|sure|yep|yeah|go on|continue|thanks|thank you|thx)\W*$`)
	preferencePattern = regexp.MustCompile(`(?i)\bprefer(s|red|ring)?\s+\w|\bdon'?t want\b|` +
		`\balways (use|do|run|keep|make|write|add|put|include)\b|` +
		`\bnever (use|do|run|push|commit|write|add|remove|delete|include)\b|` +
		`\bplease (use|avoid|keep|make|don'?t|do not)\b|\bstop (doing|using|adding|running|writing)\b|` +
		`不要|不用|別再|别再|以後|以后|下次|必須|必须|記住|记住`)
	questionPattern = regexp.MustCompile(`(?i)^(what|where|when|who|why|how|which)\b|為什麼|为什么|怎麼|怎么|如何|什麼|什么|哪`)
	// commitPattern matches git commit's first output line: "[main 1a2b3c4] subject".
	commitPattern = regexp.MustCompile(`(?m)^\[[^\]\s]+(?: \(root-commit\))? ([0-9a-f]{7,40})\] (.+)$`)
)

// Goals lists the first substantial line of each user message, keeping
// the first three as the founding request and the latest seven.
func Goals() Section {
	return Section{Title: "Goals", Keep: firstAndLatest(3, 10), Extract: func(msgs []ai.Message) []string {
		return firstUserLines(msgs, isGoal)
	}}
}

// Preferences lists user lines that state how to work ("always run the
// tests", "不要 force push"), at most one per message; questions about
// them do not count.
func Preferences() Section {
	return Section{Title: "Preferences", Keep: Latest(10), Extract: func(msgs []ai.Message) []string {
		return firstUserLines(msgs, isPreference)
	}}
}

func isGoal(line string) bool {
	isAck := ackPattern.MatchString(line) || strings.HasPrefix(line, "```")
	return utf8.RuneCountInString(line) > 5 && !isAck
}

func isPreference(line string) bool {
	isAsking := strings.HasSuffix(line, "?") || strings.HasSuffix(line, "？")
	isQuestion := isAsking && questionPattern.MatchString(line)
	return utf8.RuneCountInString(line) <= 200 && preferencePattern.MatchString(line) && !isQuestion
}

// firstUserLines returns, for each user message, its first line that
// matches.
func firstUserLines(msgs []ai.Message, match func(line string) bool) []string {
	var lines []string
	for _, m := range msgs {
		if m.Role != ai.RoleUser {
			continue
		}
		for line := range strings.Lines(m.Text()) {
			if line = strings.TrimSpace(line); match(line) {
				lines = append(lines, clip(line, 200))
				break
			}
		}
	}
	return lines
}

// Files lists the "path" (or "file_path") argument of successful calls to
// the named tools.
func Files(title string, tools ...string) Section {
	return Section{Title: title, Keep: Latest(20), Extract: func(msgs []ai.Message) []string {
		var paths []string
		for _, c := range calls(msgs) {
			if slices.Contains(tools, c.Name) && !c.isFailed() {
				if path := stringArg(c.Args, "path", "file_path"); path != "" {
					paths = append(paths, path)
				}
			}
		}
		return paths
	}}
}

// Commits lists the commits that tool output reports as made.
func Commits() Section {
	return Section{Title: "Commits", Keep: Latest(10), Extract: func(msgs []ai.Message) []string {
		var commits []string
		for _, m := range msgs {
			if m.Role == ai.RoleTool && !m.IsError {
				for _, match := range commitPattern.FindAllStringSubmatch(m.Text(), -1) {
					commits = append(commits, match[1]+" "+clip(match[2], 120))
				}
			}
		}
		return commits
	}}
}

// Errors lists failed tool calls, except those a later call of the same
// tool on the same target (path, command…, or else all arguments) got
// past. The
// recent messages kept after the summary may resolve the rest.
func Errors() Section {
	return Section{Title: "Errors", Keep: Latest(5), Extract: func(msgs []ai.Message) []string {
		all := calls(msgs)
		firstFailed := slices.IndexFunc(all, call.isFailed)
		if firstFailed < 0 {
			return nil
		}
		// Walking back, the calls that got past a failure are seen before
		// it: each target, a JSON decode, is computed once instead of once
		// per earlier failure.
		type attempt struct{ name, target string }
		passed := map[attempt]bool{}
		var errs []string
		for _, c := range slices.Backward(all[firstFailed:]) {
			switch {
			case c.isFailed():
				if !passed[attempt{name: c.Name, target: c.target()}] {
					label := strings.TrimSpace(c.Name + " " + clip(subject(c.Args), 80))
					errs = append(errs, label+": "+clip(c.result.Text(), 200))
				}
			case c.result != nil:
				passed[attempt{name: c.Name, target: c.target()}] = true
			}
		}
		slices.Reverse(errs)
		return errs
	}}
}

// Transcript lists user and assistant text and the tool calls, clipped,
// keeping the last 60.
func Transcript() Section {
	return Section{Title: "Transcript", Keep: tail(60), Extract: func(msgs []ai.Message) []string {
		var lines []string
		for _, m := range msgs {
			switch m.Role {
			case ai.RoleUser:
				lines = append(lines, "user: "+clip(m.Text(), 256))
			case ai.RoleAssistant:
				if text := m.Text(); strings.TrimSpace(text) != "" {
					lines = append(lines, "assistant: "+clip(text, 200))
				}
				for _, c := range m.ToolCalls() {
					lines = append(lines, "→ "+c.Name+" "+clip(subject(c.Args), 120))
				}
			}
		}
		return lines
	}}
}

// call is a tool call with its result, nil when the result is not among
// the messages.
type call struct {
	ai.ToolCall
	result *ai.Message
}

func (c call) isFailed() bool { return c.result != nil && c.result.IsError }

// target identifies what a call acts on, so a retry on it is recognized.
func (c call) target() string {
	if s := subject(c.Args); s != "" {
		return s
	}
	return string(c.Args)
}

// subject is what a call acts on, or "" when it has none of the usual
// arguments.
func subject(args json.RawMessage) string {
	return stringArg(args, "path", "file_path", "command", "pattern", "query", "url")
}

func calls(msgs []ai.Message) []call {
	var out []call
	index := map[string]int{}
	for i, m := range msgs {
		for _, tc := range m.ToolCalls() {
			index[tc.ID] = len(out)
			out = append(out, call{ToolCall: tc})
		}
		if j, ok := index[m.ToolCallID]; ok && m.Role == ai.RoleTool {
			out[j].result = &msgs[i]
		}
	}
	return out
}

// stringArg returns the first of keys whose argument is a non-empty string.
func stringArg(args json.RawMessage, keys ...string) string {
	var fields map[string]any
	if json.Unmarshal(args, &fields) != nil {
		return ""
	}
	for _, key := range keys {
		if s, ok := fields[key].(string); ok && s != "" {
			return s
		}
	}
	return ""
}
