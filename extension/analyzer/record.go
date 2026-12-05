package analyzer

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/xlanstar/harness/ai"
	"github.com/xlanstar/harness/session"
)

// DefaultMax is the number of records a Recorder keeps when Max is zero.
const DefaultMax = 1000

// DefaultCacheTTL is the cache lifetime a Recorder assumes when CacheTTL is
// zero: the default of Anthropic's prompt cache, the shortest OpenAI keeps.
const DefaultCacheTTL = 5 * time.Minute

// Category is what a part of the context is.
type Category string

// Categories, in the order the page shows them.
const (
	CategoryTools      Category = "tools" // tool declarations
	CategorySystem     Category = "system"
	CategoryUser       Category = "user"
	CategoryAssistant  Category = "assistant"
	CategoryThinking   Category = "thinking"
	CategoryToolCall   Category = "tool_call"
	CategoryToolResult Category = "tool_result"
	CategoryImage      Category = "image"
)

// Status summarizes how a request relates to the previous request of its
// scope and label.
type Status string

// Statuses.
const (
	StatusFirst        Status = "first"         // no previous request
	StatusAppend       Status = "append"        // same tools, previous messages kept: the prompt cache can be used
	StatusToolsChanged Status = "tools_changed" // tool declarations changed: the cached prefix is lost
	// StatusRewritten: earlier messages changed or dropped (compaction,
	// ContextEdit, a transient change).
	StatusRewritten Status = "rewritten"
)

// Record is one model call. Messages, Tools, Sections and Response are
// hashes; look them up with Recorder.Message, Recorder.Tool and
// Recorder.Section.
type Record struct {
	Seq           int64         `json:"seq"`
	Scope         string        `json:"scope,omitempty"` // Analyzer.Scope; empty without one, as in older logs
	Label         string        `json:"label"`
	Step          string        `json:"step,omitempty"`     // the step the call follows
	ModelRef      string        `json:"modelRef,omitempty"` // the session's model ref; empty for auxiliary calls
	Model         string        `json:"model,omitempty"`    // requested model ID
	Provider      string        `json:"provider,omitempty"` // provider that answered
	AnsweredBy    string        `json:"answeredBy,omitempty"`
	ContextWindow int           `json:"contextWindow,omitempty"`
	Thinking      ai.Thinking   `json:"thinking,omitempty"`
	MaxTokens     int           `json:"maxTokens,omitempty"`
	ToolChoice    ai.ToolChoice `json:"toolChoice,omitzero"`
	CacheKey      string        `json:"cacheKey,omitempty"` // ai.ChatRequest.CacheKey: partitions OpenAI's prompt cache
	Messages      []string      `json:"messages,omitempty"`
	Tools         []string      `json:"tools,omitempty"`
	Sections      []string      `json:"sections,omitempty"` // the session's instructions, in order
	Response      string        `json:"response,omitempty"`
	StopReason    ai.StopReason `json:"stopReason,omitempty"`
	Usage         *ai.Usage     `json:"usage,omitempty"`
	Error         string        `json:"error,omitempty"`
	Aborted       bool          `json:"aborted,omitempty"` // the caller stopped reading before the end
	Start         time.Time     `json:"start"`
	FirstChunkMS  int64         `json:"firstChunkMs,omitempty"`
	DurationMS    int64         `json:"durationMs"`
	Analysis      Analysis      `json:"analysis"`
}

// Analysis is what the Recorder derived from a call. Token counts other
// than the reported ones are estimates (ai.EstimateTokens).
type Analysis struct {
	MessageCount    int              `json:"messageCount"`
	ToolCount       int              `json:"toolCount"`
	EstimatedTokens int              `json:"estimated"`             // estimated input tokens
	Composition     map[Category]int `json:"composition,omitempty"` // estimated input tokens by category
	// InputTokens is the reported input: uncached, cache read and cache write
	// tokens. Zero when the provider did not report usage.
	InputTokens   int     `json:"input,omitempty"`
	CacheHitRate  float64 `json:"cacheHitRate,omitempty"`  // cache read / InputTokens
	ContextTokens int     `json:"contextTokens,omitempty"` // reported input + output, or the estimate
	WindowUsage   float64 `json:"windowUsage,omitempty"`   // ContextTokens / context window
	Prefix        Prefix  `json:"prefix"`
	// Sections are the session's instruction sections, in the order of
	// Record.Sections; only calls recorded by an Analyzer have them.
	Sections        []SectionStat `json:"sections,omitempty"`
	SectionsRemoved []string      `json:"sectionsRemoved,omitempty"` // since the previous request
	// Cache looks for the cached prefix among all kept calls, not only the
	// previous one of the scope and label: providers cache by content
	// prefix, across conversations. Zero in older logs.
	Cache CachePrediction `json:"cache,omitzero"`
}

// CachePrediction is the longest prefix a request shares with a kept call
// whose prefix the provider may still have cached: one with the same
// requested model and CacheKey, which ended within Recorder.CacheTTL before
// the request started. Tool declarations come first in the cache, so they
// must be identical; then leading messages count while they are identical.
// A failed call is not a source: it may not have reached the provider.
type CachePrediction struct {
	Source       int64        `json:"source,omitempty"`       // seq of that call; zero when there is none
	CrossScope   bool         `json:"crossScope,omitempty"`   // Source is of another scope
	PrefixTokens int          `json:"prefixTokens,omitempty"` // estimated size of the shared prefix
	Verdict      CacheVerdict `json:"verdict"`
}

// CacheVerdict compares the predicted prefix with the cache read the
// provider reported.
type CacheVerdict string

// Cache verdicts.
const (
	CacheVerdictHit CacheVerdict = "hit" // a prefix was available and the provider read from the cache
	// CacheVerdictMissed: a prefix was available, yet the provider read nothing
	// from the cache. The prefix may have expired sooner than CacheTTL, be
	// under the provider's minimum or lack a cache breakpoint, or the
	// request reached another cache server.
	CacheVerdictMissed   CacheVerdict = "missed"
	CacheVerdictNoPrefix CacheVerdict = "no_prefix" // no prefix was available and the provider read none
	// CacheVerdictUnpredicted: the provider read from the cache though no
	// kept call shares a prefix. It may come from an evicted call, a call
	// this Recorder did not see, or one cached for longer than CacheTTL.
	CacheVerdictUnpredicted CacheVerdict = "unpredicted"
	CacheVerdictUnknown     CacheVerdict = "unknown" // the provider reported no usage
)

// SectionLocation is where the text of a section is in the request.
type SectionLocation string

// Section locations.
const (
	// SectionLocationInPrefix: in the first system message, the full
	// Loadout.
	SectionLocationInPrefix SectionLocation = "prefix"
	// SectionLocationAppended: in a later system message. The section was
	// added or changed after the prefix was written; the prefix keeps the
	// earlier text, so the prompt cache still holds.
	SectionLocationAppended SectionLocation = "appended"
	// SectionLocationMissing: in no system message, as when middleware
	// rewrote it.
	SectionLocationMissing SectionLocation = "missing"
)

// SectionChange is how a section changed since the previous request of
// the scope and label.
type SectionChange string

// Section changes. An unchanged section, or one of a first request, has
// none.
const (
	SectionChangeAdded    SectionChange = "added"
	SectionChangeModified SectionChange = "changed"
)

// SectionStat describes a section of a request.
type SectionStat struct {
	Name     string          `json:"name"`
	Tokens   int             `json:"tokens"` // estimated, of its current text
	Location SectionLocation `json:"location"`
	Message  int             `json:"message"` // index of the message holding its text; -1 when missing
	Change   SectionChange   `json:"change,omitempty"`
}

// Prefix compares a request with the previous request of its scope and
// label.
type Prefix struct {
	Status   Status `json:"status"`
	Previous int64  `json:"previous,omitempty"` // seq of the previous request
	Kept     int    `json:"kept"`               // leading messages unchanged
	Dropped  int    `json:"dropped"`            // previous messages after Kept
	Added    int    `json:"added"`              // messages after Kept
	// KeptTokens is the estimated size of the unchanged prefix (tool
	// declarations included when they did not change).
	KeptTokens    int      `json:"keptTokens"`
	ToolsAdded    []string `json:"toolsAdded,omitempty"`
	ToolsRemoved  []string `json:"toolsRemoved,omitempty"`
	ToolsModified []string `json:"toolsModified,omitempty"`
	ToolsMoved    bool     `json:"toolsMoved,omitempty"` // same declarations in another order
	// GapMS is the time from the end of the previous request to the start
	// of this one: provider caches expire after minutes. Zero for the
	// first request, or when the two overlapped.
	GapMS int64 `json:"gapMs,omitempty"`
}

// Message is a recorded message. Image data and signatures are not kept,
// only their size.
type Message struct {
	Hash       string  `json:"hash"`
	Role       ai.Role `json:"role"`
	ToolCallID string  `json:"toolCallId,omitempty"`
	ToolName   string  `json:"toolName,omitempty"`
	IsError    bool    `json:"isError,omitempty"`
	Tokens     int     `json:"tokens"` // estimated
	Parts      []Part  `json:"parts"`
}

// Part is a recorded content part.
type Part struct {
	Type           ai.PartType  `json:"type"`
	Category       Category     `json:"category"`
	Tokens         int          `json:"tokens"` // estimated
	Text           string       `json:"text,omitempty"`
	Redacted       bool         `json:"redacted,omitempty"`
	SignatureBytes int          `json:"signatureBytes,omitempty"`
	MediaType      string       `json:"mediaType,omitempty"`
	URL            string       `json:"url,omitempty"`
	Bytes          int          `json:"bytes,omitempty"` // image data, or redacted thinking
	ToolCall       *ai.ToolCall `json:"toolCall,omitempty"`
}

// Tool is a recorded tool declaration.
type Tool struct {
	Hash        string          `json:"hash"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Tokens      int             `json:"tokens"` // estimated
}

// Section is a recorded instruction section.
type Section struct {
	Hash   string `json:"hash"`
	Name   string `json:"name"`
	Text   string `json:"text"`
	Tokens int    `json:"tokens"` // estimated
}

// isMissing reports a placeholder for a value missing from a loaded log.
func (m Message) isMissing() bool { return m.Role == "" }
func (t Tool) isMissing() bool    { return t.Name == "" }
func (s Section) isMissing() bool { return s.Name == "" }

// Recorder keeps the latest model calls. Messages, tool declarations and
// sections are stored once however many requests repeat them. Set the
// fields before the first call. A Recorder is safe for concurrent use and
// may serve several sessions; give each its own Analyzer.Scope, or their
// calls are compared with each other's.
type Recorder struct {
	Max int // records kept; default DefaultMax
	// CacheTTL is how long a provider is assumed to keep a prefix after the
	// call that sent it ended; default DefaultCacheTTL. It is an estimate:
	// providers keep prefixes for minutes, longer when idle or asked to.
	CacheTTL time.Duration
	// Log, when set, receives every record as JSON Lines, written while the
	// call ends: use a file, not something that can block. Messages, tools
	// and sections are written once, before the first record that uses
	// them. Reload the log with Load before appending to it; OpenLog does
	// both for a file.
	Log io.Writer
	// AllowedHosts are host names, besides loopback ones, that Handler
	// serves, for an app that puts it behind its own authentication on
	// another host. They match the request's Host without its port, ignoring
	// case. Handler reads them when it is called.
	AllowedHosts []string

	mu       sync.Mutex
	records  []Record // ascending Seq
	seq      int64
	messages pool[Message]
	tools    pool[Tool]
	sections pool[Section]
	last     map[callGroup]lastRequest
	logged   map[string]bool // hashes already in Log
	logErr   error
	// needsNewline is set when the loaded log does not end in a newline, as
	// after a crash: the next write starts with one, so its first line is
	// not joined to the torn one.
	needsNewline bool
}

// poolValue is a value a pool stores; isMissing reports a placeholder for
// a value missing from a loaded log.
type poolValue interface{ isMissing() bool }

// pool stores values by hash, counting the kept records that use them.
type pool[T poolValue] map[string]*entry[T]

type entry[T any] struct {
	hash string // the key: records keep it rather than a copy each
	v    T
	refs int
}

// ref references h, storing view(h) if it is new or only a placeholder. It
// returns the stored hash, for the record to keep, and the stored value,
// valid until h is stored again.
func (p pool[T]) ref(h []byte, view func(h string) T) (string, *T) {
	e, ok := p[string(h)]
	if !ok {
		e = &entry[T]{hash: string(h)}
		e.v = view(e.hash)
		p[e.hash] = e
	} else if e.v.isMissing() {
		e.v = view(e.hash)
	}
	e.refs++
	return e.hash, &e.v
}

func (p pool[T]) unref(h string) {
	if e, ok := p[h]; ok {
		if e.refs--; e.refs <= 0 {
			delete(p, h)
		}
	}
}

// get returns the value of h unless it is unknown or a placeholder.
func (p pool[T]) get(h string) (T, bool) {
	e, ok := p[h]
	if !ok || e.v.isMissing() {
		var zero T
		return zero, false
	}
	return e.v, true
}

// callGroup identifies the calls a call is compared with.
type callGroup struct{ scope, label string }

type lastRequest struct {
	seq      int64
	end      time.Time
	messages []string
	tools    []string
	sections []string
}

// logLine is one line of the log: exactly one field is set.
type logLine struct {
	Message *Message `json:"message,omitempty"`
	Tool    *Tool    `json:"tool,omitempty"`
	Section *Section `json:"section,omitempty"`
	Record  *Record  `json:"record,omitempty"`
}

func (r *Recorder) init() {
	if r.messages == nil {
		r.messages = pool[Message]{}
		r.tools = pool[Tool]{}
		r.sections = pool[Section]{}
		r.last = map[callGroup]lastRequest{}
		r.logged = map[string]bool{}
	}
}

// Records returns the kept records, oldest first. They share their slices
// with the Recorder: do not modify them.
func (r *Recorder) Records() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

// Record returns the record with seq.
func (r *Recorder) Record(seq int64) (Record, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i, ok := r.find(seq)
	if !ok {
		return Record{}, false
	}
	return r.records[i], true
}

func (r *Recorder) find(seq int64) (int, bool) {
	return slices.BinarySearchFunc(r.records, seq, func(rec Record, target int64) int {
		return cmp.Compare(rec.Seq, target)
	})
}

// Message returns a message by hash while a kept record uses it.
func (r *Recorder) Message(hash string) (Message, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.messages.get(hash)
}

// Tool returns a tool declaration by hash while a kept record uses it.
func (r *Recorder) Tool(hash string) (Tool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tools.get(hash)
}

// Section returns a section by hash while a kept record uses it.
func (r *Recorder) Section(hash string) (Section, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sections.get(hash)
}

// Err returns the first error writing Log.
func (r *Recorder) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.logErr
}

// add stores a finished call and derives its analysis. sections are the
// session's instructions, or nil for auxiliary calls and calls outside the
// session.
func (r *Recorder) add(rec Record, req *ai.ChatRequest, sections []session.Section, resp *ai.Message) {
	msgs, decls := req.Messages, req.Tools
	hs := newHasher()
	msgHashes := make([]hashKey, len(msgs))
	for i := range msgs {
		msgHashes[i] = hs.message(&msgs[i])
	}
	toolHashes := make([]hashKey, len(decls))
	for i := range decls {
		toolHashes[i] = hashOf(hs, &decls[i])
	}
	sectionHashes := make([]hashKey, len(sections))
	var stats []SectionStat
	var systems []systemText
	if len(sections) > 0 {
		stats = make([]SectionStat, len(sections))
		systems = systemTexts(msgs)
	}
	for i, sec := range sections {
		sectionHashes[i] = hashOf(hs, &sections[i])
		stats[i] = SectionStat{Name: sec.Name, Tokens: textTokens(sec.Text)}
		stats[i].Message, stats[i].Location = locateSection(systems, sec.Text)
	}
	var respHash hashKey
	if resp != nil {
		respHash = hs.message(resp)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	r.seq++
	rec.Seq = r.seq
	// A request may repeat a value: log each once.
	var out []logLine
	isLogging := r.Log != nil && r.logErr == nil
	logNew := func(h string, l logLine) {
		if isLogging && !r.logged[h] {
			r.logged[h] = true
			out = append(out, l)
		}
	}
	rec.Messages = make([]string, len(msgs))
	for i, key := range msgHashes {
		h, m := r.messages.ref(key[:], func(h string) Message { return viewMessage(h, msgs[i]) })
		rec.Messages[i] = h
		logNew(h, logLine{Message: m})
	}
	if resp != nil {
		h, m := r.messages.ref(respHash[:], func(h string) Message { return viewMessage(h, *resp) })
		rec.Response = h
		logNew(h, logLine{Message: m})
	}
	rec.Tools = make([]string, len(decls))
	for i, key := range toolHashes {
		h, t := r.tools.ref(key[:], func(h string) Tool { return viewTool(h, decls[i]) })
		rec.Tools[i] = h
		logNew(h, logLine{Tool: t})
	}
	if len(sections) > 0 {
		rec.Sections = make([]string, len(sections))
	}
	for i, key := range sectionHashes {
		h, s := r.sections.ref(key[:], func(h string) Section { return viewSection(h, sections[i]) })
		rec.Sections[i] = h
		logNew(h, logLine{Section: s})
	}
	rec.Analysis = r.analyze(rec, stats)
	r.writeLog(append(out, logLine{Record: &rec}))
	r.keep(rec)
}

// keep stores rec, the latest request of its group.
func (r *Recorder) keep(rec Record) {
	r.last[groupOf(rec)] = lastRequest{
		seq:      rec.Seq,
		end:      rec.end(),
		messages: rec.Messages,
		tools:    rec.Tools,
		sections: rec.Sections,
	}
	r.records = append(r.records, rec)
	r.evict()
}

func groupOf(rec Record) callGroup { return callGroup{scope: rec.Scope, label: rec.Label} }

func (rec *Record) end() time.Time {
	return rec.Start.Add(time.Duration(rec.DurationMS) * time.Millisecond)
}

func (r *Recorder) evict() {
	limit := r.Max
	if limit <= 0 {
		limit = DefaultMax
	}
	for len(r.records) > limit {
		old := r.records[0]
		r.records[0] = Record{}
		r.records = r.records[1:]
		r.unref(old)
	}
}

func (r *Recorder) unref(rec Record) {
	for _, h := range rec.Messages {
		r.messages.unref(h)
	}
	if rec.Response != "" {
		r.messages.unref(rec.Response)
	}
	for _, h := range rec.Tools {
		r.tools.unref(h)
	}
	for _, h := range rec.Sections {
		r.sections.unref(h)
	}
}

func (r *Recorder) writeLog(lines []logLine) {
	if r.Log == nil || r.logErr != nil {
		return
	}
	var buf bytes.Buffer
	if r.needsNewline {
		buf.WriteByte('\n')
	}
	enc := json.NewEncoder(&buf)
	for _, l := range lines {
		_ = enc.Encode(l) // views always encode
	}
	if _, err := r.Log.Write(buf.Bytes()); err != nil {
		r.logErr = fmt.Errorf("analyzer: write log: %w", err)
		return
	}
	r.needsNewline = false
}

// Load adds the records of a log written by a Recorder, so the page shows
// them and the next call of a scope and label is compared with the last
// loaded one.
// Load before the first call. Lines cut off by a crash are ignored.
// Messages, tools and sections read are taken as already in Log, so load
// the log that Log appends to.
func (r *Recorder) Load(rd io.Reader) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.init()
	read := loadedValues{messages: map[string]Message{}, tools: map[string]Tool{}, sections: map[string]Section{}}
	br := bufio.NewReader(rd)
	for lineNo := 1; ; lineNo++ {
		line, readErr := br.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("analyzer: load: %w", readErr)
		}
		isLast := readErr != nil
		if err := r.loadLine(line, isLast, read); err != nil {
			return fmt.Errorf("analyzer: load line %d: %w", lineNo, err)
		}
		if isLast {
			r.needsNewline = len(line) > 0
			return nil
		}
	}
}

// OpenLog loads the log at path, written by earlier runs, and makes it r's
// Log, so new calls are appended to it; the file is created (mode 0600) if
// it does not exist. Call it before the first call, as Load. closeLog
// closes the file and also returns Err, the first error writing it, which
// the calls could not return.
func (r *Recorder) OpenLog(path string) (closeLog func() error, err error) {
	// One descriptor reads and appends: O_APPEND writes at the end however
	// far Load read.
	f, err := os.OpenFile( //nolint:gosec // G304: the caller chooses the path
		path,
		os.O_RDWR|os.O_CREATE|os.O_APPEND,
		0o600,
	)
	if err != nil {
		return nil, fmt.Errorf("analyzer: %w", err)
	}
	if err := r.Load(f); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	r.Log = f
	closeLog = func() error {
		return errors.Join(r.Err(), f.Close())
	}
	return closeLog, nil
}

// loadLine adds a line of the log. It fails only on a malformed line, not
// on one cut off by a crash.
func (r *Recorder) loadLine(line []byte, isLast bool, read loadedValues) error {
	if len(bytes.TrimSpace(line)) == 0 {
		return nil
	}
	var l logLine
	if err := json.Unmarshal(line, &l); err != nil {
		// Cut off by a crash: the last line, or one a later run ended with
		// the newline of needsNewline.
		if isLast || isTorn(line, err) {
			return nil
		}
		return err
	}
	switch {
	case l.Message != nil:
		read.messages[l.Message.Hash] = *l.Message
		r.logged[l.Message.Hash] = true
	case l.Tool != nil:
		read.tools[l.Tool.Hash] = *l.Tool
		r.logged[l.Tool.Hash] = true
	case l.Section != nil:
		read.sections[l.Section.Hash] = *l.Section
		r.logged[l.Section.Hash] = true
	case l.Record != nil:
		r.load(*l.Record, read)
	}
	return nil
}

// isTorn reports whether err is the JSON of line ending too early, as a
// write cut off by a crash does, rather than being malformed.
func isTorn(line []byte, err error) bool {
	var syntaxErr *json.SyntaxError
	return errors.As(err, &syntaxErr) && syntaxErr.Offset >= int64(len(bytes.TrimRight(line, " \t\r\n")))
}

// loadedValues holds the values read from a log, by hash.
type loadedValues struct {
	messages map[string]Message
	tools    map[string]Tool
	sections map[string]Section
}

// lookup returns the value of h read from the log, or a placeholder so the
// references stay balanced when the record is evicted.
func lookup[T any](m map[string]T, placeholder func(h string) T) func(h string) T {
	return func(h string) T {
		if v, ok := m[h]; ok {
			return v
		}
		return placeholder(h)
	}
}

// refLoaded references the hashes of a loaded record, keeping the stored
// hashes instead of the decoded ones.
func refLoaded[T poolValue](p pool[T], hashes []string, view func(h string) T) {
	for i, h := range hashes {
		hashes[i], _ = p.ref([]byte(h), view)
	}
}

func (r *Recorder) load(rec Record, read loadedValues) {
	if rec.Seq <= r.seq { // records are kept in ascending order
		rec.Seq = r.seq + 1
	}
	r.seq = rec.Seq
	loadedMessage := lookup(read.messages, func(h string) Message { return Message{Hash: h} })
	refLoaded(r.messages, rec.Messages, loadedMessage)
	if rec.Response != "" {
		rec.Response, _ = r.messages.ref([]byte(rec.Response), loadedMessage)
	}
	refLoaded(r.tools, rec.Tools, lookup(read.tools, func(h string) Tool { return Tool{Hash: h} }))
	refLoaded(r.sections, rec.Sections, lookup(read.sections, func(h string) Section { return Section{Hash: h} }))
	r.keep(rec)
}

// analyze derives the analysis of rec, whose values are stored. sections
// are the stats of its sections, without their changes.
func (r *Recorder) analyze(rec Record, sections []SectionStat) Analysis {
	a := Analysis{
		MessageCount: len(rec.Messages),
		ToolCount:    len(rec.Tools),
		Composition:  map[Category]int{},
		Sections:     sections,
	}
	msgTokens := make([]int, len(rec.Messages))
	for i, h := range rec.Messages {
		m := r.messages[h].v
		msgTokens[i] = m.Tokens
		a.EstimatedTokens += m.Tokens
		var parts int
		for _, p := range m.Parts {
			a.Composition[p.Category] += p.Tokens
			parts += p.Tokens
		}
		a.Composition[roleCategory(m.Role)] += m.Tokens - parts // per-message overhead
	}
	var toolTokens int
	for _, h := range rec.Tools {
		toolTokens += r.tools[h].v.Tokens
	}
	a.EstimatedTokens += toolTokens
	if toolTokens > 0 {
		a.Composition[CategoryTools] = toolTokens
	}
	maps.DeleteFunc(a.Composition, func(_ Category, n int) bool { return n == 0 })

	a.setUsage(rec.Usage, rec.ContextWindow)
	a.Cache = r.predictCache(&rec, msgTokens, toolTokens)
	a.Cache.Verdict = CacheVerdictUnknown
	if a.InputTokens > 0 {
		a.Cache.Verdict = a.Cache.verdict(rec.Usage.CacheRead)
	}

	prev, ok := r.last[groupOf(rec)]
	if !ok {
		a.Prefix = Prefix{Status: StatusFirst, Added: len(rec.Messages)}
		return a
	}
	a.SectionsRemoved = r.diffSections(prev.sections, rec.Sections, a.Sections)
	a.Prefix = r.comparePrefix(prev, rec, msgTokens, toolTokens)
	return a
}

// setUsage derives the usage figures from the reported usage, falling back
// to the estimate when the provider reported none.
func (a *Analysis) setUsage(u *ai.Usage, contextWindow int) {
	a.ContextTokens = a.EstimatedTokens
	if u != nil {
		a.InputTokens = u.Input + u.CacheRead + u.CacheWrite
		if a.InputTokens > 0 {
			a.CacheHitRate = float64(u.CacheRead) / float64(a.InputTokens)
			a.ContextTokens = u.ContextTokens()
		}
	}
	if contextWindow > 0 {
		a.WindowUsage = float64(a.ContextTokens) / float64(contextWindow)
	}
}

// predictCache finds the kept record sharing the longest prefix with rec,
// without a verdict. msgTokens and toolTokens are as in comparePrefix.
// Each call scans the kept records once, at most Max.
func (r *Recorder) predictCache(rec *Record, msgTokens []int, toolTokens int) CachePrediction {
	ttl := r.CacheTTL
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	var p CachePrediction
	var kept int
	// Newest first: of equal prefixes, the latest is the likeliest cached.
	for i := len(r.records) - 1; i >= 0; i-- {
		src := &r.records[i]
		// Kept records of a conversation share its leading messages: skip
		// those too short to share more than the source found.
		if p.Source != 0 && min(len(src.Messages), len(rec.Messages)) <= kept {
			continue
		}
		if !maySupplyCache(src, rec, ttl) || !slices.Equal(src.Tools, rec.Tools) {
			continue
		}
		n := commonPrefixLen(src.Messages, rec.Messages)
		hasPrefix := n > 0 || len(rec.Tools) > 0
		isLonger := p.Source == 0 || n > kept
		if hasPrefix && isLonger {
			p.Source, p.CrossScope, kept = src.Seq, src.Scope != rec.Scope, n
		}
	}
	if p.Source == 0 {
		return p
	}
	p.PrefixTokens = toolTokens
	for _, n := range msgTokens[:kept] {
		p.PrefixTokens += n
	}
	return p
}

// maySupplyCache reports whether src may have left in the provider's cache
// a prefix rec can read. Calls that overlap rec are not counted: whether
// they see each other's prefix depends on the provider's timing.
func maySupplyCache(src, rec *Record, ttl time.Duration) bool {
	gap := rec.Start.Sub(src.end())
	isSamePartition := src.Model == rec.Model && src.CacheKey == rec.CacheKey
	return gap >= 0 && gap <= ttl && isSamePartition && src.Error == ""
}

// verdict compares p with the reported cache read.
func (p CachePrediction) verdict(cacheRead int) CacheVerdict {
	hasPrefix := p.Source != 0
	switch {
	case cacheRead > 0 && hasPrefix:
		return CacheVerdictHit
	case cacheRead > 0:
		return CacheVerdictUnpredicted
	case hasPrefix:
		return CacheVerdictMissed
	default:
		return CacheVerdictNoPrefix
	}
}

// comparePrefix compares rec with prev, the previous request of its group.
// msgTokens are the estimated tokens of rec's messages, toolTokens of its
// tool declarations.
func (r *Recorder) comparePrefix(prev lastRequest, rec Record, msgTokens []int, toolTokens int) Prefix {
	p := Prefix{
		Previous: prev.seq,
		Kept:     commonPrefixLen(prev.messages, rec.Messages),
		GapMS:    max(0, rec.Start.Sub(prev.end).Milliseconds()),
	}
	p.Dropped = len(prev.messages) - p.Kept
	p.Added = len(rec.Messages) - p.Kept
	hasToolsChanged := !slices.Equal(prev.tools, rec.Tools)
	if hasToolsChanged {
		p.ToolsAdded, p.ToolsRemoved, p.ToolsModified, p.ToolsMoved = r.diffTools(prev.tools, rec.Tools)
	} else {
		p.KeptTokens = toolTokens
		for _, n := range msgTokens[:p.Kept] {
			p.KeptTokens += n
		}
	}
	switch {
	case hasToolsChanged:
		p.Status = StatusToolsChanged
	case p.Dropped > 0:
		p.Status = StatusRewritten
	default:
		p.Status = StatusAppend
	}
	return p
}

func commonPrefixLen(a, b []string) int {
	var n int
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// diffTools compares tool declarations by name. Declarations missing from
// a loaded log are skipped.
func (r *Recorder) diffTools(prev, cur []string) (added, removed, modified []string, moved bool) {
	toolName := func(t Tool) string { return t.Name }
	prevByName, prevOrder := byName(r.tools, prev, toolName)
	curByName, curOrder := byName(r.tools, cur, toolName)
	for _, name := range curOrder {
		h, ok := prevByName[name]
		switch {
		case !ok:
			added = append(added, name)
		case h != curByName[name]:
			modified = append(modified, name)
		}
	}
	for _, name := range prevOrder {
		if _, ok := curByName[name]; !ok {
			removed = append(removed, name)
		}
	}
	isSameSet := len(added) == 0 && len(removed) == 0 && len(modified) == 0
	if isSameSet {
		moved = !slices.Equal(prevOrder, curOrder)
	}
	return added, removed, modified, moved
}

// diffSections sets the changes of cur's stats and returns the names of the
// sections of prev that cur no longer has. Sections missing from a loaded
// log are skipped.
func (r *Recorder) diffSections(prev, cur []string, stats []SectionStat) (removed []string) {
	prevByName, prevOrder := byName(r.sections, prev, func(s Section) string { return s.Name })
	inCur := map[string]bool{}
	for i, h := range cur {
		name := stats[i].Name
		inCur[name] = true
		switch prevHash, ok := prevByName[name]; {
		case !ok:
			stats[i].Change = SectionChangeAdded
		case prevHash != h:
			stats[i].Change = SectionChangeModified
		}
	}
	for _, name := range prevOrder {
		if !inCur[name] {
			removed = append(removed, name)
		}
	}
	return removed
}

// byName maps the names of the values of hashes to their hashes, and lists
// the names in order. Values missing from a loaded log are skipped.
func byName[T poolValue](p pool[T], hashes []string, name func(T) string) (map[string]string, []string) {
	m := map[string]string{}
	var order []string
	for _, h := range hashes {
		if v, ok := p.get(h); ok {
			m[name(v)] = h
			order = append(order, name(v))
		}
	}
	return m, order
}

// systemText is the text of a system message of a request.
type systemText struct {
	index int // of the message in the request
	text  string
}

// systemTexts returns the texts of the system messages of msgs, in order,
// joined once for all the sections located in them.
func systemTexts(msgs []ai.Message) []systemText {
	var texts []systemText
	for i, m := range msgs {
		if m.Role == ai.RoleSystem {
			texts = append(texts, systemText{index: i, text: m.Text()})
		}
	}
	return texts
}

// locateSection finds the system message holding text: the first message
// when it is the prefix, else the latest one, which a change appended.
func locateSection(systems []systemText, text string) (int, SectionLocation) {
	opensWithSystem := len(systems) > 0 && systems[0].index == 0
	if opensWithSystem && strings.Contains(systems[0].text, text) {
		return 0, SectionLocationInPrefix
	}
	for _, s := range slices.Backward(systems) {
		if s.index > 0 && strings.Contains(s.text, text) {
			return s.index, SectionLocationAppended
		}
	}
	return -1, SectionLocationMissing
}

// hasher identifies values by their JSON encoding, as json.Marshal writes
// it. It encodes straight into the hash: every request repeats the whole
// conversation, which json.Marshal would copy out on every call.
type hasher struct {
	sum     hash.Hash
	enc     *json.Encoder
	last    [1]byte // the last byte written, held back
	hasLast bool
	digest  [sha256.Size]byte // Sum appends here: a local array would escape through hash.Hash
	msg     ai.Message        // message hashes its copy here, so the copy is not allocated each time
}

func newHasher() *hasher {
	h := &hasher{sum: sha256.New()}
	h.enc = json.NewEncoder(h)
	return h
}

// Write hashes what the encoder writes but its last byte, the newline
// json.Encoder ends a value with: the hashes stay those of json.Marshal,
// which logs written before hold.
func (h *hasher) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if h.hasLast {
		h.sum.Write(h.last[:])
	}
	h.sum.Write(p[:len(p)-1])
	h.last[0], h.hasLast = p[len(p)-1], true
	return len(p), nil
}

// message identifies what is sent of m: not the usage or who answered.
func (h *hasher) message(m *ai.Message) hashKey {
	h.msg = *m
	h.msg.Provider, h.msg.Model, h.msg.StopReason, h.msg.Usage = "", "", "", nil
	return hashOf(h, &h.msg)
}

// hashKey is a hash, the hex digits of the first 8 bytes of a SHA-256,
// before the pool that stores its value makes it a string.
type hashKey [16]byte

// hashOf identifies *v by its JSON encoding.
func hashOf[T any](h *hasher, v *T) hashKey {
	h.sum.Reset()
	h.hasLast = false
	if err := h.enc.Encode(v); err != nil { // invalid raw JSON, as in tool arguments
		h.digest = sha256.Sum256(fmt.Appendf(nil, "%#v", *v))
	} else {
		h.sum.Sum(h.digest[:0])
	}
	var key hashKey
	hex.Encode(key[:], h.digest[:8])
	return key
}

func viewMessage(h string, m ai.Message) Message {
	v := Message{
		Hash: h, Role: m.Role, ToolCallID: m.ToolCallID, ToolName: m.ToolName, IsError: m.IsError,
		Tokens: ai.EstimateMessageTokens(m),
		Parts:  make([]Part, len(m.Content)),
	}
	overhead := ai.EstimateMessageTokens(ai.Message{})
	for i, p := range m.Content {
		vp := Part{
			Type:           p.Type,
			Category:       partCategory(m.Role, p.Type),
			Tokens:         ai.EstimateMessageTokens(ai.Message{Content: []ai.Part{p}}) - overhead,
			Redacted:       p.Redacted,
			SignatureBytes: len(p.Signature),
			MediaType:      p.MediaType,
			URL:            p.URL,
			Bytes:          len(p.Data),
		}
		if p.Type == ai.PartThinking && p.Redacted {
			vp.Bytes = len(p.Text) // opaque provider data
		} else {
			vp.Text = p.Text
		}
		if p.ToolCall != nil {
			tc := *p.ToolCall
			vp.ToolCall = &tc
		}
		v.Parts[i] = vp
	}
	return v
}

func viewTool(h string, d ai.ToolDecl) Tool {
	return Tool{
		Hash: h, Name: d.Name, Description: d.Description, Schema: d.Schema,
		Tokens: ai.EstimateTokens(ai.ChatRequest{Tools: []ai.ToolDecl{d}}),
	}
}

func viewSection(h string, s session.Section) Section {
	return Section{Hash: h, Name: s.Name, Text: s.Text, Tokens: textTokens(s.Text)}
}

// textTokens estimates text alone, without a message's overhead.
func textTokens(s string) int {
	return ai.EstimateMessageTokens(ai.UserText(s)) - ai.EstimateMessageTokens(ai.Message{})
}

func roleCategory(role ai.Role) Category {
	switch role {
	case ai.RoleSystem:
		return CategorySystem
	case ai.RoleAssistant:
		return CategoryAssistant
	case ai.RoleTool:
		return CategoryToolResult
	default:
		return CategoryUser
	}
}

func partCategory(role ai.Role, t ai.PartType) Category {
	switch t {
	case ai.PartImage:
		return CategoryImage
	case ai.PartThinking:
		return CategoryThinking
	case ai.PartToolCall:
		return CategoryToolCall
	default:
		return roleCategory(role)
	}
}
