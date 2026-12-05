package codemode

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/dop251/goja"

	"github.com/xlanstar/harness/agent"
	"github.com/xlanstar/harness/ai"
)

// Hard limits of one script.
const (
	MaxOutputChars     = 16 << 20 // text and base64 image data of all output items
	MaxOutputItems     = 100_000  // text(), image() and console calls
	MaxStoreValueChars = 256 << 10
	MaxStoreTotalChars = 1 << 20
	maxStackDepth      = 4096
)

const defaultSearchLimit = 8

// outputItem is one text, image or console item, in the order the script
// produced it.
type outputItem struct {
	isConsole bool
	text      string
	image     *ai.Part
}

// callRecord is a nested call made by a script, for the result detail.
type callRecord struct {
	Name    string `json:"name"`
	IsError bool   `json:"isError,omitempty"`
}

// storeWrites are the store changes of a successful script.
type storeWrites struct {
	Set    map[string]json.RawMessage `json:"set,omitempty"`
	Delete []string                   `json:"delete,omitempty"`
}

func (w storeWrites) isEmpty() bool { return len(w.Set) == 0 && len(w.Delete) == 0 }

// outcome is what a script produced.
type outcome struct {
	items     []outputItem
	valueJSON json.RawMessage // the return value as JSON; nil when undefined
	valueText string          // the return value as text; "" when undefined
	failure   string          // non-empty: the script failed
	writes    storeWrites
	calls     []callRecord
}

// scriptEnv is what a script can reach.
type scriptEnv struct {
	tools       []agent.ToolSpec
	call        func(ctx context.Context, name string, args json.RawMessage) agent.Result
	store       map[string]json.RawMessage
	maxParallel int
}

// finishedCall is a nested call that returned; its promise is settled on
// the VM goroutine.
type finishedCall struct {
	name    string
	result  agent.Result
	resolve func(any) error
	reject  func(any) error
}

// exitSignal is the interrupt value of exit(), which ends the script
// successfully.
type exitSignal struct{}

type sandbox struct {
	vm            *goja.Runtime
	env           scriptEnv
	ctx           context.Context // cancels nested calls when the script ends
	jsonParse     goja.Callable
	jsonStringify goja.Callable

	output      []outputItem
	outputChars int
	store       map[string]json.RawMessage
	written     map[string]bool // keys written by the script
	storeChars  int

	pendingCalls  int
	finishedCalls chan finishedCall
	stopped       chan struct{}
	callSlots     chan struct{}
	running       sync.WaitGroup
	recordsMu     sync.Mutex
	records       []callRecord
}

// runScript executes code (the body of an async function) and returns what
// it produced. It returns when the script settles, fails, or ctx is done;
// nested calls still running then are cancelled and waited for.
func runScript(ctx context.Context, code string, env scriptEnv) outcome {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(errors.New("script ended"))
	s := &sandbox{
		vm:            goja.New(),
		env:           env,
		ctx:           ctx,
		store:         env.store,
		written:       map[string]bool{},
		finishedCalls: make(chan finishedCall),
		stopped:       make(chan struct{}),
		callSlots:     make(chan struct{}, max(env.maxParallel, 1)),
	}
	if s.store == nil {
		s.store = map[string]json.RawMessage{}
	}
	for _, v := range s.store {
		s.storeChars += len(v)
	}
	defer func() {
		close(s.stopped)
		cancel(errors.New("script ended"))
		s.running.Wait()
	}()

	value, err := s.execute(ctx, code)
	out := outcome{items: s.output, calls: s.callLog()}
	if err != nil {
		out.failure = err.Error()
		return out
	}
	if isDefined(value) {
		out.valueText, out.valueJSON = s.exportValue(value)
	}
	out.writes = s.storeWrites()
	return out
}

// exportValue returns the script's return value as text and, when it
// encodes, as JSON.
func (s *sandbox) exportValue(v goja.Value) (string, json.RawMessage) {
	if str, ok := v.Export().(string); ok {
		js, _ := json.Marshal(str)
		return str, js
	}
	if js, ok := s.toJSON(v); ok {
		return js, json.RawMessage(js)
	}
	return v.String(), nil
}

func isDefined(v goja.Value) bool { return v != nil && !goja.IsUndefined(v) }

func (s *sandbox) execute(ctx context.Context, code string) (goja.Value, error) {
	vm := s.vm
	vm.SetMaxCallStackSize(maxStackDepth)
	stop := context.AfterFunc(ctx, func() { vm.Interrupt(context.Cause(ctx)) })
	defer stop()
	if err := s.installGlobals(); err != nil {
		return nil, err
	}
	// The wrapper starts on the first line so line numbers match the input.
	wrapperVal, err := vm.RunScript("script.js", "(async function () {"+code+"\n})")
	if err != nil {
		err = s.thrownError(err)
		return nil, errors.New(strings.Replace(err.Error(), "SyntaxError: SyntaxError: ", "SyntaxError: ", 1))
	}
	wrapper, ok := goja.AssertFunction(wrapperVal)
	if !ok {
		return nil, errors.New("script did not compile to a function")
	}
	promiseVal, err := wrapper(goja.Undefined())
	if err != nil {
		return s.interruptResult(err)
	}
	promise, ok := promiseVal.Export().(*goja.Promise)
	if !ok {
		return nil, errors.New("script did not return a promise")
	}
	for promise.State() == goja.PromiseStatePending {
		if s.pendingCalls == 0 {
			return nil, errors.New("the script is waiting for a promise that nothing can settle")
		}
		select {
		case call := <-s.finishedCalls:
			s.pendingCalls--
			if err := s.settle(call); err != nil {
				return s.interruptResult(err)
			}
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	if promise.State() == goja.PromiseStateRejected {
		return nil, errors.New(s.formatThrown(promise.Result()))
	}
	return promise.Result(), nil
}

// interruptResult turns an uncatchable error from the VM into the script's
// result: exit() ends it successfully.
func (s *sandbox) interruptResult(err error) (goja.Value, error) {
	if interrupted, ok := errors.AsType[*goja.InterruptedError](err); ok {
		if _, isExit := interrupted.Value().(exitSignal); isExit {
			return nil, nil
		}
		if cause, ok := interrupted.Value().(error); ok {
			return nil, cause
		}
	}
	return nil, s.thrownError(err)
}

// thrownError turns a JavaScript exception into an error carrying the thrown
// value.
func (s *sandbox) thrownError(err error) error {
	if ex, ok := errors.AsType[*goja.Exception](err); ok {
		return errors.New(s.formatThrown(ex.Value()))
	}
	return err
}

// formatThrown renders a thrown value: the stack of an Error, else its string.
func (s *sandbox) formatThrown(v goja.Value) string {
	if obj, ok := v.(*goja.Object); ok {
		if stack := obj.Get("stack"); isDefined(stack) && stack.String() != "" {
			return stack.String()
		}
	}
	if v == nil {
		return "undefined"
	}
	return v.String()
}

// throw raises a JavaScript error of the given constructor (TypeError,
// RangeError…) from a native function.
func (s *sandbox) throw(kind, msg string) {
	obj, err := s.vm.New(s.vm.Get(kind), s.vm.ToValue(msg))
	if err != nil {
		panic(s.vm.NewTypeError(msg)) //nolint:forbidigo // goja native functions throw by panicking with a JS value
	}
	panic(obj) //nolint:forbidigo // goja native functions throw by panicking with a JS value
}

func (s *sandbox) installGlobals() error {
	vm := s.vm
	jsonObj := vm.Get("JSON").ToObject(vm)
	s.jsonParse, _ = goja.AssertFunction(jsonObj.Get("parse"))
	s.jsonStringify, _ = goja.AssertFunction(jsonObj.Get("stringify"))

	tools := vm.NewObject()
	var all []any
	for _, spec := range s.env.tools {
		fn := s.toolFunc(spec.Name)
		id := Identifier(spec.Name)
		if tools.Get(id) == nil {
			_ = tools.Set(id, fn)
		}
		if id != spec.Name && tools.Get(spec.Name) == nil {
			_ = tools.Set(spec.Name, fn)
		}
		all = append(all, map[string]any{"name": id, "description": spec.Description})
	}
	allTools, err := s.fromJSON(agent.JSON(orEmpty(all)))
	if err != nil {
		return err
	}
	globals := map[string]any{
		"tools":        freeze(vm, tools),
		"ALL_TOOLS":    allTools,
		"text":         s.text,
		"image":        s.image,
		"exit":         func() { vm.Interrupt(exitSignal{}) },
		"store":        s.storeValue,
		"load":         s.loadValue,
		"describeTool": s.describeTool,
		"searchTools":  s.searchTools,
		"console":      s.console(),
	}
	for name, v := range globals {
		if err := vm.Set(name, v); err != nil {
			return err
		}
	}
	return nil
}

func freeze(vm *goja.Runtime, obj *goja.Object) *goja.Object {
	if f, ok := goja.AssertFunction(vm.Get("Object").ToObject(vm).Get("freeze")); ok {
		_, _ = f(goja.Undefined(), obj)
	}
	return obj
}

func (s *sandbox) toJSON(v goja.Value) (string, bool) {
	out, err := s.jsonStringify(goja.Undefined(), v)
	if err != nil || !isDefined(out) {
		return "", false
	}
	return out.String(), true
}

func (s *sandbox) fromJSON(raw json.RawMessage) (goja.Value, error) {
	return s.jsonParse(goja.Undefined(), s.vm.ToValue(string(raw)))
}

// toolFunc returns tools.<name>: it starts the nested call on another
// goroutine and returns a promise settled on the VM goroutine. A call holds
// a slot until the VM has its result, so a script issuing calls in a loop
// keeps at most MaxParallelCalls goroutines, not one per call; the VM
// settles finished calls while it waits for a slot.
func (s *sandbox) toolFunc(name string) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		args := json.RawMessage("{}")
		if a := call.Argument(0); !goja.IsUndefined(a) && !goja.IsNull(a) {
			js, ok := s.toJSON(a)
			if !ok {
				s.throw("TypeError", "tools."+Identifier(name)+": arguments are not JSON")
			}
			args = json.RawMessage(js)
		}
		p, resolve, reject := s.vm.NewPromise()
		hasSlot := s.acquireCallSlot()
		s.pendingCalls++
		s.running.Go(func() {
			var res agent.Result
			if hasSlot {
				defer func() { <-s.callSlots }()
				res = s.env.call(s.ctx, name, args)
			} else {
				res = agent.ErrorResult("cancelled: " + context.Cause(s.ctx).Error())
			}
			s.recordCall(callRecord{Name: name, IsError: res.IsError})
			select {
			case s.finishedCalls <- finishedCall{name: name, result: res, resolve: resolve, reject: reject}:
			case <-s.stopped:
			}
		})
		return s.vm.ToValue(p)
	}
}

// acquireCallSlot waits for a free call slot on the VM goroutine, settling
// finished calls meanwhile since they are what frees slots. It reports false
// when the script ended first.
func (s *sandbox) acquireCallSlot() bool {
	for s.ctx.Err() == nil {
		select {
		case s.callSlots <- struct{}{}:
			return true
		case done := <-s.finishedCalls:
			s.pendingCalls--
			if err := s.settle(done); err != nil {
				panic(s.vm.NewGoError(err)) //nolint:forbidigo // goja native functions throw by panicking with a JS value
			}
		case <-s.ctx.Done():
		}
	}
	return false
}

func (s *sandbox) recordCall(rec callRecord) {
	s.recordsMu.Lock()
	defer s.recordsMu.Unlock()
	s.records = append(s.records, rec)
}

func (s *sandbox) callLog() []callRecord {
	s.recordsMu.Lock()
	defer s.recordsMu.Unlock()
	return slices.Clone(s.records)
}

// settle resolves or rejects the promise of a finished call. Error results
// reject with an Error carrying the text.
func (s *sandbox) settle(call finishedCall) error {
	res := call.result
	if res.IsError {
		msg := res.Text()
		if msg == "" {
			msg = "tool " + call.name + " failed"
		}
		obj, err := s.vm.New(s.vm.Get("Error"), s.vm.ToValue(msg))
		if err != nil {
			return err
		}
		return call.reject(obj)
	}
	v, err := s.resultValue(res)
	if err != nil {
		return err
	}
	return call.resolve(v)
}

// resultValue is what a successful call resolves to: the tool's Data when it
// has some, else its content (a string for text only, otherwise an array of
// text and image blocks).
func (s *sandbox) resultValue(res agent.Result) (goja.Value, error) {
	switch {
	case len(res.Data) > 0 && json.Valid(res.Data):
		return s.fromJSON(res.Data)
	case slices.ContainsFunc(res.Content, func(p ai.Part) bool { return p.Type != ai.PartText }):
		var blocks []any
		for _, p := range res.Content {
			switch {
			case p.Type == ai.PartText:
				blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
			case p.Type == ai.PartImage && len(p.Data) > 0:
				data := base64.StdEncoding.EncodeToString(p.Data)
				blocks = append(blocks, map[string]any{"type": "image", "data": data, "mimeType": p.MediaType})
			case p.Type == ai.PartImage:
				blocks = append(blocks, map[string]any{"type": "image", "url": p.URL})
			}
		}
		return s.fromJSON(agent.JSON(orEmpty(blocks)))
	default:
		return s.vm.ToValue(res.Text()), nil
	}
}

// Output.

func (s *sandbox) addOutput(it outputItem) {
	n := len(it.text)
	if it.image != nil {
		n += base64.StdEncoding.EncodedLen(len(it.image.Data))
	}
	if len(s.output) >= MaxOutputItems {
		s.throw("RangeError", fmt.Sprintf("output limit: more than %d output items", MaxOutputItems))
	}
	if s.outputChars+n > MaxOutputChars {
		s.throw("RangeError", fmt.Sprintf("output limit: more than %d characters of output", MaxOutputChars))
	}
	s.outputChars += n
	s.output = append(s.output, it)
}

// display renders a value for text and console: strings as is, other values as
// JSON when possible.
func (s *sandbox) display(v goja.Value) string {
	if !isDefined(v) {
		return "undefined"
	}
	if str, ok := v.Export().(string); ok {
		return str
	}
	if obj, ok := v.(*goja.Object); ok && obj.ClassName() == "Error" {
		return s.formatThrown(v)
	}
	if js, ok := s.toJSON(v); ok {
		return js
	}
	return v.String()
}

func (s *sandbox) text(call goja.FunctionCall) goja.Value {
	s.addOutput(outputItem{text: s.display(call.Argument(0))})
	return goja.Undefined()
}

func (s *sandbox) console() *goja.Object {
	obj := s.vm.NewObject()
	log := func(call goja.FunctionCall) goja.Value {
		parts := make([]string, len(call.Arguments))
		for i, a := range call.Arguments {
			parts[i] = s.display(a)
		}
		s.addOutput(outputItem{isConsole: true, text: strings.Join(parts, " ")})
		return goja.Undefined()
	}
	for _, name := range []string{"log", "info", "warn", "error", "debug"} {
		_ = obj.Set(name, log)
	}
	return obj
}

var imageMediaTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

func (s *sandbox) image(call goja.FunctionCall) goja.Value {
	mime, data := imageArgument(call.Argument(0))
	if data == "" || mime == "" {
		s.throw("TypeError", "image(): expected a base64 data: URL, { image_url }, or { type: \"image\", data, mimeType }; "+
			"remote URLs are not supported")
	}
	if !slices.Contains(imageMediaTypes, mime) {
		s.throw("TypeError", "image(): unsupported type "+mime+" (use PNG, JPEG, GIF or WebP)")
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		s.throw("TypeError", "image(): invalid base64 data")
	}
	s.addOutput(outputItem{image: &ai.Part{Type: ai.PartImage, MediaType: mime, Data: raw}})
	return goja.Undefined()
}

// imageArgument returns the media type and base64 data of an image() argument,
// empty when it has none.
func imageArgument(a goja.Value) (mime, data string) {
	if str, ok := a.Export().(string); ok {
		return parseDataURL(str)
	}
	obj, ok := a.(*goja.Object)
	if !ok {
		return "", ""
	}
	if u := obj.Get("image_url"); isDefined(u) {
		if uo, ok := u.(*goja.Object); ok {
			u = uo.Get("url")
		}
		if u == nil {
			return "", ""
		}
		return parseDataURL(u.String())
	}
	if t := obj.Get("type"); t == nil || t.String() != "image" {
		return "", ""
	}
	if m := obj.Get("mimeType"); isDefined(m) {
		mime = m.String()
	}
	if d := obj.Get("data"); isDefined(d) {
		data = d.String()
	}
	return mime, data
}

func parseDataURL(u string) (mime, data string) {
	rest, ok := strings.CutPrefix(u, "data:")
	if !ok {
		return "", ""
	}
	head, data, ok := strings.Cut(rest, ",")
	if !ok {
		return "", ""
	}
	mime, isBase64 := strings.CutSuffix(head, ";base64")
	if !isBase64 {
		return "", ""
	}
	return mime, data
}

// Store.

func (s *sandbox) storeValue(call goja.FunctionCall) goja.Value {
	key := call.Argument(0).String()
	v := call.Argument(1)
	old := len(s.store[key])
	if goja.IsUndefined(v) {
		delete(s.store, key)
		s.storeChars -= old
		s.written[key] = true
		return goja.Undefined()
	}
	js, ok := s.toJSON(v)
	if !ok {
		s.throw("TypeError", "store(): the value is not JSON")
	}
	if len(js) > MaxStoreValueChars {
		s.throw("RangeError", fmt.Sprintf("store(): the value has more than %d characters of JSON", MaxStoreValueChars))
	}
	if s.storeChars-old+len(js) > MaxStoreTotalChars {
		msg := fmt.Sprintf("store(): all values together would exceed %d characters of JSON", MaxStoreTotalChars)
		s.throw("RangeError", msg)
	}
	s.store[key] = json.RawMessage(js)
	s.storeChars += len(js) - old
	s.written[key] = true
	return goja.Undefined()
}

func (s *sandbox) loadValue(call goja.FunctionCall) goja.Value {
	raw, ok := s.store[call.Argument(0).String()]
	if !ok {
		return goja.Undefined()
	}
	v, err := s.fromJSON(raw)
	if err != nil {
		return goja.Undefined()
	}
	return v
}

func (s *sandbox) storeWrites() storeWrites {
	var w storeWrites
	for _, k := range slices.Sorted(maps.Keys(s.written)) {
		v, ok := s.store[k]
		if !ok {
			w.Delete = append(w.Delete, k)
			continue
		}
		if w.Set == nil {
			w.Set = map[string]json.RawMessage{}
		}
		w.Set[k] = v
	}
	return w
}

// Discovery.

func (s *sandbox) findTool(name string) (agent.ToolSpec, bool) {
	for _, t := range s.env.tools {
		if t.Name == name || Identifier(t.Name) == name {
			return t, true
		}
	}
	return agent.ToolSpec{}, false
}

func (s *sandbox) describeTool(call goja.FunctionCall) goja.Value {
	spec, ok := s.findTool(call.Argument(0).String())
	if !ok {
		return goja.Undefined()
	}
	v, err := s.fromJSON(agent.JSON(map[string]string{
		"name":        Identifier(spec.Name),
		"description": spec.Description,
		"declaration": Declarations([]agent.ToolSpec{{Name: spec.Name, Schema: spec.Schema}}),
	}))
	if err != nil {
		return goja.Undefined()
	}
	return v
}

func (s *sandbox) searchTools(call goja.FunctionCall) goja.Value {
	limit := defaultSearchLimit
	if o, ok := call.Argument(1).(*goja.Object); ok {
		if l := o.Get("limit"); isDefined(l) {
			limit = max(int(l.ToInteger()), 1)
		}
	}
	hits := rankTools(s.env.tools, call.Argument(0).String(), limit)
	out := make([]any, len(hits))
	for i, h := range hits {
		out[i] = map[string]string{"name": Identifier(h.Name), "description": h.Description}
	}
	v, err := s.fromJSON(agent.JSON(out))
	if err != nil {
		return goja.Undefined()
	}
	return v
}

// rankTools ranks tools by how many query words appear in their name (counted
// three times) and description.
func rankTools(tools []agent.ToolSpec, query string, limit int) []agent.ToolSpec {
	terms := tokenize(query)
	type hit struct {
		spec  agent.ToolSpec
		score int
	}
	var hits []hit
	for _, t := range tools {
		name := strings.ToLower(t.Name)
		desc := tokenize(t.Description)
		var score int
		for _, q := range terms {
			if strings.Contains(name, q) {
				score += 3
			}
			if slices.Contains(desc, q) {
				score++
			}
		}
		if score > 0 {
			hits = append(hits, hit{spec: t, score: score})
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int { return cmp.Compare(b.score, a.score) })
	out := make([]agent.ToolSpec, 0, min(limit, len(hits)))
	for _, h := range hits[:min(limit, len(hits))] {
		out = append(out, h.spec)
	}
	return out
}

func tokenize(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// orEmpty makes a nil slice encode as [] rather than null.
func orEmpty(s []any) []any {
	if s == nil {
		return []any{}
	}
	return s
}
