// Package todo gives the model a task list for long work, and can keep a
// turn going while items are left.
//
// Tool adds the todo_write tool. Each call replaces the whole list: a model
// rewrites a short list more reliably than it edits items by ID, and every
// call shows the full plan. The list is the Detail of the call's result,
// which is on the Path, so it survives restarts and compaction, and
// follows branches; List reads it:
//
//	sess, err := session.Open(ctx, store, head, assistant, todo.Tool{}, todo.Guard{})
//	for _, item := range todo.List(sess.State()) {
//		fmt.Println(item.Status, item.Content)
//	}
//
// Guard reminds the model of unfinished items when it is about to end the
// turn. It is optional: install Tool alone to let the model plan without
// being held to it.
package todo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/agent/tool"
	"github.com/xlanstar/harness/session"
)

// Names and defaults.
const (
	ToolName = "todo_write"
	// ReminderType is the type of the Custom steps by which Guard reminds
	// the model of unfinished items.
	ReminderType        = "todo.reminder"
	DefaultMaxItems     = 20
	DefaultMaxReminders = 2
)

// Status is the state of an item.
type Status string

// Statuses. StatusCancelled lets the model drop an item the plan no
// longer needs without claiming it was done.
const (
	StatusPending    Status = "pending"
	StatusInProgress Status = "in_progress"
	StatusCompleted  Status = "completed"
	StatusCancelled  Status = "cancelled"
)

// Item is one entry of the list.
type Item struct {
	Content string `json:"content"`
	Status  Status `json:"status"`
}

// IsDone reports whether the item needs no more work: completed or cancelled.
func (i Item) IsDone() bool { return i.Status == StatusCompleted || i.Status == StatusCancelled }

// listDetail is the Result.Detail of todo_write; its JSON is persisted on
// the Path.
type listDetail struct {
	Items []Item `json:"items"`
}

// List returns the list of the last successful todo_write call on the
// Path, or nil if there is none. Calls nested in a script (codemode) are
// not recorded, so they do not count.
func List(st session.State) []Item {
	for _, r := range slices.Backward(st.ToolResults(ToolName)) {
		var detail listDetail
		if !r.Result.IsError && json.Unmarshal(r.Result.Detail, &detail) == nil {
			return detail.Items
		}
	}
	return nil
}

// Tool is the extension that adds the todo_write tool.
//
// The tool is annotated ReadOnly: it only records the model's plan and
// touches nothing outside the conversation, so permission extensions such
// as approval let it run without asking.
type Tool struct {
	// MaxItems limits the length of the list (default 20).
	MaxItems int
}

var _ session.Extension = Tool{}

// Name implements the optional extension name.
func (Tool) Name() string { return "todo" }

// Rules implements rules.Provider. The tool description says what the tool
// does; these say how to keep the list useful.
func (Tool) Rules() []string {
	return []string{
		"Keep the todo list current: mark an item in_progress when you start it and completed as soon as it is done; " +
			"cancel items you no longer need instead of leaving them pending.",
		"Update the todo list together with other tool calls, never in a turn of its own.",
	}
}

// Install implements session.Extension.
func (t Tool) Install(b *session.Builder) error {
	maxItems := t.MaxItems
	if maxItems <= 0 {
		maxItems = DefaultMaxItems
	}
	b.AddTool(tool.MustNew(agent.ToolSpec{
		Name: ToolName,
		Description: "Write your task list for work with many steps (roughly more than ten tool calls): " +
			"a short plan of 3-7 items, sent together with your first tool calls and updated at milestones. " +
			"Each call replaces the whole list; an empty list clears it. Skip it for small tasks.",
		Schema:      schema(maxItems),
		Annotations: agent.Annotations{ReadOnly: true, Idempotent: true},
		Replay:      agent.ReplaySafe,
	}, write))
	return nil
}

func schema(maxItems int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"type":"object","properties":{"todos":{"type":"array","maxItems":%d,`+
		`"description":"The whole list in order; it replaces the previous one",`+
		`"items":{"type":"object","properties":{`+
		`"content":{"type":"string","minLength":1,"description":"What to do, in a few words"},`+
		`"status":{"type":"string","enum":["pending","in_progress","completed","cancelled"]}},`+
		`"required":["content","status"],"additionalProperties":false}}},`+
		`"required":["todos"],"additionalProperties":false}`, maxItems))
}

type writeArgs struct {
	Todos []Item `json:"todos"`
}

// write checks the list (the schema already bounds its length and
// statuses) and records it in the result's Detail.
func write(_ context.Context, in writeArgs) (agent.Result, error) {
	items := make([]Item, 0, len(in.Todos))
	var done, active int
	for _, item := range in.Todos {
		item.Content = strings.TrimSpace(item.Content)
		if item.Content == "" {
			return agent.Result{}, errors.New("every item needs a content")
		}
		switch {
		case item.IsDone():
			done++
		case item.Status == StatusInProgress:
			active++
		}
		items = append(items, item)
	}
	text := "Cleared the todo list."
	if len(items) > 0 {
		text = fmt.Sprintf("Updated the todo list: %d items, %d done, %d in progress.", len(items), done, active)
	}
	return agent.Result{Content: agent.Text(text), Detail: agent.JSON(listDetail{Items: items})}, nil
}

// Guard is the extension that keeps a turn going while the list of Tool
// has unfinished items: when the model is about to end the turn, it
// reminds the model of them and calls it again.
//
// Reminders are Custom steps of type ReminderType, so the count survives
// restarts. The model is reminded at most MaxReminders times of the same
// unfinished items; finishing, cancelling or rewording an item starts a new
// count. A turn ended by a hook (End) or a pause is not checked.
type Guard struct {
	// MaxReminders is how many times the model is reminded of the same
	// unfinished items (default 2).
	MaxReminders int
}

var _ session.Extension = Guard{}

// Name implements the optional extension name.
func (Guard) Name() string { return "todo.guard" }

// reminder is the Data of ReminderType steps: the unfinished items it was
// about.
type reminder struct {
	Open []string `json:"open"`
}

// Install implements session.Extension.
func (g Guard) Install(b *session.Builder) error {
	maxReminders := g.MaxReminders
	if maxReminders <= 0 {
		maxReminders = DefaultMaxReminders
	}
	b.BeforeSettle(func(_ context.Context, st session.State) []session.Command {
		open := slices.DeleteFunc(List(st), Item.IsDone)
		if len(open) == 0 {
			return nil
		}
		r := reminder{Open: make([]string, len(open))}
		for i, item := range open {
			r.Open[i] = item.Content
		}
		if timesReminded(st, r) >= maxReminders {
			return nil
		}
		return []session.Command{
			session.AppendCustom{Type: ReminderType, Data: agent.JSON(r), Content: agent.Text(reminderText(open))},
			session.Continue{},
		}
	})
	return nil
}

// timesReminded counts the reminders of st about the same unfinished items
// as r.
func timesReminded(st session.State, r reminder) int {
	var n int
	for _, raw := range st.Custom(ReminderType) {
		var prev reminder
		if json.Unmarshal(raw, &prev) == nil && slices.Equal(prev.Open, r.Open) {
			n++
		}
	}
	return n
}

func reminderText(open []Item) string {
	var text strings.Builder
	text.WriteString("Your todo list still has unfinished items:\n")
	for _, item := range open {
		fmt.Fprintf(&text, "- [%s] %s\n", item.Status, item.Content)
	}
	text.WriteString("Continue with them. If they are done or no longer needed, update the todo list first.")
	return text.String()
}
