package session

import (
	"encoding/json"
	"maps"
	"slices"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
)

// Defaults are the settings provided by the Builder; Config steps override
// them along the Path.
type Defaults struct {
	Model    string
	Thinking ai.Thinking
	Sections []Section
	Tools    []string // active tools
}

// PendingCall is a suspended tool call without a result.
type PendingCall struct {
	CallID  string
	Name    string
	Args    json.RawMessage
	Layer   string // gate name, or "tool"
	Reason  string
	Token   string
	Detail  json.RawMessage
	Resumed bool            // a Resume was recorded; the next Run re-enters the layer
	Payload json.RawMessage // payload of that Resume
}

// State is the result of Project(Path).
type State struct {
	Head     string
	Messages []ai.Message // what is sent to the model (compaction and ContextEdit applied)
	Model    string       // effective model ref
	Thinking ai.Thinking
	Sections []Section // effective instructions
	Tools    []string  // active tools
	Pending  []PendingCall
	Usage    ai.Usage  // model, tools, compaction and custom steps along the Path
	Turn     TurnStats // the current turn, or the last one until the next starts
	Settled  bool

	loadout               *Loadout // what the model last saw
	entries               []entry
	results               []agent.ToolResult         // every tool result on the Path, in write order
	toolCalls             []*agent.BatchCall         // every tool call on the Path, in order; shared with the projector
	contextEdits          map[string]ContextEditBody // by target step ID
	customs               []customRecord
	lastUserText          string
	lastAnswer            string
	summary               string
	compactionID          string // last Compaction step
	usageAnchorID         string // last assistant message that reported usage
	usageAnchorTokens     int    // context tokens reported by usageAnchorID
	sendIDs               map[string]bool
	batch                 *agent.Batch     // unfinished calls of the last assistant message
	endedIteration        *agent.Iteration // iteration that ended exactly at Head
	lastRole              ai.Role          // role of the last conversation entry
	isLastBatchTerminated bool             // the last complete batch terminated
	failure               string           // model error that ended the turn, not settled yet
	outcome               *SettledBody     // body of the last Settled step while Settled
}

// TurnStats counts what happened in a turn. A turn starts at the first user
// message or Resume after the previous turn stopped (Settled, or every call
// of the last batch answered or suspended), so Steer and FollowUp messages
// and crash recovery stay in the same turn. The usage of compactions and
// custom steps counts only within a turn.
type TurnStats struct {
	StartID    string   // the user message or Resume step that started the turn
	ModelCalls int      // assistant messages, including aborted and failed ones
	ToolCalls  int      // tool results recorded
	Usage      ai.Usage // model, tools, compaction and custom steps
}

type customRecord struct {
	typ  string
	data json.RawMessage
}

// Custom returns the Data of Custom and CustomMessage steps of type typ
// along the Path, in order.
func (s State) Custom(typ string) []json.RawMessage {
	var data []json.RawMessage
	for _, record := range s.customs {
		if record.typ == typ {
			data = append(data, record.data)
		}
	}
	return data
}

// ToolResults returns the recorded results of calls to the named tools along
// the Path, in the order they were written; with no names, all of them.
// Compaction and ContextEdit do not affect them: Content is what was
// recorded. Args are the arguments the call ran with (after gates).
// Result.Data is not recorded, so it is always nil. Nested calls are not
// included.
func (s State) ToolResults(names ...string) []agent.ToolResult {
	if len(names) == 0 {
		return slices.Clone(s.results)
	}
	var results []agent.ToolResult
	for _, result := range s.results {
		if slices.Contains(names, result.Name) {
			results = append(results, result)
		}
	}
	return results
}

// ToolCalls returns the tool calls of the assistant messages along the Path,
// in order, each with what the Path recorded about it: Status, the
// effective Args (recorded with ToolStarted or Suspend; nil when the call's
// own arguments ran), the latest suspension and Resume, and the Result once
// it is CallDone. A UI shows the progress of each call from it. Nested calls
// are not included. A call ID reused by a later message (some providers do)
// is listed once per call; Status, Args and Result follow the latest call
// with that ID from then on. Each call has a Result of its own, so a caller
// changing it does not change what others see; the slices it holds (Args,
// Content) are shared and must not be modified.
func (s State) ToolCalls() []agent.BatchCall {
	if s.toolCalls == nil {
		return nil
	}
	calls := make([]agent.BatchCall, len(s.toolCalls))
	for i, call := range s.toolCalls {
		calls[i] = *call
		if call.Result != nil {
			result := *call.Result
			calls[i].Result = &result
		}
	}
	return calls
}

// LastUserText returns the text of the last user message written by Send.
func (s State) LastUserText() string { return s.lastUserText }

// IsSent reports whether a Send with this ID wrote its message on the Path.
// A Send an OnInput hook handled wrote nothing, so it is not reported.
func (s State) IsSent(id string) bool { return id != "" && s.sendIDs[id] }

// Outcome returns how the last turn ended: the body of the last Settled
// step, while Settled. It reports false when nothing is settled (no Settled
// step yet, or new input or a Resume since) and when that body does not
// decode. A model error that ended the turn without a Settled step yet is
// not reported: recovery writes that Settled.
func (s State) Outcome() (SettledBody, bool) {
	if s.outcome == nil {
		return SettledBody{}, false
	}
	return *s.outcome, true
}

// LastAnswer returns the text of the last assistant message.
func (s State) LastAnswer() string { return s.lastAnswer }

// Loadout returns what the model last saw (instructions and tools).
func (s State) Loadout() Loadout {
	if s.loadout == nil {
		return Loadout{}
	}
	return *s.loadout
}

type entryKind int

const (
	entryMessage entryKind = iota
	entryCustom
	entryLoadout
	entrySummary
)

// entry is one message of the context, before context edits.
type entry struct {
	id   string // step ID
	kind entryKind
	msg  ai.Message
}

// trackedCall is a tool call of an assistant message and what the Path
// recorded about it.
type trackedCall struct {
	// batchCall is shared with the States built since it was set, so it is
	// replaced (changeCall), never changed in place.
	batchCall     *agent.BatchCall
	setAt         int // projector.statesBuilt when batchCall was set
	reason        string
	token         string
	detail        json.RawMessage
	isTerminating bool
}

// Project folds a Path into State. It is a pure function.
func Project(path []Step, defaults Defaults) State {
	return projectPath(path, defaults).state()
}

type projector struct {
	head                  string
	entries               []entry // shared with States and rendered: appended to or replaced, never changed in place
	results               []agent.ToolResult
	loadout               *Loadout
	model                 string
	thinking              ai.Thinking
	sections              []Section
	tools                 []string
	contextEdits          map[string]ContextEditBody
	usage                 ai.Usage
	isSettled             bool
	outcome               *SettledBody // body of the last Settled step; read only while settled
	customs               []customRecord
	lastUserText          string
	lastAnswer            string
	summary               string
	compactionID          string
	usageAnchorID         string
	usageAnchorTokens     int
	sendIDs               map[string]bool
	calls                 map[string]*trackedCall // by call ID
	callOrder             []*trackedCall          // every call, in order: an ID reused by a later message keeps both
	batchAssistant        ai.Message              // last assistant message with tool calls
	batchAssistantID      string                  // empty: the last assistant message had no tool calls
	batchCallIDs          []string                // call IDs of batchAssistant, in order
	lastAssistant         *entry
	isAtIterationEnd      bool // the step applied last ended an iteration
	isLastBatchTerminated bool
	failure               string
	turn                  TurnStats
	isBetweenTurns        bool // the last turn stopped; the next input starts a new one
	rendered              renderedContext
	statesBuilt           int // a trackedCall.batchCall set before the last State may be shared with it
}

// renderedContext is the context as state last rendered it from entries,
// so that the rebuild after an append renders only the entries added since.
type renderedContext struct {
	entries  []entry      // the projector's entries it was rendered from
	messages []ai.Message // shared with States: only appended to
	lastRole ai.Role
}

func newProjector(defaults Defaults) *projector {
	return &projector{
		model:          defaults.Model,
		thinking:       defaults.Thinking,
		sections:       append([]Section(nil), defaults.Sections...),
		tools:          append([]string(nil), defaults.Tools...),
		contextEdits:   map[string]ContextEditBody{},
		sendIDs:        map[string]bool{},
		calls:          map[string]*trackedCall{},
		isBetweenTurns: true,
	}
}

func projectPath(path []Step, defaults Defaults) *projector {
	projector := newProjector(defaults)
	for _, step := range path {
		projector.apply(step)
	}
	return projector
}

// decodeStep reports false for a body that does not decode: projection is
// total and skips such a step.
func decodeStep[T StepBody](step Step) (T, bool) {
	body, err := DecodeBody[T](step.Body)
	return body, err == nil
}

func (p *projector) apply(step Step) {
	p.head = step.ID
	p.isAtIterationEnd = false
	switch step.Kind {
	case KindMessage:
		if body, ok := step.Message(); ok {
			p.applyMessage(step.ID, body)
		}
	case KindLoadout:
		if body, ok := decodeStep[LoadoutBody](step); ok {
			p.applyLoadout(step.ID, body)
		}
	case KindConfig:
		if body, ok := decodeStep[ConfigBody](step); ok {
			p.applyConfig(body)
		}
	case KindToolStarted:
		if body, ok := decodeStep[ToolStartedBody](step); ok {
			p.applyToolStarted(step.ID, body)
		}
	case KindSuspend:
		if body, ok := decodeStep[SuspendBody](step); ok {
			p.applySuspend(body)
		}
	case KindResume:
		if body, ok := decodeStep[ResumeBody](step); ok {
			p.applyResume(step.ID, body)
		}
	case KindCompaction:
		if body, ok := decodeStep[CompactionBody](step); ok {
			p.applyCompaction(step.ID, body)
		}
	case KindContextEdit:
		if body, ok := decodeStep[ContextEditBody](step); ok && body.Target != "" {
			p.contextEdits[body.Target] = body
			p.rendered = renderedContext{} // the edit may change any rendered message
		}
	case KindCustom:
		if body, ok := decodeStep[CustomBody](step); ok {
			p.applyCustom(body)
		}
	case KindCustomMessage:
		if body, ok := decodeStep[CustomBody](step); ok {
			p.applyCustom(body)
			p.entries = append(p.entries, entry{
				id:   step.ID,
				kind: entryCustom,
				msg:  ai.Message{Role: ai.RoleUser, Content: body.Content},
			})
		}
	case KindSettled:
		p.isSettled = true
		p.outcome = nil
		if body, ok := step.Settled(); ok {
			p.outcome = &body
		}
		p.failure = ""
		p.isBetweenTurns = true
	}
}

func (p *projector) applyCustom(body CustomBody) {
	p.customs = append(p.customs, customRecord{typ: body.Type, data: body.Data})
	p.addUsageOutsideLoop(body.Usage)
}

// addUsageOutsideLoop counts usage an extension recorded (Compaction,
// Custom): written between turns, it belongs to none.
func (p *projector) addUsageOutsideLoop(usage ai.Usage) {
	p.usage = p.usage.Add(usage)
	if !p.isBetweenTurns {
		p.turn.Usage = p.turn.Usage.Add(usage)
	}
}

func (p *projector) applyToolStarted(id string, body ToolStartedBody) {
	call := p.calls[body.CallID]
	if call == nil || call.batchCall.Status == agent.CallDone {
		return
	}
	batchCall := p.changeCall(call)
	batchCall.Status = agent.CallStarted
	batchCall.StartedID = id
	if len(body.Args) > 0 {
		batchCall.Args = body.Args
	}
}

// changeCall returns the BatchCall of call to change, copied first if a
// State may share it. States share the calls rather than copy them: State
// is rebuilt after every append, and copying every call on the Path each
// time made every append cost as much as the Path.
func (p *projector) changeCall(call *trackedCall) *agent.BatchCall {
	if call.setAt < p.statesBuilt {
		changed := *call.batchCall
		call.batchCall, call.setAt = &changed, p.statesBuilt
	}
	return call.batchCall
}

func (p *projector) applySuspend(body SuspendBody) {
	call := p.calls[body.CallID]
	if call == nil || call.batchCall.Status == agent.CallDone {
		return
	}
	batchCall := p.changeCall(call)
	batchCall.Status = agent.CallSuspended
	batchCall.Layer = body.Layer
	batchCall.Resumed = false
	batchCall.Payload = nil
	if len(body.Args) > 0 {
		batchCall.Args = body.Args
	}
	call.reason, call.token, call.detail = body.Reason, body.Token, body.Detail
	p.stopTurnIfSuspended()
}

func (p *projector) applyResume(id string, body ResumeBody) {
	call := p.calls[body.CallID]
	if call == nil || call.batchCall.Status != agent.CallSuspended {
		return
	}
	batchCall := p.changeCall(call)
	batchCall.Status = agent.CallResumed
	batchCall.Resumed = true
	batchCall.Payload = body.Payload
	p.isSettled = false
	p.startTurn(id)
}

// startTurn resets the turn statistics if the previous turn stopped; id is
// the step that starts the new one.
func (p *projector) startTurn(id string) {
	if p.isBetweenTurns {
		p.turn, p.isBetweenTurns = TurnStats{StartID: id}, false
	}
}

// stopTurnIfSuspended ends the turn when every call of the last batch is
// answered or suspended and at least one is suspended: the run stops there.
func (p *projector) stopTurnIfSuspended() {
	var isSuspended bool
	for _, callID := range p.batchCallIDs {
		switch p.calls[callID].batchCall.Status {
		case agent.CallDone:
		case agent.CallSuspended:
			isSuspended = true
		default:
			return
		}
	}
	if isSuspended {
		p.isBetweenTurns = true
	}
}

func (p *projector) applyMessage(id string, body MessageBody) {
	switch body.Msg.Role {
	case ai.RoleUser:
		p.applyUserMessage(id, body)
	case ai.RoleAssistant:
		p.applyAssistantMessage(id, body)
	case ai.RoleTool:
		p.applyToolResult(id, body)
	default:
		p.entries = append(p.entries, entry{id: id, msg: body.Msg})
	}
}

func (p *projector) applyUserMessage(id string, body MessageBody) {
	p.entries = append(p.entries, entry{id: id, msg: body.Msg})
	p.lastUserText = body.Msg.Text()
	if body.SendID != "" {
		p.sendIDs[body.SendID] = true
	}
	p.isSettled = false
	p.failure = ""
	p.startTurn(id)
}

func (p *projector) applyAssistantMessage(id string, body MessageBody) {
	msg := body.Msg
	assistant := entry{id: id, msg: msg}
	p.entries = append(p.entries, assistant)
	p.lastAssistant = &assistant
	p.lastAnswer = msg.Text()
	p.isSettled = false
	p.failure = ""
	if msg.StopReason == ai.StopError {
		p.failure = body.Error
	}
	p.turn.ModelCalls++
	if msg.Usage != nil {
		p.usage = p.usage.Add(*msg.Usage)
		p.turn.Usage = p.turn.Usage.Add(*msg.Usage)
		p.usageAnchorID, p.usageAnchorTokens = id, msg.Usage.ContextTokens()
	}
	toolCalls := msg.ToolCalls()
	p.batchAssistant, p.batchAssistantID, p.batchCallIDs = msg, id, nil
	for _, toolCall := range toolCalls {
		call := &trackedCall{batchCall: &agent.BatchCall{Call: toolCall}, setAt: p.statesBuilt}
		p.calls[toolCall.ID] = call
		p.callOrder = append(p.callOrder, call)
		p.batchCallIDs = append(p.batchCallIDs, toolCall.ID)
	}
	if len(toolCalls) == 0 {
		p.batchAssistantID = ""
		p.isAtIterationEnd = true
		p.isLastBatchTerminated = false
	}
}

func (p *projector) applyToolResult(id string, body MessageBody) {
	msg := body.Msg
	p.insertResult(id, msg)
	p.turn.ToolCalls++
	if body.ToolUsage != nil {
		p.usage = p.usage.Add(*body.ToolUsage)
		p.turn.Usage = p.turn.Usage.Add(*body.ToolUsage)
	}
	result := agent.ToolResult{
		StepID: id,
		CallID: msg.ToolCallID,
		Name:   msg.ToolName,
		Result: agent.Result{
			Content:   msg.Content,
			IsError:   msg.IsError,
			Detail:    body.Detail,
			Usage:     body.ToolUsage,
			Terminate: body.Terminate,
		},
	}
	call := p.calls[msg.ToolCallID]
	if call == nil {
		p.results = append(p.results, result)
		return
	}
	result.Args = effectiveArgs(*call.batchCall)
	p.results = append(p.results, result)
	batchCall := p.changeCall(call)
	batchCall.Status = agent.CallDone
	batchCall.Result = &result
	call.isTerminating = body.Terminate
	if p.batchAssistantID == "" {
		return
	}
	if p.isBatchComplete() {
		p.isAtIterationEnd = true
		p.isLastBatchTerminated = p.isBatchTerminating()
	}
	p.stopTurnIfSuspended()
}

// insertResult places a tool result right after its assistant message, in
// the order of the calls, so that results always directly follow their
// calls in the original order even if they were written out of order
// (suspension) or other messages were written in between.
func (p *projector) insertResult(id string, result ai.Message) {
	resultEntry := entry{id: id, msg: result}
	isOwnCall := func(toolCall ai.ToolCall) bool { return toolCall.ID == result.ToolCallID }
	assistantIndex := -1
	for i, e := range slices.Backward(p.entries) {
		if e.msg.Role == ai.RoleAssistant && slices.ContainsFunc(e.msg.ToolCalls(), isOwnCall) {
			assistantIndex = i
			break
		}
	}
	if assistantIndex < 0 {
		p.entries = append(p.entries, resultEntry)
		return
	}
	callOrder := map[string]int{}
	for position, toolCall := range p.entries[assistantIndex].msg.ToolCalls() {
		callOrder[toolCall.ID] = position
	}
	insertAt := assistantIndex + 1
	for insertAt < len(p.entries) &&
		p.entries[insertAt].msg.Role == ai.RoleTool &&
		callOrder[p.entries[insertAt].msg.ToolCallID] < callOrder[result.ToolCallID] {
		insertAt++
	}
	if insertAt == len(p.entries) {
		p.entries = append(p.entries, resultEntry)
		return
	}
	// Clipped so that Insert copies instead of shifting entries a State shares.
	p.entries = slices.Insert(slices.Clip(p.entries), insertAt, resultEntry)
}

func (p *projector) isBatchComplete() bool {
	for _, callID := range p.batchCallIDs {
		if p.calls[callID].batchCall.Status != agent.CallDone {
			return false
		}
	}
	return true
}

func (p *projector) isBatchTerminating() bool {
	for _, callID := range p.batchCallIDs {
		if !p.calls[callID].isTerminating {
			return false
		}
	}
	return true
}

func (p *projector) applyLoadout(id string, body LoadoutBody) {
	if body.Full || p.loadout == nil {
		loadout := Loadout{Sections: body.Sections, Tools: body.Tools, Disabled: body.DisabledTools}.clone()
		p.loadout = &loadout
		// The full loadout is the prefix of the context, even though it is
		// written just before the first model call.
		if text := renderSections(loadout.Sections); text != "" {
			p.entries = append([]entry{{id: id, kind: entryLoadout, msg: ai.SystemText(text)}}, p.entries...)
		}
		return
	}
	loadout := p.loadout.withDiff(body)
	p.loadout = &loadout
	if text := renderLoadoutDiff(body); text != "" {
		p.entries = append(p.entries, entry{id: id, kind: entryLoadout, msg: ai.SystemText(text)})
	}
}

// withDiff returns a copy of l with the difference body applied.
func (l Loadout) withDiff(body LoadoutBody) Loadout {
	loadout := l.clone()
	for _, section := range body.Sections {
		loadout.Sections = setSection(loadout.Sections, section)
	}
	for _, decl := range body.Tools {
		var isReplaced bool
		for i := range loadout.Tools {
			if loadout.Tools[i].Name == decl.Name {
				loadout.Tools[i], isReplaced = decl, true
			}
		}
		if !isReplaced {
			loadout.Tools = append(loadout.Tools, decl)
		}
		loadout.Disabled = deleteName(loadout.Disabled, decl.Name)
	}
	for _, name := range body.EnabledTools {
		loadout.Disabled = deleteName(loadout.Disabled, name)
	}
	for _, name := range body.DisabledTools {
		if !slices.Contains(loadout.Disabled, name) {
			loadout.Disabled = append(loadout.Disabled, name)
		}
	}
	for _, name := range body.RemovedTools {
		loadout.Tools = slices.DeleteFunc(loadout.Tools, func(decl ai.ToolDecl) bool { return decl.Name == name })
		loadout.Disabled = deleteName(loadout.Disabled, name)
	}
	return loadout
}

func deleteName(names []string, name string) []string {
	return slices.DeleteFunc(names, func(n string) bool { return n == name })
}

// setSection returns sections with section set; empty Text removes it.
func setSection(sections []Section, section Section) []Section {
	for i := range sections {
		if sections[i].Name == section.Name {
			if section.Text == "" {
				return append(sections[:i:i], sections[i+1:]...)
			}
			updated := append([]Section(nil), sections...)
			updated[i].Text = section.Text
			return updated
		}
	}
	if section.Text == "" {
		return sections
	}
	return append(sections, section)
}

func (p *projector) applyConfig(body ConfigBody) {
	if body.Model != "" {
		p.model = body.Model
	}
	if body.Thinking != "" {
		p.thinking = body.Thinking
		// SetModel did not always check the effort; adapters then read an
		// unknown one as the model default, so recovery keeps that meaning.
		if (ai.ChatRequest{Thinking: body.Thinking}).Validate() != nil {
			p.thinking = ai.ThinkingDefault
		}
	}
	if body.Section != nil {
		p.sections = setSection(p.sections, *body.Section)
	}
	for _, name := range body.Enable {
		if !slices.Contains(p.tools, name) {
			p.tools = append(p.tools, name)
		}
	}
	for _, name := range body.Disable {
		if i := slices.Index(p.tools, name); i >= 0 {
			p.tools = append(p.tools[:i:i], p.tools[i+1:]...)
		}
	}
}

func (p *projector) applyCompaction(id string, body CompactionBody) {
	p.addUsageOutsideLoop(body.Usage)
	var kept []entry
	if body.FirstKeptID != "" {
		var isKept bool
		for _, e := range p.entries {
			if e.kind == entryLoadout || e.kind == entrySummary {
				continue
			}
			isKept = isKept || e.id == body.FirstKeptID
			if isKept {
				kept = append(kept, e)
			}
		}
	}
	loadout := body.Loadout.clone()
	p.loadout = &loadout
	entries := make([]entry, 0, 2+len(kept))
	if text := renderSections(loadout.Sections); text != "" {
		entries = append(entries, entry{id: id, kind: entryLoadout, msg: ai.SystemText(text)})
	}
	entries = append(entries, entry{id: id, kind: entrySummary, msg: summaryMessage(body.Summary)})
	entries = append(entries, kept...)
	p.entries = entries
	p.summary, p.compactionID = body.Summary, id
	p.usageAnchorID, p.usageAnchorTokens = "", 0
}

func (p *projector) state() State {
	st := State{
		Head:                  p.head,
		Model:                 p.model,
		Thinking:              p.thinking,
		Sections:              append([]Section(nil), p.sections...),
		Tools:                 append([]string(nil), p.tools...),
		Usage:                 p.usage,
		Turn:                  p.turn,
		Settled:               p.isSettled,
		entries:               slices.Clip(p.entries),
		results:               slices.Clip(p.results), // append-only: the backing array can be shared
		contextEdits:          make(map[string]ContextEditBody, len(p.contextEdits)),
		customs:               append([]customRecord(nil), p.customs...),
		lastUserText:          p.lastUserText,
		lastAnswer:            p.lastAnswer,
		summary:               p.summary,
		compactionID:          p.compactionID,
		usageAnchorID:         p.usageAnchorID,
		usageAnchorTokens:     p.usageAnchorTokens,
		sendIDs:               make(map[string]bool, len(p.sendIDs)),
		isLastBatchTerminated: p.isLastBatchTerminated,
		failure:               p.failure,
	}
	if p.isSettled {
		st.outcome = p.outcome
	}
	st.toolCalls = make([]*agent.BatchCall, len(p.callOrder))
	for i, call := range p.callOrder {
		st.toolCalls[i] = call.batchCall
	}
	p.statesBuilt++
	maps.Copy(st.contextEdits, p.contextEdits)
	maps.Copy(st.sendIDs, p.sendIDs)
	if p.loadout != nil {
		loadout := p.loadout.clone()
		st.loadout = &loadout
	}
	p.renderContext()
	if len(p.rendered.messages) > 0 {
		st.Messages = slices.Clip(p.rendered.messages)
	}
	st.lastRole = p.rendered.lastRole
	if p.batchAssistantID != "" {
		st.Pending = p.pendingCalls()
		st.batch = p.unfinishedBatch()
	}
	if p.isAtIterationEnd {
		st.endedIteration = p.endedIteration()
	}
	return st
}

// renderContext brings p.rendered up to date with p.entries. State is
// rebuilt after every append, and rendering the whole context each time
// made every append cost as much as the context. Entries are never changed
// in place, so entries that still start at the same array as the rendered
// ones extend them; anything else (a compaction, an inserted result, the
// full loadout put in front) renders again.
func (p *projector) renderContext() {
	r := &p.rendered
	isExtended := len(r.entries) > 0 && len(p.entries) >= len(r.entries) && &p.entries[0] == &r.entries[0]
	if !isExtended {
		*r = renderedContext{messages: make([]ai.Message, 0, len(p.entries))}
	}
	for _, e := range p.entries[len(r.entries):] {
		if msg, isVisible := renderEntry(e, p.contextEdits); isVisible {
			r.messages = append(r.messages, msg)
		}
		if e.kind != entryLoadout {
			r.lastRole = e.msg.Role
		}
	}
	r.entries = p.entries
}

func (p *projector) pendingCalls() []PendingCall {
	var pending []PendingCall
	for _, callID := range p.batchCallIDs {
		call := p.calls[callID]
		switch call.batchCall.Status {
		case agent.CallSuspended, agent.CallResumed:
			pending = append(pending, PendingCall{
				CallID:  callID,
				Name:    call.batchCall.Call.Name,
				Args:    effectiveArgs(*call.batchCall),
				Layer:   call.batchCall.Layer,
				Reason:  call.reason,
				Token:   call.token,
				Detail:  call.detail,
				Resumed: call.batchCall.Resumed,
				Payload: call.batchCall.Payload,
			})
		}
	}
	return pending
}

// unfinishedBatch is nil once every call of the last batch has a result.
func (p *projector) unfinishedBatch() *agent.Batch {
	if p.isBatchComplete() {
		return nil
	}
	batch := &agent.Batch{Assistant: p.batchAssistant, AssistantID: p.batchAssistantID}
	for _, callID := range p.batchCallIDs {
		batch.Calls = append(batch.Calls, *p.calls[callID].batchCall)
	}
	return batch
}

func (p *projector) endedIteration() *agent.Iteration {
	iteration := &agent.Iteration{}
	switch {
	case p.batchAssistantID != "":
		iteration.Assistant, iteration.AssistantID = p.batchAssistant, p.batchAssistantID
		for _, callID := range p.batchCallIDs {
			if result := p.calls[callID].batchCall.Result; result != nil {
				iteration.Results = append(iteration.Results, *result)
			}
		}
	case p.lastAssistant != nil:
		iteration.Assistant, iteration.AssistantID = p.lastAssistant.msg, p.lastAssistant.id
	}
	return iteration
}

// effectiveArgs returns the arguments after gates, or the model's arguments
// if no gate changed them.
func effectiveArgs(call agent.BatchCall) json.RawMessage {
	if len(call.Args) > 0 {
		return call.Args
	}
	return call.Call.Args
}
