package structural_test

import (
	"slices"
	"testing"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/ai/aitest"
	"github.com/xlanstar/harness/extension/compact/structural"
)

func called(id, name string, args map[string]string) ai.Message {
	c := aitest.Call(id, name, args)
	return ai.Message{Role: ai.RoleAssistant, Content: []ai.Part{{Type: ai.PartToolCall, ToolCall: &c}}}
}

func result(call ai.Message, text string, isError bool) ai.Message {
	c := call.ToolCalls()[0]
	return ai.Message{
		Role:       ai.RoleTool,
		ToolCallID: c.ID,
		ToolName:   c.Name,
		Content:    []ai.Part{ai.TextPart(text)},
		IsError:    isError,
	}
}

// conversation is a short coding session touching every default section.
func conversation() []ai.Message {
	read := called("c1", "read", map[string]string{"path": "auth/login.go"})
	failedEdit := called("c2", "edit", map[string]string{"path": "auth/login.go"})
	retriedEdit := called("c3", "edit", map[string]string{"path": "auth/login.go", "oldText": "b"})
	failedTest := called("c4", "bash", map[string]string{"command": "go test ./auth"})
	commit := called("c5", "bash", map[string]string{"command": "git commit -am fix"})
	return []ai.Message{
		ai.UserText("ok"),
		ai.UserText("Fix the login bug\nIt rejects valid passwords."),
		read, result(read, "package auth", false),
		failedEdit, result(failedEdit, "oldText not found", true),
		retriedEdit, result(retriedEdit, "edited", false),
		failedTest, result(failedTest, "FAIL auth\nTestLogin", true),
		ai.AssistantText("The test still fails."),
		ai.UserText("Always run the linter too.\nAlso never push."),
		ai.UserText("why do you always run the linter?"),
		commit, result(commit, "[main 1a2b3c4] fix(auth): accept valid passwords\n 1 file changed", false),
	}
}

func TestDefault(t *testing.T) {
	msgs := conversation()
	tests := []struct {
		section  structural.Section
		expected []string
	}{
		{
			section:  structural.Goals(),
			expected: []string{"Fix the login bug", "Always run the linter too.", "why do you always run the linter?"},
		},
		{section: structural.Preferences(), expected: []string{"Always run the linter too."}},
		{section: structural.Files("Files Modified", "edit", "write"), expected: []string{"auth/login.go"}},
		{section: structural.Files("Files Read", "read"), expected: []string{"auth/login.go"}},
		{section: structural.Commits(), expected: []string{"1a2b3c4 fix(auth): accept valid passwords"}},
		{
			section:  structural.Errors(),
			expected: []string{"bash go test ./auth: FAIL auth TestLogin"}, // the edit was retried
		},
		{section: structural.Transcript(), expected: []string{
			"user: ok",
			"user: Fix the login bug It rejects valid passwords.",
			"→ read auth/login.go",
			"→ edit auth/login.go",
			"→ edit auth/login.go",
			"→ bash go test ./auth",
			"assistant: The test still fails.",
			"user: Always run the linter too. Also never push.",
			"user: why do you always run the linter?",
			"→ bash git commit -am fix",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.section.Title, func(t *testing.T) {
			got := tt.section.Extract(msgs)
			if !slices.Equal(got, tt.expected) {
				t.Errorf("Extract = %q, want %q", got, tt.expected)
			}
		})
	}
	var titles []string
	for _, s := range structural.Default() {
		titles = append(titles, s.Title)
	}
	expected := []string{"Goals", "Preferences", "Files Modified", "Files Read", "Commits", "Errors", "Transcript"}
	if !slices.Equal(titles, expected) {
		t.Errorf("Default titles = %q", titles)
	}
}

func TestErrors_retryElsewhereDoesNotResolve(t *testing.T) {
	failed := called("c1", "edit", map[string]string{"path": "a.go"})
	other := called("c2", "edit", map[string]string{"path": "b.go"})
	msgs := []ai.Message{failed, result(failed, "no match", true), other, result(other, "ok", false)}
	got := structural.Errors().Extract(msgs)
	if !slices.Equal(got, []string{"edit a.go: no match"}) {
		t.Errorf("Errors = %q", got)
	}
}

func TestErrors_onlyALaterSuccessResolves(t *testing.T) {
	failedA := called("c1", "edit", map[string]string{"path": "a.go"})
	failedTest := called("c2", "bash", map[string]string{"command": "go test"})
	editedB := called("c3", "edit", map[string]string{"path": "b.go"})
	failedB := called("c4", "edit", map[string]string{"path": "b.go"})
	failedAAgain := called("c5", "edit", map[string]string{"path": "a.go"})
	unanswered := called("c6", "bash", map[string]string{"command": "go test"})
	editedA := called("c7", "edit", map[string]string{"path": "a.go"})
	got := structural.Errors().Extract([]ai.Message{
		failedA, result(failedA, "e1", true),
		failedTest, result(failedTest, "e2", true),
		editedB, result(editedB, "ok", false),
		failedB, result(failedB, "e3", true),
		failedAAgain, result(failedAAgain, "e4", true),
		unanswered,
		editedA, result(editedA, "ok", false),
	})
	expected := []string{"bash go test: e2", "edit b.go: e3"}
	if !slices.Equal(got, expected) {
		t.Errorf("Errors = %q, want %q", got, expected)
	}
}
